package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// lfsContent returns content and its OID.
func lfsContent(s string) ([]byte, string) {
	sum := sha256.Sum256([]byte(s))
	return []byte(s), hex.EncodeToString(sum[:])
}

// newLFSRepo returns a Store with one empty repository.
func newLFSRepo(t *testing.T) (*Store, *Layout, uuid.UUID) {
	t.Helper()
	s, l, _ := newStore(t)
	id := uuid.New()
	if err := s.Init(t.Context(), id, "main"); err != nil {
		t.Fatal(err)
	}
	return s, l, id
}

func TestValidOID(t *testing.T) {
	_, oid := lfsContent("x")
	tests := []struct {
		oid  string
		want bool
	}{
		{oid, true},
		{strings.Repeat("0", 64), true},
		{"", false},
		{oid[:63], false},
		{oid + "0", false},
		{strings.ToUpper(oid), false},
		{strings.Repeat("g", 64), false},
		{"../" + oid[3:], false},
	}
	for _, tt := range tests {
		if got := ValidOID(tt.oid); got != tt.want {
			t.Errorf("ValidOID(%q) = %v, want %v", tt.oid, got, tt.want)
		}
	}
}

func TestPutAndOpenLFSObject(t *testing.T) {
	s, l, id := newLFSRepo(t)
	content, oid := lfsContent("large file content")

	if err := s.PutLFSObject(t.Context(), id, oid, int64(len(content)), bytes.NewReader(content)); err != nil {
		t.Fatalf("PutLFSObject() error = %v", err)
	}
	// Where git-lfs keeps objects in a bare repository.
	want := filepath.Join(l.RepoPath(id), "lfs", "objects", oid[:2], oid[2:4], oid)
	if got, err := os.ReadFile(want); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("object file = %q, %v; want %q", got, err, content)
	}

	size, ok, err := s.HasLFSObject(id, oid)
	if err != nil || !ok || size != int64(len(content)) {
		t.Errorf("HasLFSObject() = %d, %v, %v; want %d, true, nil", size, ok, err, len(content))
	}

	f, size, err := s.OpenLFSObject(id, oid)
	if err != nil {
		t.Fatalf("OpenLFSObject() error = %v", err)
	}
	got, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil || !bytes.Equal(got, content) || size != int64(len(content)) {
		t.Errorf("OpenLFSObject() read %q (size %d), %v; want %q", got, size, err, content)
	}

	// Again: nothing changes.
	err = s.PutLFSObject(t.Context(), id, oid, int64(len(content)), bytes.NewReader(content))
	if !errors.Is(err, ErrLFSObjectExists) {
		t.Errorf("second PutLFSObject() error = %v, want ErrLFSObjectExists", err)
	}
	assertEmptyDir(t, l.TmpDir())
}

func TestPutLFSObjectOfUnknownSize(t *testing.T) {
	s, _, id := newLFSRepo(t)
	s.SetMaxLFSObjectSize(100)
	content, oid := lfsContent(strings.Repeat("a", 100)) // exactly the limit
	if err := s.PutLFSObject(t.Context(), id, oid, -1, bytes.NewReader(content)); err != nil {
		t.Fatalf("PutLFSObject() error = %v", err)
	}
	if size, ok, err := s.HasLFSObject(id, oid); err != nil || !ok || size != 100 {
		t.Errorf("HasLFSObject() = %d, %v, %v; want 100, true, nil", size, ok, err)
	}
}

func TestPutLFSObjectRefusals(t *testing.T) {
	content, oid := lfsContent("0123456789")
	n := int64(len(content))
	tests := []struct {
		name  string
		oid   string
		size  int64
		data  []byte
		limit int64
		want  error
		read  bool // whether the data may be read at all
	}{
		{name: "wrong content", oid: oid, size: n, data: []byte("9876543210"), want: ErrLFSHashMismatch, read: true},
		{name: "fewer bytes", oid: oid, size: n, data: content[:5], want: ErrLFSSizeMismatch, read: true},
		{name: "more bytes", oid: oid, size: n - 1, data: content, want: ErrLFSSizeMismatch, read: true},
		{name: "announced over the limit", oid: oid, size: n, data: content, limit: n - 1, want: ErrTooLarge},
		{name: "unknown size over the limit", oid: oid, size: -1, data: content, limit: n - 1, want: ErrTooLarge, read: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, l, id := newLFSRepo(t)
			s.SetMaxLFSObjectSize(tt.limit)
			read := false
			r := readerFunc(func(p []byte) (int, error) {
				read = true
				if len(tt.data) == 0 {
					return 0, io.EOF
				}
				c := copy(p, tt.data)
				tt.data = tt.data[c:]
				return c, nil
			})
			err := s.PutLFSObject(t.Context(), id, tt.oid, tt.size, r)
			if !errors.Is(err, tt.want) {
				t.Fatalf("PutLFSObject() error = %v, want %v", err, tt.want)
			}
			if read && !tt.read {
				t.Error("PutLFSObject read the data before refusing it")
			}
			if _, ok, _ := s.HasLFSObject(id, oid); ok {
				t.Error("the refused object was stored")
			}
			assertEmptyDir(t, l.TmpDir())
		})
	}
}

func TestPutLFSObjectReadError(t *testing.T) {
	s, l, id := newLFSRepo(t)
	_, oid := lfsContent("x")
	boom := errors.New("connection lost")
	err := s.PutLFSObject(t.Context(), id, oid, 1, readerFunc(func([]byte) (int, error) { return 0, boom }))
	if !errors.Is(err, boom) {
		t.Fatalf("PutLFSObject() error = %v, want %v", err, boom)
	}
	assertEmptyDir(t, l.TmpDir())
}

func TestPutLFSObjectWithoutRepository(t *testing.T) {
	s, l, id := newLFSRepo(t)
	content, oid := lfsContent("x")

	other := uuid.New()
	if err := s.PutLFSObject(t.Context(), other, oid, 1, bytes.NewReader(content)); !errors.Is(err, ErrNoFiles) {
		t.Errorf("PutLFSObject(no files) error = %v, want ErrNoFiles", err)
	}

	if err := s.Trash(id); err != nil {
		t.Fatal(err)
	}
	if err := s.PutLFSObject(t.Context(), id, oid, 1, bytes.NewReader(content)); !errors.Is(err, ErrTrashed) {
		t.Errorf("PutLFSObject(trashed) error = %v, want ErrTrashed", err)
	}
	if _, err := os.Lstat(l.RepoPath(other)); err == nil {
		t.Error("PutLFSObject created a repository directory")
	}
}

// A delete that moves the repository to the trash during an upload must not
// leave an empty repository directory behind.
func TestPutLFSObjectDuringDelete(t *testing.T) {
	s, l, id := newLFSRepo(t)
	content, oid := lfsContent("uploaded while the repository was deleted")
	data := bytes.NewReader(content)
	r := readerFunc(func(p []byte) (int, error) {
		n, err := data.Read(p)
		if errors.Is(err, io.EOF) {
			if trashErr := s.Trash(id); trashErr != nil {
				t.Errorf("Trash() error = %v", trashErr)
			}
		}
		return n, err
	})
	err := s.PutLFSObject(t.Context(), id, oid, int64(len(content)), r)
	if !errors.Is(err, ErrTrashed) {
		t.Fatalf("PutLFSObject() error = %v, want ErrTrashed", err)
	}
	if _, err := os.Lstat(l.RepoPath(id)); err == nil {
		t.Error("PutLFSObject recreated the repository directory")
	}
	assertEmptyDir(t, l.TmpDir())
}

func TestOpenLFSObjectErrors(t *testing.T) {
	s, _, id := newLFSRepo(t)
	_, oid := lfsContent("never uploaded")

	if _, _, err := s.OpenLFSObject(id, oid); !errors.Is(err, ErrLFSObjectNotFound) {
		t.Errorf("OpenLFSObject(missing object) error = %v, want ErrLFSObjectNotFound", err)
	}
	if _, ok, err := s.HasLFSObject(id, oid); ok || err != nil {
		t.Errorf("HasLFSObject(missing object) = %v, %v; want false, nil", ok, err)
	}
	if _, _, err := s.OpenLFSObject(uuid.New(), oid); !errors.Is(err, ErrNoFiles) {
		t.Errorf("OpenLFSObject(no files) error = %v, want ErrNoFiles", err)
	}
	if _, _, err := s.OpenLFSObject(id, "../../config"); err == nil {
		t.Error("OpenLFSObject accepted an invalid OID")
	}
	if err := s.Trash(id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.OpenLFSObject(id, oid); !errors.Is(err, ErrTrashed) {
		t.Errorf("OpenLFSObject(trashed) error = %v, want ErrTrashed", err)
	}
}

func TestListLFSObjects(t *testing.T) {
	s, l, id := newLFSRepo(t)

	got, more, err := s.ListLFSObjects(id, "", 10)
	if err != nil || len(got) != 0 || more {
		t.Fatalf("ListLFSObjects(no objects) = %v, %v, %v; want empty", got, more, err)
	}

	var want []LFSObject
	for i := range 7 {
		content, oid := lfsContent(fmt.Sprintf("object %d %s", i, strings.Repeat("x", i)))
		if err := s.PutLFSObject(t.Context(), id, oid, int64(len(content)), bytes.NewReader(content)); err != nil {
			t.Fatal(err)
		}
		want = append(want, LFSObject{OID: oid, Size: int64(len(content))})
	}
	slices.SortFunc(want, func(a, b LFSObject) int { return strings.Compare(a.OID, b.OID) })

	// Files that are not complete objects are never listed.
	objects := filepath.Join(l.RepoPath(id), "lfs", "objects")
	junk := []string{
		filepath.Join(objects, "README"),
		filepath.Join(objects, want[0].OID[:2], want[0].OID[2:4], "partial"),
		filepath.Join(objects, want[0].OID[:2], want[0].OID[2:4], strings.Repeat("f", 64)), // wrong directory
	}
	for _, f := range junk {
		if err := os.WriteFile(f, []byte("junk"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var all []LFSObject
	after := ""
	for pages := 0; ; pages++ {
		page, more, err := s.ListLFSObjects(id, after, 3)
		if err != nil {
			t.Fatalf("ListLFSObjects(%q) error = %v", after, err)
		}
		all = append(all, page...)
		if !more {
			break
		}
		if pages > 5 || len(page) != 3 {
			t.Fatalf("page %d has %d objects, more = true", pages, len(page))
		}
		after = page[len(page)-1].OID
	}
	if fmt.Sprint(all) != fmt.Sprint(want) {
		t.Errorf("listed\n%v\nwant\n%v", all, want)
	}

	if _, _, err := s.ListLFSObjects(uuid.New(), "", 10); !errors.Is(err, ErrNoFiles) {
		t.Errorf("ListLFSObjects(no files) error = %v, want ErrNoFiles", err)
	}
}

// Trash moves the repository directory, LFS objects included.
func TestTrashTakesLFSObjects(t *testing.T) {
	s, l, id := newLFSRepo(t)
	content, oid := lfsContent("goes to the trash")
	if err := s.PutLFSObject(t.Context(), id, oid, int64(len(content)), bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	if err := s.Trash(id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(l.TrashPath(id), "lfs", "objects", oid[:2], oid[2:4], oid)); err != nil {
		t.Errorf("object not in the trash: %v", err)
	}
}

func TestRemoveLFSUploadLeftovers(t *testing.T) {
	s, l, id := newLFSRepo(t)
	leftover := filepath.Join(l.TmpDir(), id.String()+lfsUploadMark+"123")
	other := filepath.Join(l.TmpDir(), id.String()) // a create in progress
	for _, f := range []string{leftover, other} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.RemoveLFSUploadLeftovers(); err != nil || n != 1 {
		t.Fatalf("RemoveLFSUploadLeftovers() = %d, %v; want 1, nil", n, err)
	}
	if _, err := os.Lstat(leftover); err == nil {
		t.Error("leftover upload still there")
	}
	if _, err := os.Lstat(other); err != nil {
		t.Errorf("other file removed: %v", err)
	}
}
