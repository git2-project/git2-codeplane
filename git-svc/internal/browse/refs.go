package browse

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/git2-project/git2-codeplane/git-svc/internal/repo"
)

// Branch is one branch.
type Branch struct {
	Name      string
	Commit    Commit
	Default   bool
	Protected bool // a rule of a protected branch names it (ADR 0018)
}

// Tag is one tag.
type Tag struct {
	Name      string
	Commit    *Commit // nil if the tag does not lead to a commit
	Annotated bool
	Message   string // message of an annotated tag

	raw       string // the name as git printed it, which need not be UTF-8
	commitSHA string // the commit it leads to directly or through one tag, until Commit is read
	nested    bool   // it points to another tag, so Commit is found by peeling
}

// BranchPage is one page of ListBranches.
type BranchPage struct {
	Branches      []Branch
	NextPageToken string
}

// TagPage is one page of ListTags.
type TagPage struct {
	Tags          []Tag
	NextPageToken string
}

// ListBranches returns one page of branches whose name contains query
// (case-insensitively): the default branch first, then by name.
//
// Only the names and tips of all branches are read; the commits are read
// for this page only, so the cost does not grow with the size of the
// commits on other pages.
func (s *Service) ListBranches(ctx context.Context, id uuid.UUID, query string, pageSize int32, pageToken string) (BranchPage, error) {
	if len(query) > maxQueryLen {
		return BranchPage{}, invalid("query", fmt.Sprintf("must be at most %d bytes", maxQueryLen))
	}
	size, after, err := pageArgs(id, pageSize, pageToken)
	if err != nil {
		return BranchPage{}, err
	}
	r, err := s.open(ctx, id)
	if err != nil {
		return BranchPage{}, err
	}
	records, err := s.forEachRef(ctx, r.dir, []string{"refname:strip=2", "objectname"}, "refs/heads/")
	if err != nil {
		return BranchPage{}, err
	}
	rules, err := s.repos.ListBranchProtections(ctx, id)
	if err != nil {
		return BranchPage{}, err
	}
	protected := make(map[string]bool, len(rules))
	for _, p := range rules {
		protected[p.Branch] = true
	}

	query = strings.ToLower(query)
	var items []sorted[Branch]
	for _, rec := range records {
		name := clean(rec[0])
		if !strings.Contains(strings.ToLower(name), query) {
			continue
		}
		// Commit holds only the tip until the page is known.
		b := Branch{Name: name, Commit: Commit{SHA: rec[1]}, Default: rec[0] == r.defaultBranch, Protected: protected[rec[0]]}
		key := refKey{Rank: 1, Name: []byte(rec[0])}
		if b.Default {
			key.Rank = 0
		}
		items = append(items, sorted[Branch]{key: key, item: b})
	}
	page, next := paginate(items, after, size, id)

	shas := make([]string, len(page))
	for i, b := range page {
		shas[i] = b.Commit.SHA
	}
	commits, err := s.readCommits(ctx, r.dir, shas)
	if err != nil {
		return BranchPage{}, err
	}
	for i := range page {
		page[i].Commit = commits[page[i].Commit.SHA]
	}
	return BranchPage{Branches: page, NextPageToken: next}, nil
}

// tagAtoms describe a tag for sorting and paging: its name, its object and
// that object's type, its date, and the object an annotated tag points to.
var tagAtoms = []string{"refname:strip=2", "objectname", "objecttype", "creatordate:unix", "*objectname", "*objecttype"}

// ListTags returns one page of tags, newest first, then by name.
//
// Only the names, objects and dates of all tags are read; messages and
// commits are read for this page only, so the cost does not grow with the
// messages of tags on other pages.
func (s *Service) ListTags(ctx context.Context, id uuid.UUID, pageSize int32, pageToken string) (TagPage, error) {
	size, after, err := pageArgs(id, pageSize, pageToken)
	if err != nil {
		return TagPage{}, err
	}
	r, err := s.open(ctx, id)
	if err != nil {
		return TagPage{}, err
	}
	records, err := s.forEachRef(ctx, r.dir, tagAtoms, "refs/tags/")
	if err != nil {
		return TagPage{}, err
	}

	items := make([]sorted[Tag], 0, len(records))
	for _, rec := range records {
		t := Tag{Name: clean(rec[0]), raw: rec[0]}
		switch rec[2] {
		case "tag":
			t.Annotated = true
			switch rec[5] {
			case "commit":
				t.commitSHA = rec[4]
			case "tag":
				t.nested = true
			}
		case "commit":
			t.commitSHA = rec[1]
		}
		// A missing date (a tag object without a tagger) sorts as oldest.
		date, _ := strconv.ParseInt(rec[3], 10, 64)
		items = append(items, sorted[Tag]{key: refKey{Time: date, Name: []byte(rec[0])}, item: t})
	}
	page, next := paginate(items, after, size, id)
	if err := s.completeTags(ctx, r.dir, page); err != nil {
		return TagPage{}, err
	}
	return TagPage{Tags: page, NextPageToken: next}, nil
}

// completeTags reads the messages and commits of one page of tags. A tag
// deleted since the page was listed keeps no message; its objects are still
// there, so its commit is found.
func (s *Service) completeTags(ctx context.Context, dir string, page []Tag) error {
	var annotated, shas []string
	for _, t := range page {
		if t.Annotated {
			annotated = append(annotated, "refs/tags/"+t.raw)
		}
		if t.commitSHA != "" {
			shas = append(shas, t.commitSHA)
		}
	}

	messages := map[string]string{}
	if len(annotated) > 0 {
		records, err := s.forEachRef(ctx, dir, []string{"refname", "contents", "contents:signature"}, annotated...)
		if err != nil {
			return err
		}
		for _, rec := range records {
			messages[rec[0]] = tagMessage(rec[1], rec[2])
		}
	}
	commits, err := s.readCommits(ctx, dir, shas)
	if err != nil {
		return err
	}

	for i := range page {
		t := &page[i]
		t.Message = messages["refs/tags/"+t.raw]
		switch {
		case t.commitSHA != "":
			c := commits[t.commitSHA]
			t.Commit = &c
		case t.nested:
			// Only this page's nested tags cost git calls, so pushing many
			// of them cannot slow down every request.
			if t.Commit, err = s.peelTag(ctx, dir, t.raw); err != nil {
				return err
			}
		}
	}
	return nil
}

// tagMessage returns the message of an annotated tag from its %(contents),
// which ends with the signature of a signed tag, and %(contents:signature).
// The atoms %(contents:subject) and %(contents:body) leave the signature out
// too, but the subject joins the lines of a first paragraph.
func tagMessage(contents, signature string) string {
	return clean(strings.TrimRight(strings.TrimSuffix(contents, signature), "\n"))
}

// peelTag returns the commit a tag leads to through other tags, or nil if
// it leads to a tree or a file. It is needed because the "*" atoms of
// for-each-ref may stop after one tag, depending on git's version.
func (s *Service) peelTag(ctx context.Context, dir, name string) (*Commit, error) {
	sha, ok, err := s.revParse(ctx, dir, "refs/tags/"+name+"^{commit}")
	if err != nil || !ok {
		return nil, err
	}
	c, err := s.readCommit(ctx, dir, sha)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// refKey orders refs: by Rank, then newest Time first, then by Name in
// byte order. Name is the ref's raw name, as git printed it. It is not a
// string because a ref name need not be UTF-8: in a page token, JSON would
// replace the invalid bytes of a string, and the key would not come back the
// same.
type refKey struct {
	Rank int    `json:"k,omitempty"`
	Time int64  `json:"t,omitempty"`
	Name []byte `json:"n"`
}

func compareKeys(a, b refKey) int {
	return cmp.Or(cmp.Compare(a.Rank, b.Rank), cmp.Compare(b.Time, a.Time), bytes.Compare(a.Name, b.Name))
}

// sorted is an item with its sort key.
type sorted[T any] struct {
	key  refKey
	item T
}

// refCursor is the position after the last ref of a page. The next page
// starts after Key, so it stays correct when refs change between requests.
type refCursor struct {
	Repo uuid.UUID `json:"r"` // the token is only valid for this repository
	Key  refKey    `json:"a"`
}

// pageArgs checks the page size and decodes the page token, if any.
func pageArgs(id uuid.UUID, pageSize int32, token string) (int, *refKey, error) {
	size, err := repo.PageSize(pageSize)
	if err != nil {
		return 0, nil, err
	}
	if token == "" {
		return size, nil, nil
	}
	var c refCursor
	if err := repo.DecodePageToken(token, &c); err != nil || c.Repo != id {
		return 0, nil, invalid("page_token", "is invalid or was issued for another repository")
	}
	return size, &c.Key, nil
}

// paginate sorts items and returns those after the cursor, at most size,
// with the token for the next page.
func paginate[T any](items []sorted[T], after *refKey, size int, id uuid.UUID) ([]T, string) {
	slices.SortFunc(items, func(a, b sorted[T]) int { return compareKeys(a.key, b.key) })
	if after != nil {
		start, _ := slices.BinarySearchFunc(items, *after, func(e sorted[T], k refKey) int {
			if compareKeys(e.key, k) <= 0 {
				return -1
			}
			return 1
		})
		items = items[start:]
	}
	next := ""
	if len(items) > size {
		items = items[:size]
		next = repo.EncodePageToken(refCursor{Repo: id, Key: items[size-1].key})
	}
	page := make([]T, len(items))
	for i, it := range items {
		page[i] = it.item
	}
	return page, next
}
