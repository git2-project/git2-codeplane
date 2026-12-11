# 0015. Backups: repositories as Git bundles (BundleService)

- Status: Accepted; Ceyda (Deploy) approved the contract on 2026-11-17, with the two open items at the end. The LFS RPCs (#46) follow her review of 2026-12-11 and wait for her approval
- Date: 2026-11-09

## Context

backup-svc (WBS-12.1, Ceyda, W4–W5) writes one encrypted snapshot of the whole instance, and `git2ctl restore` (WBS-12.3, W7–W8) puts it back on a new server. The snapshot format in git2-deploy (`docs/api/snapshot-format.md`) keeps one `repositories/<repo-id>.bundle` per repository, next to a `pg_dump` of the database. Its assumption B-01 asks git-svc for the bundles, because only git-svc touches repository files.

Fixed limits:
- backup-svc reads only its own schema, so it cannot list `git_svc.repositories` itself.
- The snapshot runs `pg_dump` first and bundles the repositories after it.
- The devcontainer and the git-svc image run git 2.39.

## Decision

**A separate service.** `BundleService` in `git.v1` (`bundle.proto`), with three RPCs. It is not part of `RepositoryService`:
- It reads repositories whatever their owner, and `RestoreBundle` writes a repository from the caller's data.
- Only backup-svc and `git2ctl restore` may call it; dash-api and the gateway must not.
- git-svc authorizes nobody (ADR 0008), so the rule cannot be enforced in code. A service of its own makes a wrong caller easy to see in review, and it can be blocked at the network later if that is ever needed.

It is named `BundleService`, not `BackupService`, because `backup.v1.BackupService` is backup-svc's own API.

**ListAllRepositories** lists the live repositories of every owner, sorted by ID.
- Paging is keyset-based on the primary key, so it stays correct while repositories are created and deleted.
- Pages are larger than ADR 0008's: 100 by default, at most 1000. A backup reads all of them, and the rows are small.
- A token carries a marker, so a `ListRepositories` token is refused here, and the other way round.
- Deleted repositories are not listed.

**CreateBundle** runs `git bundle create --quiet - --all` and streams the output in messages of up to 64 KiB, as `GetRawBlob` does.
- `--all` takes every ref under `refs/` (branches, tags, notes and any other) plus HEAD when HEAD points to a commit.
- Git reads the refs once, at the start, and packs what they reach. Pushes are not blocked:
  - A push stores its objects before it moves its refs (receive-pack's quarantine).
  - git-svc never runs gc (ADR 0012).
  - So a bundle never misses an object: it is the repository as it was when the bundle started.
- The size is not known before the stream ends. git-svc does not write a temporary file to find it out.
- **A repository deleted during the call** answers `NOT_FOUND`, as one deleted before it does. A delete commits, then moves the files to the trash, so git can find the directory gone just after git-svc saw the row live. git-svc then looks in the trash: files found there mean a delete; files missing from both places are a fault (`INTERNAL`).

**Empty repositories.** Git refuses to bundle a repository without refs ("Refusing to create empty bundle"), and still writes 17 bytes of header.
- git-svc checks for refs first. An empty repository answers with one message, `empty = true`, and no data.
- backup-svc stores that as an empty file.
- `RestoreBundle` with no data creates an empty repository.

One rule covers both directions: zero bytes means an empty repository.

**RestoreBundle** is a client stream. The first message names the repository, and the data follows in order.
- **The row must exist and be live**, because the database is restored first; otherwise `NOT_FOUND`. HEAD comes from the row's `default_branch`, not from the bundle: a bundle has no HEAD when the default branch was never pushed.
- **The files must be absent**, otherwise `ALREADY_EXISTS`. This is checked before any data is read, and again before the rename. Directories appear only through an atomic rename (ADR 0005), so existing files are a complete repository, and a retry can count `ALREADY_EXISTS` as done.
- **Steps:**
  1. Save the stream to `tmp/<id>.restore-*/repository.bundle`. `git fetch` reads a bundle only from a file.
  2. Next to it, `git init --bare --initial-branch=<default_branch>`.
  3. `git fetch --no-write-fetch-head --no-auto-maintenance --recurse-submodules=no <file> '+refs/*:refs/*'`.
  4. Check that at least one ref arrived.
  5. Rename the repository into `repositories/`.

  The staging directory is removed in every case. The new repository has no remote and no `FETCH_HEAD`.
- **The fetch is the check.** `git bundle verify` reads only the header and passes a bundle that was cut short. The fetch does more:
  - git checks every object and the pack's checksum while it unpacks it;
  - the connectivity check makes sure every ref's objects arrived;
  - a missing prerequisite commit fails it.

  A bundle cut before its first ref, or one with only HEAD, fetches nothing without an error; the ref check catches it.
- **A failed fetch is `INVALID_ARGUMENT`**, and git's message goes to the log. Known limit: a server fault during the fetch, such as a full disk, is reported the same way; the log tells them apart.
- **No event and no hooks.** A restore is not a push: a `RepositoryPushed` would start CI for every restored repository. The new repository has only git's sample hooks, and git-svc's push hook is set only for receive-pack (ADR 0012).
- Two restores of the same ID use separate staging directories; the second one fails at the rename with `ALREADY_EXISTS`.

**Time and load.** There is no fixed timeout: the caller's deadline bounds each call, and git is stopped when the call ends. There is no limit on parallel calls; backup-svc bundles one repository at a time.

**Logging.** Streaming RPCs now get the same one-line log as unary ones, so every backup and restore shows in git-svc's log. This also covers `GetRawBlob`.

## Consequences

- **Deploy (Ceyda):**
  - backup-svc calls `ListAllRepositories`, then `CreateBundle` for each repository, after `pg_dump`.
  - A tar entry needs its size first, so backup-svc writes each bundle to a temporary file, as it must for the `pg_dump` output anyway.
  - `git2ctl restore` loads the database, then calls `RestoreBundle` for each bundle.
  - backup-svc and the restore need to reach git-svc's backup port (`GIT2_GITSVC_BACKUP_ADDR`, usually `:9091`) on the instance network. Nothing else may reach it.
  - In Kubernetes, a NetworkPolicy on that port keeps everyone else away. Compose cannot do this: containers on one network reach every port of each other, whatever `expose` says. There `GIT2_GITSVC_BACKUP_ADDR` must name git-svc's address on a network that only git-svc, backup-svc and the restore share. The port alone separates nothing.
- **The pg_dump window.** The rows come from the moment of `pg_dump`, and the bundles from a little later.
  - A repository **created** in between is bundled but has no row. `RestoreBundle` answers `NOT_FOUND`, and the restore skips it. No orphan directory is created, so the sweeper the snapshot format mentions is not needed for this case.
  - A repository **deleted** in between has a live row but no bundle. After the bundles, `git2ctl restore` can call `ListAllRepositories` and send `RestoreBundle` with no data for each repository: those already restored answer `ALREADY_EXISTS`, and the missing ones come back empty. Deploy decides whether to do this.
- **Disk.** A restore needs free space under the storage root for the bundle and the repository at the same time, about twice the repository's size. Since #20, `GIT2_GITSVC_MAX_RESTORE_SIZE` bounds the bundle of one restore, so Deploy sizes the volume against twice that limit per restore that runs at once. git-svc does not limit how many restores run together, and each stages in a directory of its own; `git2ctl restore` sends one repository at a time.
- **`tmp/`** now also holds restores in progress (`tmp/<id>.restore-*`), next to creates (ADR 0005). A crash can leave one behind, with a whole bundle in it. git-svc removes them at startup, before it serves: one git-svc serves a storage root (ADR 0005), so no restore can be running then.
- **Not done:**
  - bundles of deleted repositories in `trash/`;
  - incremental bundles;
  - a checksum in the stream, since the snapshot's manifest keeps a sha256 per file.

## Git LFS objects (#46, 2026-12-11)

A bundle holds Git objects only: an LFS file is a pointer there, and its content lives in the repository's LFS store (ADR 0019). FR-70 wants LFS in snapshots, and NFR-23 wants a restore to reproduce the snapshot, so BundleService gained three RPCs. The contract follows Deploy's review in #46.

- **`ListLFSObjects(repository_id)`** pages through a repository's objects, sorted by OID, with `ListAllRepositories`' rules (100 by default, at most 1000, negative refused). Each item has `oid` and `size_bytes`. Only complete objects are listed, never uploads in progress. A repository without objects gives an empty page. A token carries the repository's ID and is refused for another repository.
- **`GetLFSObject(repository_id, oid)`** streams one object in pieces of up to 64 KiB.
  - `NOT_FOUND`: the repository is gone. backup-svc leaves its objects out, as for its bundle.
  - **`DATA_LOSS`**: the repository is live but lacks the object. The store lost something it listed, so the backup fails instead of skipping it. It is the first `DATA_LOSS` git-svc answers.
- **`PutLFSObject`** is a client stream: `repository_id`, `oid` and `size_bytes` in the first message, data in order.
  - git-svc refuses a size over `GIT2_GITSVC_MAX_LFS_OBJECT_SIZE` before it reads data (`RESOURCE_EXHAUSTED`, naming the variable). It checks SHA-256 and size at the end, as for uploads over HTTP (ADR 0019), and keeps nothing on any error.
  - The repository must be live and have its files (`FAILED_PRECONDITION` otherwise). It is not "a repository that RestoreBundle restored": git-svc cannot tell afterwards who made the files, and the port is backup-only anyway.
  - `ALREADY_EXISTS` when the object is there, nothing changed. A retried restore can send everything again, also after `RestoreBundle` answered `ALREADY_EXISTS`.
  - No event and no hooks, as for `RestoreBundle`.
- **Order.** A backup reads a repository's objects after its bundle. `git-lfs` uploads objects in its pre-push hook, before the push that adds their pointers, so every pointer in the bundle has its object by then. Objects uploaded in between are extra and harmless. In the archive, each repository's bundle comes first, then its objects sorted by OID (`repositories/<id>/lfs/<oid>`), so a restore can stream it: `RestoreBundle`, then `PutLFSObject` for each object (git2-deploy #40).
- **Disk.** backup-svc spools one entry at a time, so it needs room for `max(GIT2_GITSVC_MAX_RESTORE_SIZE, GIT2_GITSVC_MAX_LFS_OBJECT_SIZE)`. A `PutLFSObject` writes the object once in `tmp/` and renames it, so it needs the object's size free, not twice.

## Open

Both were raised in Deploy's review of git2-codeplane #17, and each has a follow-up issue.

- **A size limit for restores.** `RestoreBundle` copies the whole stream into `tmp/` with no byte limit and no deadline of its own. A caller that never stops could fill the storage root, which also holds the live repositories. The plan is a variable such as `GIT2_GITSVC_MAX_RESTORE_SIZE`, answered with `RESOURCE_EXHAUSTED`. It also gives Deploy a number to size the volume against: a restore needs about twice the largest repository free.
  - **Done on 2026-12-04 (#20).** `GIT2_GITSVC_MAX_RESTORE_SIZE`, in bytes, 10 GiB by default. git-svc reads at most one byte over the limit while it copies the stream, then removes the staging directory and answers `RESOURCE_EXHAUSTED`, naming the limit and the variable. A bundle of exactly the limit is restored. The limit counts the bundle only; the repository git builds from it is about as large again, hence twice the limit free. The limit is per stream: restores that run at once each need that much (Deploy's review of #40).
  - 10 GiB because a refused restore in a disaster is worse than a large one: an operator who hits it raises the variable and sends the bundle again. Deploy can lower it where the volume is small.
  - No deadline of its own: the caller's deadline still bounds the call.
  - **A repository can outgrow the limit.** Only a single push is bounded (2 GiB, ADR 0012), not a repository's total size, and `CreateBundle` has no limit. So a repository can grow past the limit and still be backed up, and its restore would then be refused. `git2ctl restore` compares each bundle's size in the snapshot manifest with the limit and stops before it sends, so the operator raises the variable first (Deploy's review of #40).
- **A port of its own.** BundleService shares `:9090` with RepositoryService, which the gateway and dash-api call, so the network cannot keep them away from it.
  - The risk today is small. `RestoreBundle` writes only a live repository that has no files, and never replaces files. `CreateBundle` reads nothing that `CommitService` does not. The real risk is a full disk, the item above.
  - The plan is a variable such as `GIT2_GITSVC_BACKUP_ADDR`: a listener for BundleService alone, which Deploy opens only to backup-svc and `git2ctl restore`. With it set, `:9090` no longer serves BundleService.
  - **Done on 2026-12-04 (#21).** A second gRPC server serves BundleService and health on `GIT2_GITSVC_BACKUP_ADDR`, with the same interceptors, reflection only with `GIT2_GITSVC_DEV`, and the same graceful shutdown. `:9090` no longer serves BundleService, whatever the variable says, so a caller that reaches only `:9090` cannot back up or restore. Whether a caller reaches only `:9090` is up to the network: a NetworkPolicy in Kubernetes, the listen address on a backup network in Compose (see Consequences). Nobody called BundleService over the network yet (git2-deploy's snapshot writer has a `BundleSource` interface but no gRPC client), so moving it broke nothing.
  - **Off unless set** (Deploy's review of #39). `GIT2_GITSVC_BACKUP_ADDR` has no default: unset or empty, git-svc opens no backup port and nothing serves BundleService. A default of `:9091` would listen on every interface, which in Compose opens BundleService to every container on the network. No deployment would use it as it is either: Compose needs git-svc's address on the backup network, and Helm sets the value itself. So a forgotten variable leaves the port closed, not open. For development, `env.example` sets `:9091`.
  - **The network is the only protection, for now** (Deploy's review of #39). The backup port has no mTLS and no token.
    - git-svc's other gRPC services trust the network too: their callers, such as dash-api, check permissions before they call.
    - Once the network is separated, only backup-svc and the restore reach the port, and both are meant to read every repository.
    - `RestoreBundle` writes only a live repository that has no files, and never replaces files.
    - If the platform moves its internal traffic to mTLS, the backup port moves with it. A token for this port alone is not planned.
