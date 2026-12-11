# 0019. Git LFS over HTTPS

- Status: Proposed; needs Ceyda (gateway route) and Bilge (Dash download, still open)
- Date: 2026-12-11
- Issue: #45 (FR-37, NFR-27, FR-30); backups of the objects in #46 and ADR 0015

## Context

FR-37: "Git LFS shall work over HTTPS with Git permissions, without locking", tested with "read-only user cannot upload". NFR-27: an unmodified `git-lfs` client must work.

Before this change a push of LFS files failed:
- git-svc served only the Git protocol (ADR 0012).
- The gateway forwards only `info/refs`, `git-upload-pack` and `git-receive-pack` to it.

Fixed limits:
- git-svc does not authorize (ADR 0008). The gateway signs users in and checks access.
- A repository's files live under one directory that create, trash and restore move with one rename (ADR 0005).
- One git-svc serves a storage root.

## Decision

**The batch API, on the smart HTTP port.** git-svc serves the [Git LFS batch API](https://github.com/git-lfs/git-lfs/blob/main/docs/api/batch.md) under the repository's Git URL, where `git-lfs` looks for it by default (`<remote>/info/lfs`):

| Request | What |
|---|---|
| `POST /<id>.git/info/lfs/objects/batch` | which objects to send or fetch, and where |
| `GET /<id>.git/info/lfs/objects/<oid>` | download one object; `Range` works, so `git-lfs` can resume |
| `PUT /<id>.git/info/lfs/objects/<oid>` | upload one object |

- **Only the `basic` transfer adapter, only `sha256`.** A batch that asks for another adapter gets 422, and one that asks for another hash algorithm gets 409, as the spec says.
- **No `verify` action.** git-svc checks every upload itself (below), so a separate verify call adds nothing.
- **Actions point back through the gateway.** The `href` of each action is the repository's URL as the client used it, plus `/info/lfs/objects/<oid>`. Objects then stream through the gateway like Git traffic, with the same sign-in.
  - git-svc sees only `/<id>.git`. The gateway knows the client's URL, so it sends it in **`X-Git2-Repo-Url`** (for example `https://git2.example/alice/assets.git`).
  - Without the header, as in development, git-svc builds the URL from the request: `http://<host>/<id>.git`.
  - git-svc uses the header only if it is an http(s) URL with a host, a path ending in `.git`, and no user, query or fragment.
- **Credentials.** Actions carry no `header` and no `authenticated` flag. `git-lfs` then asks its credential helper for the action's URL, which is the URL of the Git remote, and the gateway's 401 challenge works as for Git.
- **No locking API** (FR-37). `/info/lfs/locks*` answers 404. `git-lfs` prints a hint once and carries on.

**Storage.** An object is kept where `git-lfs` keeps it in a bare repository:

```
<root>/repositories/<shard>/<id>.git/lfs/objects/<oid[0:2]>/<oid[2:4]>/<oid>
```

- **Inside the repository's directory**, not in `<root>/lfs/<id>/` as #45 first proposed. Trash, purge and restore move a repository's directory with one rename (ADR 0005), so its objects go with it. A separate tree would need a second rename that a crash could split from the first.
- Git ignores the `lfs` directory: bundles, archives, `fsck` and `gc` do not read it.
- Paths come from validated OIDs only: 64 lowercase hex characters.

**Uploads are checked, then renamed into place.** An upload is written to `<root>/tmp/<id>.lfs-<random>` and moved into place only when:
- its SHA-256 is the OID;
- its size equals `Content-Length` when the client sent one (for `PutLFSObject`, `size_bytes`);
- it is not larger than `GIT2_GITSVC_MAX_LFS_OBJECT_SIZE`.

Otherwise the file is removed, and the client gets 422 (content does not match) or 413 (too large). So an object path holds a complete, verified object or nothing. git-svc removes leftover upload files at startup, before it serves, as it does for restores.

- The upload creates the `lfs` directories one level at a time, never the repository's own directory. If a delete moves the repository to the trash during an upload, the upload fails instead of creating an empty directory at the old path.
- An object that is already there is not replaced. A batch upload asks only for missing objects, and a `PUT` of an object that exists answers 200 without reading the body.

**Size limit.** `GIT2_GITSVC_MAX_LFS_OBJECT_SIZE`, in bytes, **5 GiB** by default, bounds one object.
- The same limit bounds an upload over HTTP and a `PutLFSObject` on the backup port, so anything a push accepted can be restored.
- The batch API answers an upload over the limit with a per-object error 422 naming the limit, before the client sends anything. A `PUT` with a larger `Content-Length` gets 413 at once, and one without `Content-Length` is cut at one byte over the limit.
- 5 GiB, above the 2 GiB push limit (ADR 0012): LFS exists for files larger than Git handles well. It is a proposal in #46 and can change in review; Deploy can lower it where the volume is small.

**Permissions.** git-svc does not authorize (ADR 0008). As for Git:
- A download needs nothing from git-svc. The gateway lets only users with Read through.
- An upload, and a batch request with `"operation": "upload"`, needs `X-Git2-User-Id`, like a push; without it the answer is 403. The gateway sets the header only for users with Write, so a read-only user cannot upload (FR-37).

**Load.** At most 64 downloads and uploads run at once (`MaxLFSTransfers`); more get 503 with `Retry-After`, as Git operations do. Uploads and downloads use the stall timeout of Git requests: a client may be slow, not silent. A batch request is at most 1 MiB and 1000 objects; `git-lfs` sends 100.

**No events.** An upload does not change refs, so it writes no `RepositoryPushed`. The push that adds the pointers does, as before.

## Consequences

- **Gateway (Ceyda):**
  - Route `/<owner>/<repo>.git/info/lfs/objects/batch` (POST) and `/<owner>/<repo>.git/info/lfs/objects/<oid>` (GET, PUT) to git-svc's HTTP port, like the Git paths.
  - Downloads need Read; uploads, and batch requests whose JSON body has `"operation": "upload"`, need Write. Set `X-Git2-User-Id` only when the user may write.
  - Set `X-Git2-Repo-Url` to the repository's URL as the client used it.
  - Stream bodies both ways, with no body limit below git-svc's.
- **Deploy (Ceyda):** the repository volume now holds LFS objects as well. Size it for them, and for one object of up to the limit per upload that runs at once in `tmp/`.
- **Backups (ADR 0015):** bundles hold no LFS objects. BundleService gained `ListLFSObjects`, `GetLFSObject` and `PutLFSObject` (#46).
- **Dash (Bilge), FR-30:** `GetBlob` and `GetRawBlob` still return an LFS file's pointer (`lfs = true`). The real content needs a `CommitService` stream that resolves the pointer, or a `GetRawBlob` option for it. **Open:** to decide with Bilge.
- **Not done:** locking; the `ssh` transfer (no SSH in v0); purging objects no pointer names any more; quotas per repository.
