package server

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/git2-project/git2-codeplane/gen/go/git/v1"
)

// TestLFSBackupAndRestoreOverGRPC copies a repository's LFS objects out with
// ListLFSObjects and GetLFSObject, and back in with PutLFSObject after
// RestoreBundle, as backup-svc and git2ctl restore do.
func TestLFSBackupAndRestoreOverGRPC(t *testing.T) {
	forEachMode(t, func(t *testing.T, env *testEnv) {
		r := env.create(t, &gitv1.CreateRepositoryRequest{OwnerId: env.newOwner(t), Name: "assets"})
		id := uuid.MustParse(r.GetId())

		// An empty object, a small one and one that needs several messages.
		large := make([]byte, 200<<10)
		if _, err := rand.Read(large); err != nil {
			t.Fatal(err)
		}
		contents := map[string][]byte{}
		for _, c := range [][]byte{{}, []byte("small"), large} {
			oid := sha256Hex(c)
			contents[oid] = c
			if err := env.store.PutLFSObject(t.Context(), id, oid, int64(len(c)), bytes.NewReader(c)); err != nil {
				t.Fatal(err)
			}
		}

		// Backup: page through the objects, then read each.
		var listed []*gitv1.LFSObject
		token := ""
		for {
			page, err := env.bundles.ListLFSObjects(t.Context(), &gitv1.ListLFSObjectsRequest{RepositoryId: r.GetId(), PageSize: 2, PageToken: token})
			if err != nil {
				t.Fatalf("ListLFSObjects() error = %v", err)
			}
			listed = append(listed, page.GetObjects()...)
			if token = page.GetNextPageToken(); token == "" {
				break
			}
		}
		if len(listed) != len(contents) {
			t.Fatalf("listed %d objects, want %d", len(listed), len(contents))
		}
		backup := map[string][]byte{}
		for i, o := range listed {
			if i > 0 && listed[i-1].GetOid() >= o.GetOid() {
				t.Errorf("objects not sorted by OID: %s before %s", listed[i-1].GetOid(), o.GetOid())
			}
			data, err := env.getLFSObject(t, r.GetId(), o.GetOid())
			if err != nil {
				t.Fatalf("GetLFSObject(%s) error = %v", o.GetOid(), err)
			}
			if !bytes.Equal(data, contents[o.GetOid()]) || int64(len(data)) != o.GetSizeBytes() {
				t.Errorf("GetLFSObject(%s) = %d bytes, want %d", o.GetOid(), len(data), o.GetSizeBytes())
			}
			backup[o.GetOid()] = data
		}

		// A new server: the database came back, the files did not.
		if err := os.RemoveAll(env.layout.RepoPath(id)); err != nil {
			t.Fatal(err)
		}
		events := env.count(t, `SELECT count(*) FROM git_svc.outbox WHERE aggregate_id = $1`, id)

		oid := sha256Hex([]byte("small"))
		err := env.putLFSObject(t, &gitv1.PutLFSObjectRequest{RepositoryId: r.GetId(), Oid: oid, SizeBytes: 5}, []byte("small"), 64<<10)
		wantCode(t, "PutLFSObject before RestoreBundle", err, codes.FailedPrecondition)

		if err := env.restoreBundle(t, r.GetId(), nil, bundleChunk); err != nil {
			t.Fatal(err)
		}
		for oid, data := range backup {
			req := &gitv1.PutLFSObjectRequest{RepositoryId: r.GetId(), Oid: oid, SizeBytes: int64(len(data))}
			if err := env.putLFSObject(t, req, data, 50<<10); err != nil {
				t.Fatalf("PutLFSObject(%s) error = %v", oid, err)
			}
		}
		for oid, data := range contents {
			got, err := env.getLFSObject(t, r.GetId(), oid)
			if err != nil || !bytes.Equal(got, data) {
				t.Errorf("after restore GetLFSObject(%s) = %d bytes, %v; want %d bytes", oid, len(got), err, len(data))
			}
		}

		// A retried restore sends everything again: ALREADY_EXISTS, nothing
		// changes.
		err = env.putLFSObject(t, &gitv1.PutLFSObjectRequest{RepositoryId: r.GetId(), Oid: oid, SizeBytes: 5}, []byte("small"), 64<<10)
		wantCode(t, "second PutLFSObject", err, codes.AlreadyExists)

		// A restore is not a push: no event.
		if got := env.count(t, `SELECT count(*) FROM git_svc.outbox WHERE aggregate_id = $1`, id); got != events {
			t.Errorf("%d outbox rows after the restore, want %d", got, events)
		}
		assertEmptyDir(t, env.layout.TmpDir())
	})
}

func TestLFSErrors(t *testing.T) {
	forEachMode(t, func(t *testing.T, env *testEnv) {
		owner := env.newOwner(t)
		live := env.create(t, &gitv1.CreateRepositoryRequest{OwnerId: owner, Name: "live"})
		other := env.create(t, &gitv1.CreateRepositoryRequest{OwnerId: owner, Name: "other"})
		deleted := env.create(t, &gitv1.CreateRepositoryRequest{OwnerId: owner, Name: "deleted"})
		if _, err := env.client.DeleteRepository(t.Context(), &gitv1.DeleteRepositoryRequest{Id: deleted.GetId()}); err != nil {
			t.Fatal(err)
		}
		content := []byte("content")
		oid := sha256Hex(content)

		for _, tt := range []struct {
			name string
			id   string
			oid  string
			want codes.Code
		}{
			{"malformed id", "../x", oid, codes.InvalidArgument},
			{"malformed oid", live.GetId(), strings.ToUpper(oid), codes.InvalidArgument},
			{"missing oid", live.GetId(), "", codes.InvalidArgument},
			{"unknown repository", uuid.NewString(), oid, codes.NotFound},
			{"deleted repository", deleted.GetId(), oid, codes.NotFound},
		} {
			_, err := env.getLFSObject(t, tt.id, tt.oid)
			wantCode(t, "GetLFSObject with "+tt.name, err, tt.want)
			err = env.putLFSObject(t, &gitv1.PutLFSObjectRequest{RepositoryId: tt.id, Oid: tt.oid, SizeBytes: int64(len(content))}, content, 64<<10)
			wantCode(t, "PutLFSObject with "+tt.name, err, tt.want)
			if tt.oid == oid {
				_, err = env.bundles.ListLFSObjects(t.Context(), &gitv1.ListLFSObjectsRequest{RepositoryId: tt.id})
				wantCode(t, "ListLFSObjects with "+tt.name, err, tt.want)
			}
		}

		// A live repository without the object: the backup must fail.
		_, err := env.getLFSObject(t, live.GetId(), oid)
		wantCode(t, "GetLFSObject of a missing object", err, codes.DataLoss)

		// Paging.
		_, err = env.bundles.ListLFSObjects(t.Context(), &gitv1.ListLFSObjectsRequest{RepositoryId: live.GetId(), PageSize: -1})
		wantCode(t, "ListLFSObjects with a negative page size", err, codes.InvalidArgument)
		_, err = env.bundles.ListLFSObjects(t.Context(), &gitv1.ListLFSObjectsRequest{RepositoryId: live.GetId(), PageToken: "x"})
		wantCode(t, "ListLFSObjects with a bad token", err, codes.InvalidArgument)
		for _, c := range []string{"a", "b"} {
			if err := env.putLFSObject(t, &gitv1.PutLFSObjectRequest{RepositoryId: other.GetId(), Oid: sha256Hex([]byte(c)), SizeBytes: 1}, []byte(c), 1); err != nil {
				t.Fatal(err)
			}
		}
		page, err := env.bundles.ListLFSObjects(t.Context(), &gitv1.ListLFSObjectsRequest{RepositoryId: other.GetId(), PageSize: 1})
		if err != nil || page.GetNextPageToken() == "" {
			t.Fatalf("ListLFSObjects(page_size 1) = %v, %v; want a next page", page, err)
		}
		_, err = env.bundles.ListLFSObjects(t.Context(), &gitv1.ListLFSObjectsRequest{RepositoryId: live.GetId(), PageToken: page.GetNextPageToken()})
		wantCode(t, "ListLFSObjects with another repository's token", err, codes.InvalidArgument)
		empty, err := env.bundles.ListLFSObjects(t.Context(), &gitv1.ListLFSObjectsRequest{RepositoryId: live.GetId()})
		if err != nil || len(empty.GetObjects()) != 0 || empty.GetNextPageToken() != "" {
			t.Errorf("ListLFSObjects(no objects) = %v, %v; want an empty page", empty, err)
		}

		// Content that does not match.
		req := func(size int64) *gitv1.PutLFSObjectRequest {
			return &gitv1.PutLFSObjectRequest{RepositoryId: live.GetId(), Oid: oid, SizeBytes: size}
		}
		err = env.putLFSObject(t, req(int64(len(content))), []byte("CONTENT"), 64<<10)
		wantCode(t, "PutLFSObject with other content", err, codes.InvalidArgument)
		err = env.putLFSObject(t, req(int64(len(content))+1), content, 64<<10)
		wantCode(t, "PutLFSObject with fewer bytes than size_bytes", err, codes.InvalidArgument)
		err = env.putLFSObject(t, req(int64(len(content))-1), content, 64<<10)
		wantCode(t, "PutLFSObject with more bytes than size_bytes", err, codes.InvalidArgument)
		err = env.putLFSObject(t, req(-1), content, 64<<10)
		wantCode(t, "PutLFSObject with a negative size", err, codes.InvalidArgument)

		stream, err := env.bundles.PutLFSObject(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		_, err = stream.CloseAndRecv()
		wantCode(t, "PutLFSObject without messages", err, codes.InvalidArgument)

		stream, err = env.bundles.PutLFSObject(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, msg := range []*gitv1.PutLFSObjectRequest{req(int64(len(content))), {Oid: oid, Data: content}} {
			if err := stream.Send(msg); err != nil {
				break // the server answered early; CloseAndRecv has its status
			}
		}
		_, err = stream.CloseAndRecv()
		wantCode(t, "PutLFSObject with oid in a later message", err, codes.InvalidArgument)

		// Over the LFS limit: refused before any data, with the limit named.
		env.store.SetMaxLFSObjectSize(int64(len(content)) - 1)
		err = env.putLFSObject(t, req(int64(len(content))), content, 64<<10)
		wantCode(t, "PutLFSObject over the size limit", err, codes.ResourceExhausted)
		if st, _ := status.FromError(err); !strings.Contains(st.Message(), "GIT2_GITSVC_MAX_LFS_OBJECT_SIZE") {
			t.Errorf("PutLFSObject over the size limit: message %q, want the variable", st.Message())
		}
		env.store.SetMaxLFSObjectSize(0)

		// Nothing was kept, and the object can still be stored.
		assertEmptyDir(t, env.layout.TmpDir())
		if err := env.putLFSObject(t, req(int64(len(content))), content, 3); err != nil {
			t.Errorf("PutLFSObject after failed ones: %v", err)
		}
	})
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// getLFSObject reads a whole object with GetLFSObject.
func (e *testEnv) getLFSObject(t *testing.T, id, oid string) ([]byte, error) {
	t.Helper()
	stream, err := e.bundles.GetLFSObject(t.Context(), &gitv1.GetLFSObjectRequest{RepositoryId: id, Oid: oid})
	if err != nil {
		return nil, err
	}
	var data []byte
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return data, nil
		}
		if err != nil {
			return data, err
		}
		if len(msg.GetData()) == 0 || len(msg.GetData()) > bundleChunk {
			t.Errorf("GetLFSObject message of %d bytes, want 1 to %d", len(msg.GetData()), bundleChunk)
		}
		data = append(data, msg.GetData()...)
	}
}

// putLFSObject calls PutLFSObject with first as the first message and data
// in pieces of chunk bytes.
func (e *testEnv) putLFSObject(t *testing.T, first *gitv1.PutLFSObjectRequest, data []byte, chunk int) error {
	t.Helper()
	stream, err := e.bundles.PutLFSObject(t.Context())
	if err != nil {
		return err
	}
	msg := first
	for {
		n := min(chunk, len(data))
		msg.Data, data = data[:n], data[n:]
		if err := stream.Send(msg); err != nil {
			break // the server answered early; CloseAndRecv has its status
		}
		if len(data) == 0 {
			break
		}
		msg = &gitv1.PutLFSObjectRequest{}
	}
	_, err = stream.CloseAndRecv()
	return err
}
