package browse

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
)

// DiffStats are the totals of a diff.
type DiffStats struct {
	FilesChanged int
	Additions    int
	Deletions    int
}

// FileStatus is how a file changed.
type FileStatus int

// File statuses. Copies are not detected yet, so FileCopied is unused.
const (
	FileAdded FileStatus = iota + 1
	FileModified
	FileDeleted
	FileRenamed
	FileCopied
)

// FileDiff is one changed file.
type FileDiff struct {
	Status    FileStatus
	OldPath   string // empty for an added file
	NewPath   string // empty for a deleted file
	Additions int
	Deletions int
	Binary    bool
	Truncated bool   // the patch was too large and is left out
	Patch     []byte // hunks from the first "@@" line
}

// change is one file of a diff before its patch is read.
type change struct {
	FileDiff
	header   string // the "diff --git" line git prints for it
	sections int    // patch sections git prints for it: 2 for a type change
}

// diffArgs are the options shared by the file list and the patches:
// rename detection, and nothing from configuration that could change the
// output.
var diffArgs = []string{"-r", "-M", "--no-commit-id", "--no-ext-diff", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/"}

// diffFiles lists the files that differ between trees (two tree-ish, or
// "--root" and a commit), with their line counts, in git's order. It keeps
// the first keep files and only counts the others, so a commit that touches
// very many files costs time but not memory; stats are totals over all of
// them, and truncated tells whether files were left out.
func (s *Service) diffFiles(ctx context.Context, dir string, trees []string, keep int) (kept []change, stats DiffStats, truncated bool, err error) {
	p := diffFilesParser{keep: keep}
	args := append(append([]string{"diff-tree", "-z", "--raw", "--numstat"}, diffArgs...), trees...)
	if err := s.streamRecords(ctx, dir, p.record, args...); err != nil {
		return nil, DiffStats{}, false, fmt.Errorf("list changed files: %w", err)
	}
	if err := p.finish(); err != nil {
		return nil, DiffStats{}, false, err
	}
	return p.kept, p.stats, p.raws > keep, nil
}

// parseDiffFiles parses the whole output of `git diff-tree -z --raw
// --numstat` at once; diffFiles streams it through the same parser.
func parseDiffFiles(out []byte) ([]change, error) {
	p := diffFilesParser{keep: math.MaxInt}
	for _, rec := range bytes.SplitAfter(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		if rec[len(rec)-1] != 0 {
			return nil, fmt.Errorf("git diff-tree output does not end with a NUL: %q", rec)
		}
		if err := p.record(rec[:len(rec)-1]); err != nil {
			return nil, err
		}
	}
	if err := p.finish(); err != nil {
		return nil, err
	}
	return p.kept, nil
}

// diffFilesParser reads `git diff-tree -z --raw --numstat` record by record.
// Each file has a raw record (":<mode> <mode> <sha> <sha> <status>", then
// one path, or two for a rename), and git prints all of them before the
// numstat records ("<added>\t<deleted>\t<path>", or "<added>\t<deleted>\t"
// and two paths for a rename), in the same order. Paths are records of
// their own, so they are read by position, never by their content.
type diffFilesParser struct {
	keep    int
	kept    []change
	stats   DiffStats
	raws    int // raw records seen
	counted int // numstat records seen

	status byte     // the raw record whose paths come next
	paths  []string // its paths so far
	want   int      // paths still to come: of a raw record, or skipped after a numstat
	inRaw  bool     // the paths that come next belong to a raw record
}

// record handles one NUL-terminated record.
func (p *diffFilesParser) record(rec []byte) error {
	if p.want > 0 {
		p.want--
		if p.inRaw && p.raws <= p.keep {
			p.paths = append(p.paths, string(rec))
			if p.want == 0 {
				p.kept = append(p.kept, newChange(p.status, p.paths))
			}
		}
		return nil
	}
	tok := string(rec)
	if meta, ok := strings.CutPrefix(tok, ":"); ok && p.counted == 0 {
		f := strings.Fields(meta)
		if len(f) != 5 || f[4] == "" {
			return fmt.Errorf("unexpected git diff-tree record: %q", tok)
		}
		p.raws++
		p.status, p.paths, p.inRaw, p.want = f[4][0], nil, true, 1
		if p.status == 'R' || p.status == 'C' {
			p.want = 2
		}
		return nil
	}
	added, rest, ok1 := strings.Cut(tok, "\t")
	deleted, path, ok2 := strings.Cut(rest, "\t")
	if !ok1 || !ok2 {
		return fmt.Errorf("unexpected git diff-tree record: %q", tok)
	}
	a, errA := strconv.Atoi(added)
	d, errD := strconv.Atoi(deleted)
	binary := added == "-" && deleted == "-"
	if !binary && (errA != nil || errD != nil) {
		return fmt.Errorf("unexpected git diff-tree counts: %q", tok)
	}
	if p.counted >= p.raws {
		return fmt.Errorf("git diff-tree counted more files than it listed: %q", tok)
	}
	if p.counted < len(p.kept) {
		c := &p.kept[p.counted]
		c.Binary = binary
		if !binary {
			c.Additions, c.Deletions = a, d
		}
	}
	if !binary {
		p.stats.Additions += a
		p.stats.Deletions += d
	}
	p.counted++
	p.inRaw = false
	if path == "" { // a rename: the two paths follow
		p.want = 2
	}
	return nil
}

// finish checks that every listed file was counted.
func (p *diffFilesParser) finish() error {
	if p.want > 0 {
		return fmt.Errorf("truncated git diff-tree record: %d paths missing", p.want)
	}
	if p.counted != p.raws {
		return fmt.Errorf("git diff-tree listed %d files but counted %d", p.raws, p.counted)
	}
	p.stats.FilesChanged = p.raws
	return nil
}

// newChange builds a change from a raw record's status letter and paths.
func newChange(status byte, paths []string) change {
	c := change{sections: 1}
	from, to := paths[0], paths[len(paths)-1]
	switch status {
	case 'A':
		c.Status, c.NewPath = FileAdded, clean(to)
	case 'D':
		c.Status, c.OldPath = FileDeleted, clean(from)
	case 'R':
		c.Status, c.OldPath, c.NewPath = FileRenamed, clean(from), clean(to)
	case 'C':
		c.Status, c.OldPath, c.NewPath = FileCopied, clean(from), clean(to)
	case 'T':
		// git prints a type change as a deletion and an addition.
		c.Status, c.OldPath, c.NewPath, c.sections = FileModified, clean(from), clean(to), 2
	default:
		c.Status, c.OldPath, c.NewPath = FileModified, clean(from), clean(to)
	}
	c.header = "diff --git " + quotePath("a/"+from) + " " + quotePath("b/"+to)
	return c
}

// quotePath returns a path the way git prints it in a "diff --git" line with
// core.quotePath=false: control characters, double quotes and backslashes are
// escaped as in C, and the whole path then goes in double quotes. Bytes from
// 0x80 up stay as they are. Git decides this for each path on its own, so one
// path of a rename can be quoted and the other not.
func quotePath(p string) string {
	var b strings.Builder
	for i := range len(p) {
		switch c := p[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c >= '\a' && c <= '\r':
			b.WriteByte('\\')
			b.WriteByte("abtnvfr"[c-'\a'])
		case c < ' ' || c == 0x7f:
			fmt.Fprintf(&b, `\%03o`, c)
		default:
			b.WriteByte(c)
		}
	}
	if b.Len() == len(p) {
		return p // nothing was escaped
	}
	return `"` + b.String() + `"`
}

// diffPatches reads the patches of changes, which are the first files of
// the diff between trees, and returns the files with their patches.
func (s *Service) diffPatches(ctx context.Context, dir string, trees []string, changes []change) ([]FileDiff, error) {
	want := 0
	for _, c := range changes {
		want += c.sections
	}
	files := make([]FileDiff, len(changes))
	if want == 0 {
		return files, nil
	}

	ctx, cancel := context.WithTimeout(ctx, streamTimeout)
	defer cancel()
	stop, stopGit := context.WithCancel(ctx)
	defer stopGit()
	split := &patchSplitter{want: want, limit: patchBudget(changes), stop: stopGit, atStart: true}
	// core.quotePath=false keeps non-ASCII paths unquoted in the headers; see
	// quotePath for the rest.
	args := append(append([]string{"-c", "core.quotePath=false", "diff-tree", "-p", "--no-color"}, diffArgs...), trees...)
	err := s.git.Stream(stop, gitcmd.StreamOptions{Dir: dir, Stdout: split}, args...)
	split.flush()
	if err != nil && !split.stopped {
		return nil, fmt.Errorf("read patches: %w", err)
	}

	next := 0
	for i, c := range changes {
		f := c.FileDiff
		var patch []byte
		for range c.sections {
			if next >= len(split.sections) {
				if !split.stopped {
					return nil, fmt.Errorf("git printed %d patches for %d files", len(split.sections), len(changes))
				}
				f.Truncated = true // never reached: the total limit stopped git
				next++
				continue
			}
			sec := split.sections[next]
			next++
			if h := string(bytes.TrimSuffix(sec.header, []byte("\n"))); len(sec.header) < maxHeader && h != c.header {
				return nil, fmt.Errorf("patch %d is for %q, want %q", next-1, h, c.header)
			}
			f.Truncated = f.Truncated || sec.truncated
			patch = append(patch, sec.hunks...)
		}
		if !f.Binary && !f.Truncated && len(patch) > 0 {
			f.Patch = patch
		}
		files[i] = f
	}
	return files, nil
}

// headProbe is how much of a line patchSplitter needs to classify it.
const headProbe = len("diff --git ")

// maxHeader bounds the "diff --git" line kept per section; a longer one is
// not checked against the file list.
const maxHeader = 16 << 10

// section is the patch of one "diff --git" section.
type section struct {
	header    []byte // the "diff --git" line
	hunks     []byte // from the first "@@" line
	inHunks   bool
	truncated bool
}

// lineMode is what patchSplitter does with the current line.
type lineMode int

const (
	lineSkip   lineMode = iota // a header line such as "index ..." or "+++ b/x"
	lineHeader                 // the "diff --git" line
	lineHunk                   // a line of the hunks
)

// patchBudget returns how many bytes of patches a diff of changes keeps in
// all: maxTotalPatch, or less when the files' paths take more than
// maxDiffBytes - maxTotalPatch.
func patchBudget(changes []change) int {
	paths := 0
	for _, c := range changes {
		paths += len(c.OldPath) + len(c.NewPath)
	}
	return max(0, min(maxTotalPatch, maxDiffBytes-paths))
}

// patchSplitter receives the output of `git diff-tree -p` and splits it
// into sections at the lines that start with "diff --git ", which a patch
// line never does (those start with " ", "+", "-", "\" or "@@"). It keeps
// at most maxFilePatch bytes of hunks per section and limit in all, and
// stops git as soon as it has want sections or reaches the total limit.
// Memory stays bounded however long the lines are.
type patchSplitter struct {
	want     int
	limit    int // bytes of hunks kept in all, at most maxTotalPatch
	stop     context.CancelFunc
	sections []*section
	total    int  // bytes of hunks kept
	stopped  bool // stop was called, so git did not finish

	atStart bool   // the next byte starts a line
	head    []byte // the start of the current line, until it is classified
	mode    lineMode
}

func (p *patchSplitter) Write(b []byte) (int, error) {
	n := len(b)
	for len(b) > 0 && !p.stopped {
		if !p.atStart {
			seg := b
			if i := bytes.IndexByte(b, '\n'); i >= 0 {
				seg, p.atStart = b[:i+1], true
			}
			p.emit(seg)
			b = b[len(seg):]
			continue
		}
		take := min(headProbe-len(p.head), len(b))
		if i := bytes.IndexByte(b[:take], '\n'); i >= 0 {
			take = i + 1
		}
		p.head = append(p.head, b[:take]...)
		b = b[take:]
		if ended := p.head[len(p.head)-1] == '\n'; len(p.head) == headProbe || ended {
			p.startLine()
			p.atStart = ended
		}
	}
	return n, nil
}

// flush handles a last line without a newline.
func (p *patchSplitter) flush() {
	if len(p.head) > 0 && !p.stopped {
		p.startLine()
	}
}

// startLine classifies the line whose start is in head, then emits head.
func (p *patchSplitter) startLine() {
	switch {
	case bytes.HasPrefix(p.head, []byte("diff --git ")):
		if len(p.sections) == p.want {
			p.halt() // every wanted section is complete
			return
		}
		p.sections = append(p.sections, &section{})
		p.mode = lineHeader
	case len(p.sections) == 0:
		p.mode = lineSkip
	default:
		cur := p.sections[len(p.sections)-1]
		if !cur.inHunks && bytes.HasPrefix(p.head, []byte("@@")) {
			cur.inHunks = true
		}
		p.mode = lineSkip
		if cur.inHunks {
			p.mode = lineHunk
		}
	}
	p.emit(p.head)
	p.head = p.head[:0]
}

// emit handles bytes of the current line according to its mode.
func (p *patchSplitter) emit(seg []byte) {
	if len(p.sections) == 0 {
		return
	}
	cur := p.sections[len(p.sections)-1]
	switch p.mode {
	case lineHeader:
		if room := maxHeader - len(cur.header); room > 0 {
			cur.header = append(cur.header, seg[:min(room, len(seg))]...)
		}
	case lineHunk:
		if cur.truncated {
			return
		}
		perFile, overall := len(cur.hunks)+len(seg) > maxFilePatch, p.total+len(seg) > p.limit
		if perFile || overall {
			// The file's patch is left out, and its bytes free up room.
			p.total -= len(cur.hunks)
			cur.hunks, cur.truncated = nil, true
			if overall && !perFile {
				p.halt() // the commit's patches are full: later files are left out too
			}
			return
		}
		cur.hunks = append(cur.hunks, seg...)
		p.total += len(seg)
	}
}

func (p *patchSplitter) halt() {
	p.stopped = true
	p.stop()
}
