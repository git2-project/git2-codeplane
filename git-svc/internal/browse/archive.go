package browse

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/google/uuid"

	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
	"github.com/git2-project/git2-codeplane/git-svc/internal/telemetry"
)

// MaxArchives is how many archives one Service writes at once. Each one is a
// git archive that reads a whole tree, and CI asks for many at the same
// moment, so the rest are refused with ErrBusy instead of waiting; the
// caller tries again later (ADR 0016).
const MaxArchives = 8

// ErrBusy is returned by OpenArchive when MaxArchives archives are open.
var ErrBusy = errors.New("too many archives at once")

// Archive is a commit found by OpenArchive, ready to be written by
// WriteArchive. It holds one of the MaxArchives slots until Close.
type Archive struct {
	Ref       string // the request's ref, or the default branch
	CommitSHA string
	dir       string
	release   func()
}

// Close frees the archive's slot. Calling it again does nothing.
func (a Archive) Close() {
	if a.release != nil {
		a.release()
	}
}

// OpenArchive finds the commit at ref (the default branch if empty), for
// WriteArchive, and takes a slot for it. A repository without commits has no
// ref to archive. When MaxArchives archives are open, it returns ErrBusy.
// The caller must Close the archive once it is written or abandoned.
func (s *Service) OpenArchive(ctx context.Context, id uuid.UUID, ref string) (Archive, error) {
	r, err := s.open(ctx, id)
	if err != nil {
		return Archive{}, err
	}
	res, err := s.resolve(ctx, r, ref)
	if errors.Is(err, errEmpty) {
		err = ErrRefNotFound
	}
	if err != nil {
		return Archive{}, err
	}
	// The slot is taken after the cheap lookups, so that a wrong request
	// still gets its own error, and before git archive starts.
	select {
	case s.archives <- struct{}{}:
		telemetry.ArchivesInFlight.Inc()
	default:
		telemetry.ArchivesRefused.Inc()
		return Archive{}, ErrBusy
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			<-s.archives
			telemetry.ArchivesInFlight.Dec()
		})
	}
	return Archive{Ref: res.ref, CommitSHA: res.commit, dir: r.dir, release: release}, nil
}

// WriteArchive writes the files of a's commit to w as a tar archive, exactly
// as committed (ADR 0016). If w fails, git stops and the error is returned.
//
// git archive applies the .gitattributes of the archived tree by default:
// export-ignore leaves files out, and export-subst and line-ending
// attributes change content. With --worktree-attributes it reads them from
// the working tree instead, which a bare repository does not have. git-svc
// writes no info/attributes and no global attributes file either, and git
// reads no system one (gitcmd sets GIT_ATTR_NOSYSTEM), so nothing is
// applied. tar.umask=022 gives the modes of a usual checkout: 0644, and
// 0755 for executables and directories.
func (s *Service) WriteArchive(ctx context.Context, a Archive, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, streamTimeout)
	defer cancel()
	failed := &failingWriter{w: w}
	err := s.git.Stream(ctx, gitcmd.StreamOptions{Dir: a.dir, Stdout: failed},
		"-c", "tar.umask=022", "archive", "--format=tar", "--worktree-attributes", a.CommitSHA)
	if failed.err != nil {
		return failed.err
	}
	if err != nil {
		return fmt.Errorf("archive commit: %w", err)
	}
	return nil
}
