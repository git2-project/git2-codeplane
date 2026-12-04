package browse

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// GetTree keeps at most maxTreeEntries entries while git prints the
// directory, yet a directory that git prints last still comes first, and
// the kept files have their sizes.
func TestGetTreeOverTheLimitKeepsTheFirstEntries(t *testing.T) {
	e := newEnv(t)
	id := e.newRepo(t)
	w := e.newWork(t, id)
	blob := w.stdin(t, "same\n", "hash-object", "-w", "--stdin")
	sub := w.stdin(t, "100644 blob "+blob+"\tinside\n", "mktree")
	var entries strings.Builder
	for i := range maxTreeEntries + 1 {
		fmt.Fprintf(&entries, "100644 blob %s\tf%05d\n", blob, i)
	}
	// git prints "zzz" after every "f…" file: the answer puts it first.
	entries.WriteString("040000 tree " + sub + "\tzzz\n")
	tree := w.stdin(t, entries.String(), "mktree")
	commit := w.stdin(t, "wide\n", "-c", "user.name=T", "-c", "user.email=t@example.com", "commit-tree", tree)
	w.push(t, commit+":refs/heads/main")

	got, err := e.svc.GetTree(t.Context(), id, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != maxTreeEntries || !got.Truncated {
		t.Fatalf("GetTree() = %d entries, truncated %v; want %d, truncated", len(got.Entries), got.Truncated, maxTreeEntries)
	}
	first, second, last := got.Entries[0], got.Entries[1], got.Entries[maxTreeEntries-1]
	if first.Name != "zzz" || first.Type != EntryDirectory || first.Size != -1 {
		t.Errorf("first entry = %+v, want the directory zzz", first)
	}
	if second.Name != "f00000" || second.Size != 5 || second.Path != "f00000" {
		t.Errorf("second entry = %+v, want f00000 with size 5", second)
	}
	if want := fmt.Sprintf("f%05d", maxTreeEntries-2); last.Name != want || last.Size != 5 {
		t.Errorf("last entry = %+v, want %s with size 5", last, want)
	}
}

// With more files than maxDiffFiles, GetCommit keeps the first ones with
// their line counts, and its stats are still totals over every file.
func TestGetCommitOverTheLimitCountsEveryFile(t *testing.T) {
	e := newEnv(t)
	id := e.newRepo(t)
	w := e.newWork(t, id)
	files := map[string]string{}
	total := 0
	for i := range maxDiffFiles + 5 {
		files[fmt.Sprintf("f%03d.txt", i)] = strings.Repeat("line\n", i+1)
		total += i + 1
	}
	sha := w.commit(t, 1000, "many", files)
	w.push(t, "HEAD:refs/heads/main")

	d, err := e.svc.GetCommit(t.Context(), id, sha)
	if err != nil {
		t.Fatal(err)
	}
	if d.Stats != (DiffStats{FilesChanged: maxDiffFiles + 5, Additions: total}) || !d.Truncated || len(d.Files) != maxDiffFiles {
		t.Fatalf("GetCommit() = stats %+v, truncated %v, %d files; want totals over %d files", d.Stats, d.Truncated, len(d.Files), maxDiffFiles+5)
	}
	for i, f := range d.Files {
		if want := fmt.Sprintf("f%03d.txt", i); f.NewPath != want || f.Additions != i+1 {
			t.Errorf("file %d = %s with %d additions, want %s with %d", i, f.NewPath, f.Additions, want, i+1)
		}
	}
}

// A listing that runs out of time fails, instead of answering with what it
// read so far.
func TestListingsRunOutOfTime(t *testing.T) {
	e := newEnv(t)
	s := newSample(t, e)
	e.svc.listTimeout = time.Nanosecond
	if _, err := e.svc.GetTree(t.Context(), s.id, "", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("GetTree() error = %v, want %v", err, context.DeadlineExceeded)
	}
	if _, err := e.svc.GetCommit(t.Context(), s.id, s.c2); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("GetCommit() error = %v, want %v", err, context.DeadlineExceeded)
	}
}

// A record longer than maxRecord fails the call instead of filling memory.
func TestListingRecordTooLong(t *testing.T) {
	e := newEnv(t)
	s := newSample(t, e)
	defer func(old int) { maxRecord = old }(maxRecord)
	maxRecord = 16 // shorter than "<mode> <type> <sha>\t<name>"
	if _, err := e.svc.GetTree(t.Context(), s.id, "", ""); !errors.Is(err, errRecordTooLong) {
		t.Errorf("GetTree() error = %v, want %v", err, errRecordTooLong)
	}
	if _, err := e.svc.GetCommit(t.Context(), s.id, s.c2); !errors.Is(err, errRecordTooLong) {
		t.Errorf("GetCommit() error = %v, want %v", err, errRecordTooLong)
	}
}

// recordWriter finds records however git's output is cut into writes.
func TestRecordWriter(t *testing.T) {
	out := "first\x00\x00third, longer\x00"
	for _, size := range []int{1, 2, 5, len(out)} {
		var got []string
		w := &recordWriter{fn: func(rec []byte) error {
			got = append(got, string(rec))
			return nil
		}}
		for i := 0; i < len(out); i += size {
			if _, err := w.Write([]byte(out[i:min(i+size, len(out))])); err != nil {
				t.Fatal(err)
			}
		}
		if want := []string{"first", "", "third, longer"}; !slices.Equal(got, want) || len(w.rec) != 0 {
			t.Errorf("writes of %d bytes: records %q, rest %q; want %q", size, got, w.rec, want)
		}
	}

	// An error from fn stops the writer.
	stop := errors.New("stop")
	w := &recordWriter{fn: func([]byte) error { return stop }}
	if _, err := w.Write([]byte("a\x00b\x00")); !errors.Is(err, stop) {
		t.Errorf("Write() error = %v, want fn's", err)
	}
	if _, err := w.Write([]byte("c\x00")); !errors.Is(err, stop) {
		t.Errorf("Write() after an error = %v, want fn's again", err)
	}
}
