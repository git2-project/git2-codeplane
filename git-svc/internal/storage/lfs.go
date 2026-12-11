package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// Git LFS objects (ADR 0019) live inside their repository's directory, where
// git-lfs keeps them in a bare repository:
//
//	<repo>.git/lfs/objects/<oid[0:2]>/<oid[2:4]>/<oid>
//
// So trashing, deleting and restoring a repository take its LFS objects
// with it. Git ignores the lfs directory: no bundle, archive or gc sees it.
// An upload is written to <root>/tmp/<id>.lfs-<random> first and renamed
// into place once its hash and size are checked, so an object path holds a
// complete, verified object or nothing.

// Errors of the LFS object store, matched with errors.Is.
var (
	// ErrNoFiles means the repository has no directory: it was never
	// restored, or it was removed by hand.
	ErrNoFiles = errors.New("repository has no files")
	// ErrLFSObjectNotFound means the repository has no LFS object with the
	// OID.
	ErrLFSObjectNotFound = errors.New("LFS object not found")
	// ErrLFSObjectExists means PutLFSObject found the object already there.
	ErrLFSObjectExists = errors.New("LFS object already exists")
	// ErrLFSSizeMismatch means an upload had more or fewer bytes than it
	// announced.
	ErrLFSSizeMismatch = errors.New("LFS object size does not match")
	// ErrLFSHashMismatch means an upload's SHA-256 is not its OID.
	ErrLFSHashMismatch = errors.New("LFS object content does not match its OID")
)

// lfsUploadMark is in the name of every LFS upload's file under tmp:
// <id>.lfs-<random>.
const lfsUploadMark = ".lfs-"

// LFSObject is one complete LFS object of a repository.
type LFSObject struct {
	OID  string // SHA-256 of the content, 64 lowercase hex characters
	Size int64  // bytes
}

// ValidOID reports whether s is an LFS object ID: 64 lowercase hex
// characters, the SHA-256 of the content. Only such an OID becomes a path.
func ValidOID(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// RemoveLFSUploadLeftovers deletes the upload files that LFS uploads left in
// tmp when git-svc stopped during them. Like RemoveRestoreLeftovers, it must
// run before git-svc serves. It returns how many it removed.
func (s *Store) RemoveLFSUploadLeftovers() (int, error) {
	tmp := s.layout.TmpDir()
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return 0, fmt.Errorf("list %s: %w", tmp, err)
	}
	removed := 0
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.Contains(e.Name(), lfsUploadMark) {
			continue
		}
		if err := os.Remove(filepath.Join(tmp, e.Name())); err != nil {
			return removed, fmt.Errorf("remove unfinished LFS upload: %w", err)
		}
		removed++
	}
	return removed, nil
}

// SetMaxLFSObjectSize makes PutLFSObject refuse an object of more than n
// bytes with ErrTooLarge. n <= 0 removes the limit. Like SetMaxRestoreSize,
// call it before the Store is used.
func (s *Store) SetMaxLFSObjectSize(n int64) {
	s.maxLFSObject = max(n, 0)
}

// MaxLFSObjectSize returns the limit set with SetMaxLFSObjectSize, or 0 for
// none.
func (s *Store) MaxLFSObjectSize() int64 {
	return s.maxLFSObject
}

// lfsObjectsDir returns <repo>.git/lfs/objects of the repository id.
func (s *Store) lfsObjectsDir(id uuid.UUID) string {
	return filepath.Join(s.layout.RepoPath(id), "lfs", "objects")
}

// lfsObjectPath returns where the LFS object oid of the repository id is
// kept. oid must be valid (ValidOID).
func (s *Store) lfsObjectPath(id uuid.UUID, oid string) (string, error) {
	if !ValidOID(oid) {
		return "", fmt.Errorf("invalid LFS object ID %q", oid)
	}
	path := filepath.Join(s.lfsObjectsDir(id), oid[:2], oid[2:4], oid)
	if err := within(s.layout.ReposDir(), path); err != nil {
		return "", err
	}
	return path, nil
}

// repoFilesError returns the error for a repository whose directory is
// missing: ErrTrashed if a delete moved it to the trash, else ErrNoFiles.
func (s *Store) repoFilesError(id uuid.UUID) error {
	if _, err := os.Lstat(s.layout.TrashPath(id)); err == nil {
		return ErrTrashed
	}
	return ErrNoFiles
}

// checkRepoDir returns nil if the repository id has its directory, and the
// error of repoFilesError if it does not.
func (s *Store) checkRepoDir(id uuid.UUID) error {
	_, err := os.Lstat(s.layout.RepoPath(id))
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return s.repoFilesError(id)
	}
	return fmt.Errorf("check repository directory: %w", err)
}

// HasLFSObject reports whether the repository id has the LFS object oid,
// and its size if it does.
func (s *Store) HasLFSObject(id uuid.UUID, oid string) (size int64, ok bool, err error) {
	path, err := s.lfsObjectPath(id, oid)
	if err != nil {
		return 0, false, err
	}
	info, err := os.Stat(path)
	switch {
	case err == nil:
		return info.Size(), true, nil
	case errors.Is(err, fs.ErrNotExist):
		return 0, false, s.checkRepoDir(id)
	}
	return 0, false, fmt.Errorf("check LFS object: %w", err)
}

// OpenLFSObject opens the LFS object oid of the repository id for reading
// and returns its size. The caller closes the file. A missing object gives
// ErrLFSObjectNotFound, a missing repository directory ErrNoFiles or
// ErrTrashed.
func (s *Store) OpenLFSObject(id uuid.UUID, oid string) (*os.File, int64, error) {
	path, err := s.lfsObjectPath(id, oid)
	if err != nil {
		return nil, 0, err
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		if err := s.checkRepoDir(id); err != nil {
			return nil, 0, err
		}
		return nil, 0, ErrLFSObjectNotFound
	}
	if err != nil {
		return nil, 0, fmt.Errorf("open LFS object: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("stat LFS object: %w", err)
	}
	return f, info.Size(), nil
}

// ListLFSObjects returns up to limit LFS objects of the repository id whose
// OIDs sort after after ("" for the first page), sorted by OID, and whether
// more follow. Uploads that are not complete are never listed. A
// repository without LFS objects gives an empty list.
func (s *Store) ListLFSObjects(id uuid.UUID, after string, limit int) (objects []LFSObject, more bool, err error) {
	if err := s.checkRepoDir(id); err != nil {
		return nil, false, err
	}
	root := s.lfsObjectsDir(id)
	if err := within(s.layout.ReposDir(), root); err != nil {
		return nil, false, err
	}
	// os.ReadDir sorts by name, and an OID's first four characters name its
	// directories, so walking them in order lists the OIDs in order.
	first, err := readDirIfExists(root)
	if err != nil {
		return nil, false, err
	}
	for _, d1 := range first {
		if !d1.IsDir() || len(d1.Name()) != 2 || d1.Name() < prefix(after, 2) {
			continue
		}
		second, err := readDirIfExists(filepath.Join(root, d1.Name()))
		if err != nil {
			return nil, false, err
		}
		for _, d2 := range second {
			if !d2.IsDir() || len(d2.Name()) != 2 || d1.Name()+d2.Name() < prefix(after, 4) {
				continue
			}
			files, err := readDirIfExists(filepath.Join(root, d1.Name(), d2.Name()))
			if err != nil {
				return nil, false, err
			}
			for _, f := range files {
				oid := f.Name()
				if !f.Type().IsRegular() || !ValidOID(oid) || !strings.HasPrefix(oid, d1.Name()+d2.Name()) || oid <= after {
					continue
				}
				if len(objects) == limit {
					return objects, true, nil
				}
				info, err := f.Info()
				if errors.Is(err, fs.ErrNotExist) {
					continue // removed by hand since the listing
				}
				if err != nil {
					return nil, false, fmt.Errorf("stat LFS object: %w", err)
				}
				objects = append(objects, LFSObject{OID: oid, Size: info.Size()})
			}
		}
	}
	return objects, false, nil
}

// prefix returns the first n bytes of s, or s if it is shorter.
func prefix(s string, n int) string {
	return s[:min(n, len(s))]
}

// readDirIfExists lists dir, sorted by name; a missing dir is empty.
func readDirIfExists(dir string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", dir, err)
	}
	return entries, nil
}

// PutLFSObject stores the LFS object oid of the repository id from r. size
// is the announced size in bytes, or -1 if it is not known.
//
// The object is written under tmp and renamed into place only after its
// SHA-256 and size match, so a failed upload leaves nothing behind. It
// returns an error matching:
//   - ErrNoFiles or ErrTrashed if the repository has no directory, before
//     reading r;
//   - ErrLFSObjectExists if the object is already there, before reading r;
//     nothing changes;
//   - ErrTooLarge if size, or the bytes read, exceed MaxLFSObjectSize; with
//     size unknown, it stops reading at the first byte over the limit;
//   - ErrLFSSizeMismatch if r has more or fewer bytes than size;
//   - ErrLFSHashMismatch if the content's SHA-256 is not oid.
//
// A read error of r is returned wrapped. ctx is checked before the object
// is moved into place.
func (s *Store) PutLFSObject(ctx context.Context, id uuid.UUID, oid string, size int64, r io.Reader) (err error) {
	final, err := s.lfsObjectPath(id, oid)
	if err != nil {
		return err
	}
	if err := s.checkRepoDir(id); err != nil {
		return err
	}
	if err := lfsObjectMustNotExist(final); err != nil {
		return err
	}
	limit := s.maxLFSObject
	if limit > 0 && size > limit {
		return fmt.Errorf("%w of %d bytes", ErrTooLarge, limit)
	}

	tmp, err := os.CreateTemp(s.layout.TmpDir(), id.String()+lfsUploadMark+"*")
	if err != nil {
		return fmt.Errorf("create upload file: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name()) // best effort
		}
	}()

	h := sha256.New()
	n, err := copyLFSObject(tmp, h, r, size, limit)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	switch {
	case err != nil:
		return err
	case size >= 0 && n != size:
		return fmt.Errorf("%w: got %s, want %d bytes", ErrLFSSizeMismatch, sizeGot(n, size), size)
	case hex.EncodeToString(h.Sum(nil)) != oid:
		return ErrLFSHashMismatch
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := s.mkdirLFS(id, filepath.Dir(final)); err != nil {
		return err
	}
	// Another upload of the same object may have finished meanwhile. Its
	// content is the same, but the object is not replaced: the caller hears
	// that it was already there.
	if err := lfsObjectMustNotExist(final); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), final); err != nil {
		if _, statErr := os.Lstat(final); statErr == nil {
			return ErrLFSObjectExists
		}
		if checkErr := s.checkRepoDir(id); checkErr != nil {
			return checkErr
		}
		return fmt.Errorf("move LFS object into place: %w", err)
	}
	return nil
}

// copyLFSObject copies r to w and h. It reads at most size + 1 bytes when
// size is known, and at most limit + 1 when it is not and there is a limit,
// so it never takes more than one byte past either. More bytes than limit
// is ErrTooLarge.
func copyLFSObject(w io.Writer, h hash.Hash, r io.Reader, size, limit int64) (int64, error) {
	readAtMost := int64(-1)
	switch {
	case size >= 0:
		readAtMost = size + 1
	case limit > 0:
		readAtMost = limit + 1
	}
	if readAtMost >= 0 {
		r = io.LimitReader(r, readAtMost)
	}
	n, err := io.Copy(io.MultiWriter(w, h), r)
	if err != nil {
		return n, fmt.Errorf("receive LFS object: %w", err)
	}
	if limit > 0 && n > limit {
		return n, fmt.Errorf("%w of %d bytes", ErrTooLarge, limit)
	}
	return n, nil
}

// sizeGot describes n for a size mismatch: reading stops one byte past size.
func sizeGot(n, size int64) string {
	if n > size {
		return "more"
	}
	return fmt.Sprintf("%d bytes", n)
}

// mkdirLFS creates the directories from the repository id's lfs directory
// down to dir, one level at a time. It never creates the repository's own
// directory: if a delete moved it to the trash meanwhile, it fails instead
// of making an empty one at the old path.
func (s *Store) mkdirLFS(id uuid.UUID, dir string) error {
	repoDir := s.layout.RepoPath(id)
	rel, err := filepath.Rel(repoDir, dir)
	if err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("path %q is not inside %q", dir, repoDir)
	}
	path := repoDir
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		path = filepath.Join(path, part)
		err := os.Mkdir(path, dirPerm)
		switch {
		case err == nil, errors.Is(err, fs.ErrExist):
		case errors.Is(err, fs.ErrNotExist):
			return s.repoFilesError(id)
		default:
			return fmt.Errorf("create LFS directory: %w", err)
		}
	}
	return nil
}

// lfsObjectMustNotExist returns ErrLFSObjectExists if path exists.
func lfsObjectMustNotExist(path string) error {
	_, err := os.Lstat(path)
	switch {
	case err == nil:
		return ErrLFSObjectExists
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("check LFS object: %w", err)
	}
	return nil
}
