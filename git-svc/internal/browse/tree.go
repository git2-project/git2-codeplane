package browse

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
)

// EntryType is what a directory entry is.
type EntryType int

// Entry types, from the entry's Git mode.
const (
	EntryFile EntryType = iota + 1
	EntryDirectory
	EntrySymlink
	EntrySubmodule
)

// TreeEntry is one entry of a directory.
type TreeEntry struct {
	Name string
	Path string
	Type EntryType
	Mode string // octal, as git prints it
	SHA  string
	Size int64 // files and symlinks only; -1 otherwise
}

// Tree is the listing of one directory.
type Tree struct {
	Ref        string
	CommitSHA  string
	Path       string
	Empty      bool // the repository has no commits
	Entries    []TreeEntry
	Truncated  bool
	LastCommit *Commit
}

// Blob is one file, for display.
type Blob struct {
	Ref       string
	CommitSHA string
	Path      string
	Name      string
	SHA       string
	Mode      string
	Type      EntryType // EntryFile or EntrySymlink
	Size      int64
	Binary    bool
	LFS       bool
	Truncated bool
	Content   []byte // nil for binary files
}

// RawFile is a file found by OpenRaw, ready to be written by WriteRaw.
type RawFile struct {
	Name string
	Size int64
	dir  string
	sha  string
}

// GetTree lists the directory at path (the root if empty) at ref.
func (s *Service) GetTree(ctx context.Context, id uuid.UUID, ref, dirPath string) (Tree, error) {
	if err := checkPath(dirPath); err != nil {
		return Tree{}, err
	}
	r, err := s.open(ctx, id)
	if err != nil {
		return Tree{}, err
	}
	res, err := s.resolve(ctx, r, ref)
	if errors.Is(err, errEmpty) {
		return Tree{Ref: res.ref, Path: dirPath, Empty: true}, nil
	}
	if err != nil {
		return Tree{}, err
	}

	treeish := res.commit
	if dirPath != "" {
		e, err := s.lookup(ctx, r.dir, res.commit, dirPath)
		if err != nil {
			return Tree{}, err
		}
		switch e.Type {
		case EntryDirectory:
			treeish = e.SHA
		case EntrySubmodule:
			return Tree{}, invalid("path", "is a submodule, which git-svc cannot read")
		default:
			return Tree{}, invalid("path", "is a file, not a directory")
		}
	}
	// git prints the directory in its own order, while the answer puts
	// directories first: an entry git prints last can come first. So every
	// entry is looked at, but only those that can still be among the first
	// maxTreeEntries are kept.
	sel := treeSelector{limit: maxTreeEntries}
	err = s.streamRecords(ctx, r.dir, func(rec []byte) error {
		e, err := parseLsTreeRecord(string(rec), false)
		if err != nil {
			return err
		}
		e.Path = clean(path.Join(dirPath, e.Name))
		e.Name = clean(e.Name)
		sel.add(e)
		return nil
	}, "ls-tree", "-z", treeish)
	if err != nil {
		return Tree{}, fmt.Errorf("list directory: %w", err)
	}
	entries, truncated := sel.result()
	// Sizes only for the entries in the answer: ls-tree --long reads them
	// for every entry, which takes most of the time in a large directory.
	if err := s.fillSizes(ctx, r.dir, entries); err != nil {
		return Tree{}, err
	}
	tree := Tree{Ref: res.ref, CommitSHA: res.commit, Path: dirPath, Entries: entries, Truncated: truncated}

	if tree.LastCommit, err = s.lastCommit(ctx, r.dir, res.commit, dirPath); err != nil {
		return Tree{}, err
	}
	return tree, nil
}

// lastCommit returns the last commit at or before commit that changed the
// directory. It returns nil if git does not find it within lastCommitTimeout:
// for a directory untouched for long, git walks most of the history, and that
// must not cost the listing, which is already there.
func (s *Service) lastCommit(ctx context.Context, dir, commit, dirPath string) (*Commit, error) {
	args := []string{"-1", commit}
	if dirPath != "" {
		args = append(args, "--", dirPath)
	}
	bounded, cancel := context.WithTimeout(ctx, s.lastCommitTimeout)
	defer cancel()
	last, err := s.logCommits(bounded, dir, args...)
	switch {
	case ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded):
		return nil, nil
	case err != nil:
		return nil, err
	case len(last) == 0:
		return nil, nil
	}
	return &last[0], nil
}

// GetBlob returns the file at path at ref, cut at maxBlobBytes.
func (s *Service) GetBlob(ctx context.Context, id uuid.UUID, ref, filePath string) (Blob, error) {
	r, res, e, err := s.file(ctx, id, ref, filePath)
	if err != nil {
		return Blob{}, err
	}
	content, err := s.readBlob(ctx, r.dir, e.SHA, min(e.Size, maxBlobBytes))
	if err != nil {
		return Blob{}, err
	}
	b := Blob{
		Ref:       res.ref,
		CommitSHA: res.commit,
		Path:      filePath,
		Name:      path.Base(filePath),
		SHA:       e.SHA,
		Mode:      e.Mode,
		Type:      e.Type,
		Size:      e.Size,
		Truncated: e.Size > maxBlobBytes,
		Binary:    bytes.IndexByte(content[:min(len(content), binaryProbe)], 0) >= 0,
	}
	if !b.Binary {
		b.Content = content
		b.LFS = e.Size < maxLFSPointer && isLFSPointer(content)
	}
	return b, nil
}

// OpenRaw finds the file at path at ref, for WriteRaw.
func (s *Service) OpenRaw(ctx context.Context, id uuid.UUID, ref, filePath string) (RawFile, error) {
	r, _, e, err := s.file(ctx, id, ref, filePath)
	if err != nil {
		return RawFile{}, err
	}
	return RawFile{Name: path.Base(filePath), Size: e.Size, dir: r.dir, sha: e.SHA}, nil
}

// WriteRaw writes the bytes of f to w. If w fails, git stops and the error
// is returned.
func (s *Service) WriteRaw(ctx context.Context, f RawFile, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, streamTimeout)
	defer cancel()
	failed := &failingWriter{w: w}
	err := s.git.Stream(ctx, gitcmd.StreamOptions{Dir: f.dir, Stdout: failed}, "cat-file", "blob", f.sha)
	if failed.err != nil {
		return failed.err
	}
	if err != nil {
		return fmt.Errorf("read file: %w", err)
	}
	return nil
}

// file finds the file at path at ref and checks that it is one.
func (s *Service) file(ctx context.Context, id uuid.UUID, ref, filePath string) (repository, resolved, TreeEntry, error) {
	if filePath == "" {
		return repository{}, resolved{}, TreeEntry{}, invalid("path", "is required")
	}
	if err := checkPath(filePath); err != nil {
		return repository{}, resolved{}, TreeEntry{}, err
	}
	r, err := s.open(ctx, id)
	if err != nil {
		return repository{}, resolved{}, TreeEntry{}, err
	}
	res, err := s.resolve(ctx, r, ref)
	if errors.Is(err, errEmpty) {
		err = ErrRefNotFound
	}
	if err != nil {
		return repository{}, resolved{}, TreeEntry{}, err
	}
	e, err := s.lookup(ctx, r.dir, res.commit, filePath)
	if err != nil {
		return repository{}, resolved{}, TreeEntry{}, err
	}
	switch e.Type {
	case EntryDirectory:
		return repository{}, resolved{}, TreeEntry{}, invalid("path", "is a directory, not a file")
	case EntrySubmodule:
		return repository{}, resolved{}, TreeEntry{}, invalid("path", "is a submodule, which git-svc cannot read")
	}
	return r, res, e, nil
}

// lookup returns the entry at path in commit, or ErrPathNotFound.
func (s *Service) lookup(ctx context.Context, dir, commit, p string) (TreeEntry, error) {
	out, err := s.git.Run(ctx, dir, "--literal-pathspecs", "ls-tree", "-z", "--long", "--full-tree", commit, "--", p)
	if err != nil {
		return TreeEntry{}, fmt.Errorf("find path: %w", err)
	}
	entries, err := parseLsTree(out)
	if err != nil {
		return TreeEntry{}, err
	}
	for _, e := range entries {
		if e.Name == p { // with a path, ls-tree prints it whole
			e.Path = p
			return e, nil
		}
	}
	return TreeEntry{}, ErrPathNotFound
}

// treeSelector keeps the entries that can still be among the first limit
// of a directory listing, directories first and then by name, while git
// prints the directory in its own order. Memory stays at about four times
// limit entries, whatever the directory's size.
type treeSelector struct {
	limit       int
	total       int
	dirs, other []TreeEntry
}

func (t *treeSelector) add(e TreeEntry) {
	t.total++
	if e.Type == EntryDirectory {
		t.dirs = keepFirst(append(t.dirs, e), t.limit, 2*t.limit)
	} else {
		t.other = keepFirst(append(t.other, e), t.limit, 2*t.limit)
	}
}

// result returns the first limit entries, directories first and then by
// name, and whether there were more.
func (t *treeSelector) result() ([]TreeEntry, bool) {
	dirs := keepFirst(t.dirs, t.limit, 0)
	other := keepFirst(t.other, t.limit, 0)
	entries := append(dirs, other...)
	if len(entries) > t.limit {
		entries = entries[:t.limit]
	}
	return entries, t.total > t.limit
}

// keepFirst sorts entries by name and cuts them to limit once there are
// more than slack of them; with slack 0 it always does.
func keepFirst(entries []TreeEntry, limit, slack int) []TreeEntry {
	if len(entries) <= slack {
		return entries
	}
	slices.SortFunc(entries, func(a, b TreeEntry) int { return strings.Compare(a.Name, b.Name) })
	if len(entries) > limit {
		clear(entries[limit:])
		entries = entries[:limit]
	}
	return entries
}

// fillSizes sets the Size of the files and symlinks among entries, which
// parseLsTreeRecord left at -1 without --long, with one git cat-file.
func (s *Service) fillSizes(ctx context.Context, dir string, entries []TreeEntry) error {
	var shas strings.Builder
	var want []int
	for i, e := range entries {
		if e.Type == EntryFile || e.Type == EntrySymlink {
			shas.WriteString(e.SHA + "\n")
			want = append(want, i)
		}
	}
	if len(want) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, s.listTimeout)
	defer cancel()
	var out bytes.Buffer
	err := s.git.Stream(ctx, gitcmd.StreamOptions{Dir: dir, Stdin: strings.NewReader(shas.String()), Stdout: &out},
		"cat-file", "--batch-check=%(objectname) %(objectsize)")
	if err != nil {
		return fmt.Errorf("read sizes: %w", err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != len(want) {
		return fmt.Errorf("git cat-file printed %d sizes for %d objects", len(lines), len(want))
	}
	for k, i := range want {
		sha, size, _ := strings.Cut(lines[k], " ")
		n, err := strconv.ParseInt(size, 10, 64)
		if sha != entries[i].SHA || err != nil {
			return fmt.Errorf("unexpected git cat-file output: %q", lines[k])
		}
		entries[i].Size = n
	}
	return nil
}

// parseLsTree parses `git ls-tree -z --long`, a few entries at most (see
// lookup): one record per entry, each followed by a NUL.
func parseLsTree(out []byte) ([]TreeEntry, error) {
	records := strings.Split(string(out), "\x00")
	records = records[:len(records)-1] // after the last NUL
	entries := make([]TreeEntry, 0, len(records))
	for _, rec := range records {
		e, err := parseLsTreeRecord(rec, true)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// parseLsTreeRecord parses one record of `git ls-tree -z`:
// "<mode> <type> <sha>\t<name>", with " <size>" before the tab when long is
// true. The name is returned as git printed it. Without long, Size is -1.
func parseLsTreeRecord(rec string, long bool) (TreeEntry, error) {
	meta, name, ok := strings.Cut(rec, "\t")
	f := strings.Fields(meta)
	if want := 3; long && len(f) != want+1 || !long && len(f) != want || !ok {
		return TreeEntry{}, fmt.Errorf("unexpected git ls-tree output: %q", rec)
	}
	e := TreeEntry{Name: name, Mode: f[0], SHA: f[2], Type: entryType(f[0]), Size: -1}
	if long && (e.Type == EntryFile || e.Type == EntrySymlink) {
		size, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil {
			return TreeEntry{}, fmt.Errorf("unexpected size in git ls-tree output: %q", rec)
		}
		e.Size = size
	}
	return e, nil
}

func entryType(mode string) EntryType {
	switch mode {
	case "040000":
		return EntryDirectory
	case "120000":
		return EntrySymlink
	case "160000":
		return EntrySubmodule
	}
	return EntryFile
}

// isLFSPointer reports whether a small file is a Git LFS pointer.
func isLFSPointer(content []byte) bool {
	return bytes.HasPrefix(content, []byte("version https://git-lfs.github.com/spec/v1\n")) ||
		bytes.HasPrefix(content, []byte("version https://hawser.github.com/spec/v1\n")) // pre-1.0 LFS
}

// readBlob returns the first n bytes of a blob. It stops git once it has
// them, so a large file is never read whole.
func (s *Service) readBlob(ctx context.Context, dir, sha string, n int64) ([]byte, error) {
	if n <= 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, streamTimeout)
	defer cancel()
	stop, stopGit := context.WithCancel(ctx)
	defer stopGit()
	w := &prefixWriter{buf: make([]byte, 0, n), full: stopGit}
	err := s.git.Stream(stop, gitcmd.StreamOptions{Dir: dir, Stdout: w}, "cat-file", "blob", sha)
	if int64(len(w.buf)) == n {
		return w.buf, nil // git may have been stopped by us; that is no error
	}
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}
	return w.buf, nil
}

// prefixWriter keeps the first cap(buf) bytes written to it, then calls
// full and drops the rest.
type prefixWriter struct {
	buf  []byte
	full context.CancelFunc
}

func (w *prefixWriter) Write(p []byte) (int, error) {
	if room := cap(w.buf) - len(w.buf); room > 0 {
		w.buf = append(w.buf, p[:min(room, len(p))]...)
		if len(w.buf) == cap(w.buf) {
			w.full()
		}
	}
	return len(p), nil
}

// failingWriter remembers the first error of w, for example a client that
// went away, so that it is reported instead of git's reaction to it.
type failingWriter struct {
	w   io.Writer
	err error
}

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	n, err := f.w.Write(p)
	f.err = err
	return n, err
}
