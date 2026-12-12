# Version notes overview

One line per codeplane change that touches another lane, **newest first**.
Open the linked note for the details, and use this page to check what your
lane has and hasn't done yet.

| Tag | Meaning |
|---|---|
| 🔴 Breaking | Something your lane already built stops working until you change it. |
| 🟠 Action | Nothing breaks, but your lane must build or change something. |
| 🟢 New | New RPC, field, event or option. Use it when you're ready. |
| ⚪ FYI | Inside codeplane only. Nothing to do. |

**Affects** names the lanes with something to read or do: CI (Osman),
Dash (Bilge), Console (Beste), Deploy (Ceyda).

Notes live in `<year>/<month>/<day>_<month>.md`. When you add one, put it in
the right month folder and add a line at the top of that month's table below.

---

## 2026 · December

| Date | What changed | Affects | Tag |
|---|---|---|---|
| [11 Dec](2026/12/11_12.md) | Git LFS works over HTTP: git-svc serves the LFS batch API, downloads and uploads under `/<id>.git/info/lfs/`, for an unmodified `git-lfs` (FR-37). `BundleService` gains `ListLFSObjects`, `GetLFSObject` and `PutLFSObject`, since bundles hold no LFS content (FR-70). New `GIT2_GITSVC_MAX_LFS_OBJECT_SIZE` (5 GiB). Gateway: route the LFS paths, Write for uploads, set `X-Git2-Repo-Url`. Backup and restore: copy the objects. Dash: pick the LFS download RPC. | Deploy, Dash | 🟠 Action |
| [11 Dec](2026/12/11_12.md) | `RepositoryService.UpdateRepository` changes the default branch (and `HEAD` with it) and the description; unset fields stay as they are. In a repository with branches the new default branch must exist (`FAILED_PRECONDITION`). No event. Dash: `PATCH /api/repos/{owner}/{repo}`. | Dash | 🟢 New |
| [4 Dec](2026/12/04_12.md) | `GetTree` and the file lists of `GetCommit` and `CompareRefs` read git's output as it comes and keep only what the answer needs: a directory or commit with 200,000 entries costs a few MiB, not hundreds. Same answers. Commit messages are still unbounded. | Dash | ⚪ FYI |
| [4 Dec](2026/12/04_12.md) | git-svc deletes delivered events from `git_svc.outbox` after `GIT2_GITSVC_OUTBOX_RETENTION` (7 days by default); pending events are never deleted. No migration. | Deploy, CI | 🟢 New |
| [4 Dec](2026/12/04_12.md) | git-svc repacks its repositories in the background: every hour, `git gc --auto` in each one, one at a time, stopped on shutdown. A repack runs on one thread with a capped delta window, and briefly needs about the repository's pack size again in free space. Nothing to configure. | Deploy | ⚪ FYI |
| [4 Dec](2026/12/04_12.md) | `RestoreBundle` refuses a bundle over `GIT2_GITSVC_MAX_RESTORE_SIZE` (10 GiB by default) with `RESOURCE_EXHAUSTED` and keeps nothing. A restore needs about twice the limit free, per restore running at once. Deploy: make `git2ctl restore` check bundle sizes first and stop with a clear message. | Deploy | 🟠 Action |
| [4 Dec](2026/12/04_12.md) | `GetArchive` writes at most 8 archives at once; a call over the limit is refused at once with `UNAVAILABLE`, before any message. ci-svc passes it on and the runner retries it, so jobs of a large burst only start a little later. | CI | ⚪ FYI |
| [4 Dec](2026/12/04_12.md) | git-svc checks the objects of every push and refuses a push with a malformed object, such as a tree entry named `..` or `.git` or a commit without an email; zero-padded modes are still accepted. The user sees git's reason. Archives stay untrusted: older pushes were not checked. | All | ⚪ FYI |
| [4 Dec](2026/12/04_12.md) | `BundleService` moved to a port of its own, `GIT2_GITSVC_BACKUP_ADDR` (for example `:9091`), and is off unless that variable is set; `:9090` answers `UNIMPLEMENTED` for it. Nobody called it over the network yet. Deploy: dial `git-svc:9091` for backups and restores. Compose does not filter by port, so bind it to git-svc's address on a backup network of its own. | Deploy | 🟠 Action |
| [4 Dec](2026/12/04_12.md) | `ListBranches` and `ListTags` read only the commits and tag messages of the requested page: 200 branches on a commit with a 1 MiB message no longer cost 713 MiB per call. A commit with an `encoding` header now shows the same title and names as in `ListCommits` and `GetCommit`. | Dash | ⚪ FYI |
| [4 Dec](2026/12/04_12.md) | `GetCommit` and `CompareRefs` keep patches up to 256 KiB per file and 2 MiB per commit (were 64 KiB and 1 MiB); very long paths leave less room for patches, so the answer stays under gRPC's 4 MiB. Dash: check the diff view with larger patches. | Dash | 🟠 Action |
| [4 Dec](2026/12/04_12.md) | A `ref` of 40 hex characters also finds a branch or tag of that name when no commit has that SHA; a full SHA that names a commit still means the commit. Dash: decide whether the branch picker sends `refs/heads/<name>`. | Dash | 🟠 Action |
| [4 Dec](2026/12/04_12.md) | `OperationService.DeleteBranch` deletes a branch only if it still points to `expected_sha`, refuses the default branch, and writes `RepositoryPushed` with a zero `new_sha`. No RPC creates a branch or touches tags (#26). Dash: review the contract, then call it for "Delete source branch" and the branches page. | Dash, CI | 🟠 Action |

## 2026 · November

| Date | What changed | Affects | Tag |
|---|---|---|---|
| [29 Nov](2026/11/29_11.md) | The contract now says that page tokens are encoded, not encrypted, and name the last item of their page (for example a repository's name). Pass a token only to someone who may see the whole page; a caller that filters a page must not forward it. Comments only. | Dash | ⚪ FYI |
| [24 Nov](2026/11/24_11.md) | `DiffService.CompareRefs` gives what a merge request would bring (commits and changes from the merge base), and `OperationService.CheckMerge` and `MergeBranches` check and do merges (merge commit, squash, fast-forward; conflicts in a `MergeError` detail). A merge writes `RepositoryPushed` like a push. Dash: review the contract (ADR 0017), then build dash-api's compare, diff, mergeable and merge on it. | Dash | 🟠 Action |
| [15 Nov](2026/11/15_11.md) | `CommitService.GetArchive` streams a commit's files as a tar archive, exactly as committed (`.gitattributes` not applied), so CI jobs can start with the pushed commit (A-04). CI: fetch it for runner #19, use it only when the stream ends with `OK`, and extract it with Docker's API. | CI | 🟠 Action |
| [9 Nov](2026/11/09_11.md) | New `BundleService` for backups, to be called only by backup-svc and `git2ctl restore`. `ListAllRepositories` lists every live repository. `CreateBundle` streams one repository as a Git bundle; an empty repository is a single `empty: true` message. `RestoreBundle` puts the bundle back under the same ID after the database is restored. Deploy: build the backup and restore steps on it (B-01). | Deploy | 🟠 Action |
| [8 Nov](2026/11/08_11.md) | git-svc delivers its events: a relay pushes each outbox event to the subscribers of its type through the new `events.v1.EventSink.Deliver`, configured with `GIT2_GITSVC_EVENT_SINKS`. `UNIMPLEMENTED` is retried, not permanent. CI: approve the contract, serve `EventSink`. Deploy: set the variable once ci-svc runs. | CI, Deploy | 🟠 Action |
| [6 Nov](2026/11/06_11.md) | Port 9080 drops a client that sends or reads nothing for 5 minutes, runs at most 32 Git operations at once (then `503`) and limits the ref updates of a push to 64 MiB (then `413`). `RefUpdate.forced` can now be unknown (no key in the JSON), and events have no guaranteed order. Deploy: add the limits to the gateway contract. CI: treat a missing `forced` as unknown. | Deploy, CI | 🟠 Action |
| [3 Nov](2026/11/03_11.md) | `RefService` and `CommitService` read branches, tags, directories, files and commits with their diffs, behind dash-api's code-browsing endpoints. ci-svc can read `.git2-ci.yml` with `GetBlob`. Dash: review the six assumptions in ADR 0013. | Dash, CI | 🟠 Action |

## 2026 · October

| Date | What changed | Affects | Tag |
|---|---|---|---|
| [31 Oct](2026/10/31_10.md) | `git clone`, `git fetch` and `git push` work over HTTP on git-svc's new port 9080, with `/healthz` and `/readyz` on the same port. Pushes need `X-Git2-User-Id` from the gateway. Every push that changes refs writes `git.v1.RepositoryPushed`. Deploy: expose 9080 and route the gateway's Git paths to it. | Deploy, CI | 🟠 Action |
| [26 Oct](2026/10/26_10.md) | git-svc's first gRPC contract, `git.v1`, is ready for review. `RepositoryService` creates, gets, finds, lists and deletes repositories, and every create and delete writes an event to `git_svc.outbox`. The `git_svc` schema comes as a migration PR on git2. Deploy: a gateway slug lookup and a volume for repositories. CI: answers to A-02–A-04 and A-12–A-14. | All | 🟠 Action |
