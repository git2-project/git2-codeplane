// Package smarthttp serves Git's smart HTTP protocol, so that a standard
// git client can clone, fetch and push, and the health endpoints of
// git-svc's HTTP port (ADR 0012):
//
//	GET  /<id>.git/info/refs?service=git-upload-pack   refs, for clone and fetch
//	POST /<id>.git/git-upload-pack                     clone and fetch
//	GET  /<id>.git/info/refs?service=git-receive-pack  refs, for push
//	POST /<id>.git/git-receive-pack                    push
//	GET  /healthz                                      the process is up
//	GET  /readyz                                       the database is reachable
//
// The protocol is git's own: every Git request runs git upload-pack or git
// receive-pack with --stateless-rpc and streams the request and the
// response through it.
//
// git-svc does not authenticate. The gateway signs the user in, turns
// /<owner>/<repo>.git into the repository ID and sets X-Git2-User-Id
// (gateway contract v0). A push without that header is refused. For a push
// the gateway also sends the pusher's level on the repository in
// X-Git2-Repo-Role, which the rules of protected branches use (ADR 0018).
package smarthttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
	"github.com/git2-project/git2-codeplane/git-svc/internal/repo"
	"github.com/git2-project/git2-codeplane/git-svc/internal/storage"
)

// HeaderUserID carries the ID of the signed-in user. The gateway sets it
// and removes any value the client sent.
const HeaderUserID = "X-Git2-User-Id"

// HeaderRepoRole carries the pusher's level on the repository: "read",
// "write" or "maintain", after the cap of the token's scope. The gateway
// sets it and removes any value the client sent. Without it a push counts
// as "write", the lowest level the gateway lets push (ADR 0018).
const HeaderRepoRole = "X-Git2-Repo-Role"

// headerRequestID is the gateway's request ID, logged with each request.
const headerRequestID = "X-Request-Id"

// Default limits; Options can change them.
const (
	// DefaultMaxPushSize bounds the pack of one push. Git enforces it
	// (receive.maxInputSize) and tells the client why the push failed.
	DefaultMaxPushSize = 2 << 30 // 2 GiB
	// DefaultMaxFetchRequestSize bounds the body of a clone or fetch
	// request after decompression. It holds the client's wants and haves,
	// never a pack; git's own http-backend allows 10 MB.
	DefaultMaxFetchRequestSize = 64 << 20 // 64 MiB
	// DefaultMaxPushCommandsSize bounds the ref updates of one push after
	// decompression, which git keeps in memory. 64 MiB is about 500,000 refs.
	DefaultMaxPushCommandsSize = 64 << 20 // 64 MiB
	// DefaultStallTimeout is how long one read from or write to a client may
	// take. It matches the idle timeout of the gateway, so a stalled client
	// costs the same on both.
	DefaultStallTimeout = 5 * time.Minute
	// DefaultMaxGitOperations bounds the clones, fetches, pushes and ref
	// advertisements that run at once. Each runs at least one git process.
	DefaultMaxGitOperations = 32
	// DefaultForcedCheckTimeout bounds finding the forced updates of a push.
	DefaultForcedCheckTimeout = 30 * time.Second
)

const (
	// maxGitDuration bounds one clone, fetch or push.
	maxGitDuration = 2 * time.Hour
	// readyTimeout bounds the readiness check.
	readyTimeout = 2 * time.Second
	// readHeaderTimeout and idleTimeout protect the server from clients
	// that hold connections open. Bodies and responses are bounded by the
	// stall timeout instead: a large push can take long, but not in silence.
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 2 * time.Minute
	// bodyCloseGrace bounds looking for the end of a request body that git did
	// not read to its end.
	bodyCloseGrace = time.Second
	// busyRetryAfter is the Retry-After header, in seconds, of the answer
	// sent when too many Git operations are running.
	busyRetryAfter = "30"
)

// Repositories finds live repositories.
type Repositories interface {
	// Get returns repo.ErrNotFound for an unknown or deleted repository.
	Get(ctx context.Context, id uuid.UUID) (repo.Repository, error)
}

// Pushes records pushes that changed refs.
type Pushes interface {
	// RecordPush returns repo.ErrNotFound if the repository was deleted.
	RecordPush(ctx context.Context, p repo.Push) error
}

// Rules reads the rules of protected branches.
type Rules interface {
	// ListBranchProtections returns repo.ErrNotFound if the repository was
	// deleted.
	ListBranchProtections(ctx context.Context, id uuid.UUID) ([]repo.BranchProtection, error)
}

// Options configure a Server. Log, Layout, Git, Repos, Pushes and Rules are
// required.
type Options struct {
	Log    *slog.Logger
	Layout *storage.Layout
	Git    *gitcmd.Runner
	Repos  Repositories
	Pushes Pushes
	Rules  Rules
	// Executable is the git-svc binary that the pre-receive hook runs as
	// `<Executable> hook pre-receive`. Empty means the running binary. In
	// tests that is the test binary, whose TestMain must hand those
	// arguments to hook.Main.
	Executable string
	// Ready reports whether git-svc's dependencies are reachable; /readyz
	// calls it. Nil means always ready.
	Ready func(context.Context) error
	// MaxPushSize, MaxFetchRequestSize and MaxPushCommandsSize are in bytes;
	// zero means the default, as for the limits below.
	MaxPushSize         int64
	MaxFetchRequestSize int64
	MaxPushCommandsSize int64
	// StallTimeout bounds one read from or write to a client.
	StallTimeout time.Duration
	// MaxGitOperations bounds the Git operations that run at once; more get
	// 503 instead of waiting.
	MaxGitOperations int
	// ForcedCheckTimeout bounds finding the forced updates of a push.
	ForcedCheckTimeout time.Duration
}

// Server is git-svc's HTTP server.
type Server struct {
	opts Options
	mux  *http.ServeMux
	http *http.Server

	// gitSlots holds one token per running Git operation.
	gitSlots chan struct{}

	// pushCtx bounds pushes instead of the request's context: once git has
	// taken a push, the push completes and is recorded even if the client
	// goes away. It ends only when a shutdown runs out of time.
	pushCtx      context.Context
	cancelPushes context.CancelFunc
}

// New builds the server and installs its hooks: post-receive, which reports
// pushed refs, and pre-receive, which applies the rules of protected
// branches. It fails if the hooks cannot run.
func New(opts Options) (*Server, error) {
	if opts.MaxPushSize <= 0 {
		opts.MaxPushSize = DefaultMaxPushSize
	}
	if opts.MaxFetchRequestSize <= 0 {
		opts.MaxFetchRequestSize = DefaultMaxFetchRequestSize
	}
	if opts.MaxPushCommandsSize <= 0 {
		opts.MaxPushCommandsSize = DefaultMaxPushCommandsSize
	}
	if opts.StallTimeout <= 0 {
		opts.StallTimeout = DefaultStallTimeout
	}
	if opts.MaxGitOperations <= 0 {
		opts.MaxGitOperations = DefaultMaxGitOperations
	}
	if opts.ForcedCheckTimeout <= 0 {
		opts.ForcedCheckTimeout = DefaultForcedCheckTimeout
	}
	if opts.Executable == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("find the git-svc binary for the pre-receive hook: %w", err)
		}
		opts.Executable = exe
	}
	if err := installHooks(opts.Layout.HooksDir(), opts.Executable); err != nil {
		return nil, err
	}
	if err := checkHooks(opts.Layout.HooksDir(), opts.Layout.TmpDir()); err != nil {
		return nil, err
	}

	s := &Server{opts: opts, mux: http.NewServeMux(), gitSlots: make(chan struct{}, opts.MaxGitOperations)}
	s.pushCtx, s.cancelPushes = context.WithCancel(context.Background())

	s.mux.HandleFunc("GET /healthz", s.healthz)
	s.mux.HandleFunc("GET /readyz", s.readyz)
	s.mux.HandleFunc("GET /{repo}/info/refs", s.infoRefs)
	s.mux.HandleFunc("POST /{repo}/"+serviceUploadPack, s.rpc(serviceUploadPack))
	s.mux.HandleFunc("POST /{repo}/"+serviceReceivePack, s.rpc(serviceReceivePack))

	s.http = &http.Server{
		Handler:           s,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(opts.Log.Handler(), slog.LevelWarn),
	}
	return s, nil
}

// Serve serves on lis until Shutdown is called; then it returns nil.
func (s *Server) Serve(lis net.Listener) error {
	if err := s.http.Serve(lis); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Shutdown stops accepting connections and waits for in-flight requests,
// pushes included, to finish. If ctx ends first, the remaining git
// processes are stopped and their connections closed.
func (s *Server) Shutdown(ctx context.Context) {
	if err := s.http.Shutdown(ctx); err != nil {
		s.cancelPushes()
		_ = s.http.Close()
	}
	s.cancelPushes()
}

// ServeHTTP routes a request and writes one log line for it.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &recorder{ResponseWriter: w, rc: http.NewResponseController(w), stallTimeout: s.opts.StallTimeout}
	body := &countingBody{ReadCloser: r.Body}
	r.Body = body

	s.mux.ServeHTTP(rec, r)
	// net/http sends the end of the response after this method returns, and
	// that write needs a deadline too. net/http clears it afterwards, so it
	// does not reach the connection's next request.
	rec.extendWriteDeadline()

	status := rec.status
	if status == 0 {
		status = http.StatusOK // the handler wrote nothing
	}
	level := slog.LevelInfo
	switch {
	case r.URL.Path == "/healthz" || r.URL.Path == "/readyz":
		// Probes call them every few seconds.
		level = slog.LevelDebug
		if status >= http.StatusInternalServerError {
			level = slog.LevelWarn
		}
	case status >= http.StatusInternalServerError:
		level = slog.LevelError
	}
	attrs := []slog.Attr{
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path),
		slog.Int("status", status),
		slog.Int64("bytes_in", body.n),
		slog.Int64("bytes_out", rec.written),
		slog.Float64("duration_ms", float64(time.Since(start).Microseconds())/1000),
	}
	if v := r.URL.Query().Get("service"); v != "" {
		attrs = append(attrs, slog.String("service", v))
	}
	if v := r.Header.Get(headerRequestID); v != "" {
		attrs = append(attrs, slog.String("request_id", v))
	}
	if v := r.Header.Get(HeaderUserID); v != "" {
		attrs = append(attrs, slog.String("user_id", v))
	}
	if rec.err != nil {
		attrs = append(attrs, slog.String("err", rec.err.Error()))
	}
	s.opts.Log.LogAttrs(r.Context(), level, "http request", attrs...)
}

// healthz reports that the process is up.
func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ok\n")
}

// readyz reports whether git-svc can serve requests.
func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	if s.opts.Ready != nil {
		ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
		defer cancel()
		if err := s.opts.Ready(ctx); err != nil {
			noteError(w, err)
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ok\n")
}

// recorder notes a response's status and size, and an error to log with
// the request, for the access log. It also puts a deadline on every write.
type recorder struct {
	http.ResponseWriter
	rc           *http.ResponseController
	stallTimeout time.Duration
	status       int
	written      int64
	err          error // logged, never sent to the client
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	r.extendWriteDeadline()
	n, err := r.ResponseWriter.Write(p)
	r.written += int64(n)
	return n, err
}

// extendWriteDeadline gives the next write, and the flush after it, the stall
// timeout to complete. Without a deadline a client that stops reading blocks
// the write for good, and git with it: stopping git does not help, because
// os/exec waits for the write that takes git's output to the client.
//
// The server's WriteTimeout cannot do this, as it would bound the whole
// response, however fast the client reads.
func (r *recorder) extendWriteDeadline() {
	_ = r.rc.SetWriteDeadline(time.Now().Add(r.stallTimeout))
}

// Unwrap lets http.ResponseController reach the connection, to flush.
func (r *recorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// noteError attaches err to the request's log line. The first error wins.
func noteError(w http.ResponseWriter, err error) {
	if rec, ok := w.(*recorder); ok && rec.err == nil {
		rec.err = err
	}
}

// countingBody counts the bytes read from a request body.
type countingBody struct {
	io.ReadCloser
	n int64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n += int64(n)
	return n, err
}
