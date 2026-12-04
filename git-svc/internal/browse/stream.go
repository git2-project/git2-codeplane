package browse

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
)

// maxRecord bounds one NUL-terminated record of git's output, such as a
// path. A longer one fails the call instead of filling memory (ADR 0013).
// It is a variable so that tests can lower it.
var maxRecord = 64 << 10

// errRecordTooLong is returned for a record over maxRecord.
var errRecordTooLong = errors.New("git printed a record longer than git-svc reads")

// streamRecords runs git with args and calls fn with each NUL-terminated
// record of its output as git writes it, so the output is never held whole.
// fn's argument is only valid during the call. The call is bounded like
// gitcmd.Run's calls (listTimeout). An error from fn stops git and is
// returned.
func (s *Service) streamRecords(ctx context.Context, dir string, fn func(rec []byte) error, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, s.listTimeout)
	defer cancel()
	w := &recordWriter{fn: fn}
	err := s.git.Stream(ctx, gitcmd.StreamOptions{Dir: dir, Stdout: w}, args...)
	switch {
	case w.err != nil:
		return w.err
	case err != nil:
		return err
	case len(w.rec) > 0 || w.tooLong:
		return fmt.Errorf("git output does not end with a NUL: %q", w.rec)
	}
	return nil
}

// recordWriter splits what it is written at NUL bytes and passes each
// record to fn. It keeps at most maxRecord bytes of the current record.
type recordWriter struct {
	fn      func([]byte) error
	rec     []byte
	tooLong bool
	err     error
}

func (w *recordWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, 0)
		part := p
		if i >= 0 {
			part = p[:i]
		}
		if room := maxRecord - len(w.rec); len(part) > room {
			w.tooLong = true
			part = part[:max(room, 0)]
		}
		w.rec = append(w.rec, part...)
		if i < 0 {
			break
		}
		if w.tooLong {
			w.err = fmt.Errorf("%w (%d bytes)", errRecordTooLong, maxRecord)
		} else {
			w.err = w.fn(w.rec)
		}
		if w.err != nil {
			return 0, w.err
		}
		w.rec, w.tooLong = w.rec[:0], false
		p = p[i+1:]
	}
	return n, nil
}
