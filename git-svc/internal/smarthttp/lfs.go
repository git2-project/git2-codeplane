package smarthttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/git2-project/git2-codeplane/git-svc/internal/repo"
	"github.com/git2-project/git2-codeplane/git-svc/internal/storage"
)

// Git LFS over HTTP (ADR 0019): the batch API with the basic transfer
// adapter, which an unmodified git-lfs client uses.
//
//	POST /<id>.git/info/lfs/objects/batch   which objects to send or fetch, and where
//	GET  /<id>.git/info/lfs/objects/<oid>   download one object
//	PUT  /<id>.git/info/lfs/objects/<oid>   upload one object
//
// There is no locking API (FR-37): /info/lfs/locks answers 404, which
// git-lfs accepts. As for Git, git-svc does not authorize: the gateway lets
// only readers download and only writers upload. An upload needs
// X-Git2-User-Id, like a push.

// HeaderRepoURL is the repository's URL as the client used it, such as
// https://git2.example/alice/assets.git. The gateway sets it on LFS requests,
// so that the batch API can send the client back to the gateway. Without it,
// git-svc builds URLs to itself.
const HeaderRepoURL = "X-Git2-Repo-Url"

// lfsMediaType is the content type of the batch API's requests and answers.
const lfsMediaType = "application/vnd.git-lfs+json"

// Limits of the batch API.
const (
	// maxBatchBody bounds a batch request. git-lfs sends at most 100
	// objects, about 10 KB.
	maxBatchBody = 1 << 20
	// maxBatchObjects bounds the objects of one batch request.
	maxBatchObjects = 1000
	// DefaultMaxLFSTransfers bounds the LFS downloads and uploads that run
	// at once. git-lfs runs 8 per client.
	DefaultMaxLFSTransfers = 64
)

// LFSObjects stores Git LFS objects. *storage.Store implements it.
type LFSObjects interface {
	// HasLFSObject reports whether the repository has the object, and its
	// size.
	HasLFSObject(id uuid.UUID, oid string) (size int64, ok bool, err error)
	// OpenLFSObject opens an object; storage.ErrLFSObjectNotFound if it is
	// missing.
	OpenLFSObject(id uuid.UUID, oid string) (*os.File, int64, error)
	// PutLFSObject stores an object after checking its hash and size; size
	// is -1 when unknown. See storage.Store.PutLFSObject for its errors.
	PutLFSObject(ctx context.Context, id uuid.UUID, oid string, size int64, r io.Reader) error
	// MaxLFSObjectSize is the largest object PutLFSObject takes; 0 for no
	// limit.
	MaxLFSObjectSize() int64
}

// batchRequest is the body of POST .../info/lfs/objects/batch.
type batchRequest struct {
	Operation string        `json:"operation"`
	Transfers []string      `json:"transfers"`
	Objects   []batchObject `json:"objects"`
	HashAlgo  string        `json:"hash_algo"`
}

// batchObject is one object of a batch request or answer.
type batchObject struct {
	OID     string                 `json:"oid"`
	Size    int64                  `json:"size"`
	Actions map[string]batchAction `json:"actions,omitempty"`
	Error   *batchError            `json:"error,omitempty"`
}

// batchAction tells the client where to send or fetch one object.
type batchAction struct {
	Href string `json:"href"`
}

// batchError is the error of one object in a batch answer.
type batchError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// batchResponse is the answer to a batch request.
type batchResponse struct {
	Transfer string        `json:"transfer"`
	Objects  []batchObject `json:"objects"`
	HashAlgo string        `json:"hash_algo"`
}

// lfsBatch answers a batch request: for a download, where each object is;
// for an upload, where to send each object that is missing.
func (s *Server) lfsBatch(w http.ResponseWriter, r *http.Request) {
	var req batchRequest
	body := http.MaxBytesReader(w, r.Body, maxBatchBody)
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			lfsError(w, http.StatusRequestEntityTooLarge, "the batch request is too large")
			return
		}
		lfsError(w, http.StatusUnprocessableEntity, "the batch request is not valid JSON")
		return
	}
	upload := false
	switch req.Operation {
	case "download":
	case "upload":
		upload = true
	default:
		lfsError(w, http.StatusUnprocessableEntity, `operation must be "download" or "upload"`)
		return
	}
	if req.HashAlgo != "" && req.HashAlgo != "sha256" {
		lfsError(w, http.StatusConflict, "only the sha256 hash algorithm is supported")
		return
	}
	if len(req.Transfers) > 0 && !slices.Contains(req.Transfers, "basic") {
		lfsError(w, http.StatusUnprocessableEntity, "only the basic transfer adapter is supported")
		return
	}
	if len(req.Objects) > maxBatchObjects {
		lfsError(w, http.StatusUnprocessableEntity, fmt.Sprintf("at most %d objects per batch request", maxBatchObjects))
		return
	}

	id, ok := s.lfsPrepare(w, r, upload)
	if !ok {
		return
	}
	base := repoURL(r, id)
	resp := batchResponse{Transfer: "basic", HashAlgo: "sha256", Objects: make([]batchObject, 0, len(req.Objects))}
	for _, o := range req.Objects {
		out, err := s.batchObject(id, base, o, upload)
		if err != nil {
			noteError(w, err)
			lfsError(w, http.StatusInternalServerError, "internal error")
			return
		}
		resp.Objects = append(resp.Objects, out)
	}
	w.Header().Set("Content-Type", lfsMediaType)
	noCache(w.Header())
	_ = json.NewEncoder(w).Encode(resp)
}

// batchObject answers for one object of a batch request.
func (s *Server) batchObject(id uuid.UUID, base string, o batchObject, upload bool) (batchObject, error) {
	out := batchObject{OID: o.OID, Size: o.Size}
	if !storage.ValidOID(o.OID) {
		out.Error = &batchError{Code: http.StatusUnprocessableEntity, Message: "oid must be 64 lowercase hex characters (SHA-256)"}
		return out, nil
	}
	if o.Size < 0 {
		out.Error = &batchError{Code: http.StatusUnprocessableEntity, Message: "size must not be negative"}
		return out, nil
	}
	size, ok, err := s.opts.LFS.HasLFSObject(id, o.OID)
	if err != nil {
		return out, err
	}
	href := base + "/info/lfs/objects/" + o.OID
	switch {
	case upload && ok:
		// The server has it: no action, so the client does not send it.
	case upload:
		if limit := s.opts.LFS.MaxLFSObjectSize(); limit > 0 && o.Size > limit {
			out.Error = &batchError{Code: http.StatusUnprocessableEntity, Message: fmt.Sprintf("the object is larger than the limit of %d bytes", limit)}
			return out, nil
		}
		out.Actions = map[string]batchAction{"upload": {Href: href}}
	case ok:
		out.Size = size
		out.Actions = map[string]batchAction{"download": {Href: href}}
	default:
		out.Error = &batchError{Code: http.StatusNotFound, Message: "object not found"}
	}
	return out, nil
}

// lfsDownload sends one object.
func (s *Server) lfsDownload(w http.ResponseWriter, r *http.Request) {
	id, ok := s.lfsPrepare(w, r, false)
	if !ok {
		return
	}
	oid := r.PathValue("oid")
	if !storage.ValidOID(oid) {
		lfsError(w, http.StatusNotFound, "object not found")
		return
	}
	release, ok := s.acquireLFSSlot(w)
	if !ok {
		return
	}
	defer release()

	f, _, err := s.opts.LFS.OpenLFSObject(id, oid)
	switch {
	case errors.Is(err, storage.ErrLFSObjectNotFound):
		lfsError(w, http.StatusNotFound, "object not found")
		return
	case errors.Is(err, storage.ErrTrashed), errors.Is(err, storage.ErrNoFiles):
		lfsError(w, http.StatusNotFound, "repository not found")
		return
	case err != nil:
		noteError(w, err)
		lfsError(w, http.StatusInternalServerError, "internal error")
		return
	}
	defer func() { _ = f.Close() }()
	w.Header().Set("Content-Type", "application/octet-stream")
	// Objects never change, so ranges are safe and git-lfs may resume.
	http.ServeContent(w, r, "", time.Time{}, f)
}

// lfsUpload receives one object. The object is kept only if its SHA-256 is
// the OID of the URL and, when the client sent Content-Length, its size
// matches.
func (s *Server) lfsUpload(w http.ResponseWriter, r *http.Request) {
	id, ok := s.lfsPrepare(w, r, true)
	if !ok {
		return
	}
	oid := r.PathValue("oid")
	if !storage.ValidOID(oid) {
		lfsError(w, http.StatusUnprocessableEntity, "oid must be 64 lowercase hex characters (SHA-256)")
		return
	}
	limit := s.opts.LFS.MaxLFSObjectSize()
	if limit > 0 && r.ContentLength > limit {
		lfsError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the object is larger than the limit of %d bytes", limit))
		return
	}
	release, ok := s.acquireLFSSlot(w)
	if !ok {
		return
	}
	defer release()

	guarded := &guardedBody{r: r.Body, rc: http.NewResponseController(w), timeout: s.opts.StallTimeout}
	defer guarded.close()
	err := s.opts.LFS.PutLFSObject(r.Context(), id, oid, r.ContentLength, guarded)
	switch {
	case err == nil, errors.Is(err, storage.ErrLFSObjectExists):
		// Another upload stored the same content first.
		w.WriteHeader(http.StatusOK)
	case errors.Is(err, errBodyStalled):
		noteError(w, err)
		answerStalled(w)
	case errors.Is(err, storage.ErrTooLarge):
		lfsError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the object is larger than the limit of %d bytes", limit))
	case errors.Is(err, storage.ErrLFSHashMismatch):
		lfsError(w, http.StatusUnprocessableEntity, "the content does not match the oid (SHA-256)")
	case errors.Is(err, storage.ErrLFSSizeMismatch):
		lfsError(w, http.StatusUnprocessableEntity, "the content does not have the announced size")
	case errors.Is(err, storage.ErrTrashed), errors.Is(err, storage.ErrNoFiles):
		lfsError(w, http.StatusNotFound, "repository not found")
	case r.Context().Err() != nil:
		noteError(w, err) // the client went away; nobody reads an answer
	default:
		noteError(w, err)
		lfsError(w, http.StatusInternalServerError, "internal error")
	}
}

// lfsPrepare checks what every LFS request needs: a repository ID in the
// path, a live repository and, for an upload, the user. When the request
// cannot go on, it has answered it and returns ok = false.
func (s *Server) lfsPrepare(w http.ResponseWriter, r *http.Request, upload bool) (uuid.UUID, bool) {
	name, isGit := strings.CutSuffix(r.PathValue("repo"), ".git")
	id, err := repo.ParseID("id", name)
	if !isGit || err != nil {
		lfsError(w, http.StatusNotFound, "repository not found")
		return uuid.Nil, false
	}
	if upload {
		if _, err := repo.ParseID(HeaderUserID, r.Header.Get(HeaderUserID)); err != nil {
			lfsError(w, http.StatusForbidden, "uploading needs a signed-in user")
			return uuid.Nil, false
		}
	}
	switch _, err := s.opts.Repos.Get(r.Context(), id); {
	case errors.Is(err, repo.ErrNotFound):
		lfsError(w, http.StatusNotFound, "repository not found")
		return uuid.Nil, false
	case err != nil:
		noteError(w, err)
		lfsError(w, http.StatusInternalServerError, "internal error")
		return uuid.Nil, false
	}
	return id, true
}

// acquireLFSSlot takes one of the slots for LFS transfers, like
// acquireGitSlot.
func (s *Server) acquireLFSSlot(w http.ResponseWriter) (release func(), ok bool) {
	select {
	case s.lfsSlots <- struct{}{}:
		return func() { <-s.lfsSlots }, true
	default:
		noteError(w, errors.New("too many LFS transfers are running"))
		w.Header().Set("Retry-After", busyRetryAfter)
		lfsError(w, http.StatusServiceUnavailable, "too many LFS transfers are running; try again later")
		return nil, false
	}
}

// repoURL returns the repository's URL as the client sees it, without a
// trailing slash: the gateway's X-Git2-Repo-Url if it is a valid http(s)
// URL, else git-svc's own address from the request.
func repoURL(r *http.Request, id uuid.UUID) string {
	if v := r.Header.Get(HeaderRepoURL); v != "" {
		if u, err := url.Parse(v); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" &&
			u.User == nil && u.RawQuery == "" && u.Fragment == "" && strings.HasSuffix(u.Path, ".git") {
			return strings.TrimSuffix(u.String(), "/")
		}
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/" + id.String() + ".git"
}

// lfsError answers with the JSON error body git-lfs shows to the user.
func lfsError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", lfsMediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	b, _ := json.Marshal(map[string]string{"message": message})
	_, _ = w.Write(append(b, '\n'))
}
