# 0012. Git over HTTPS (smart HTTP) in git-svc

- Status: Accepted
- Date: 2026-10-31

## Context

WBS-5.2 asks that a standard `git` client clones and pushes over HTTPS, with integration tests that use real git (M1 demo, 13 Nov). It is on the critical path, and risk R-13 says the Git protocol may be harder than estimated; its mitigation is to use git's own plumbing instead of writing the protocol ourselves.

The gateway contract v0 (git2-deploy, `docs/api/gateway.md`) fixes the outside:
- `https://<instance>/<owner>/<repo>.git/*` is signed in with HTTP Basic;
- the gateway resolves the names to the repository ID and forwards to git-svc as `/<repo-id>.git/*`;
- it sets `X-Git2-User-Id` to the signed-in user and removes that header if a client sent it;
- it does not cap the body size, so push limits are git-svc's.

A push must also produce `git.v1.RepositoryPushed`, which ci-svc turns into pipelines.

## Decision

**The protocol is git's.** git-svc has its own HTTP handler. For every request it runs `git upload-pack` (clone, fetch) or `git receive-pack` (push) with `--stateless-rpc`, as git's own `http-backend` does, and streams the request body into git and git's output to the client. We did not choose:
- `git http-backend` behind Go's CGI handler, because git-svc needs to look repositories up by ID and to control limits, timeouts, logs and how a push ends;
- a Go implementation of the protocol (go-git), because of R-13.

**A port of its own.** The HTTP server listens on `GIT2_GITSVC_HTTP_ADDR` (default `:9080`), next to gRPC on `:9090`. It serves:

| Route | Purpose |
|---|---|
| `GET /<id>.git/info/refs?service=git-upload-pack` | refs, for clone and fetch |
| `POST /<id>.git/git-upload-pack` | clone and fetch |
| `GET /<id>.git/info/refs?service=git-receive-pack` | refs, for push |
| `POST /<id>.git/git-receive-pack` | push |
| `GET /healthz` | the process is up (Deploy's assumption B-04) |
| `GET /readyz` | the database answers a ping |

- Only the smart protocol is served. A request for the old "dumb" protocol (no `?service=`) gets `403`.
- A path names the repository only by ID. A malformed, unknown or deleted ID gets `404`, so a deleted repository is not served even if moving its directory to the trash failed.
- Errors are plain text: git prints them to the user as `remote: …`.

**Trust.** git-svc does not authenticate, as on its gRPC port. Only the gateway can reach the port.
- **Push** needs `X-Git2-User-Id` with a UUID; without it the answer is `403`.
- **Fetch** works without the header, and the header is logged when present.
- **Permissions** (may this user read or push here?) are checked before git-svc is called (assumption A-10).

**Protocol details.**
- The `Git-Protocol` header becomes git's `GIT_PROTOCOL`, so clients use protocol v2 for fetches.
- Request bodies may be gzip-compressed.
- Responses carry the same no-cache headers as `http-backend`.

**Push events through a hook.** git-svc runs `receive-pack` with `core.hooksPath` set to `<storage root>/hooks`. At startup it writes a `post-receive` hook there. After a push, git runs that hook with one line per updated ref, and the hook copies the lines to a file that git-svc created for that push. When `receive-pack` exits, git-svc:
1. reads the file;
2. checks each update of an existing ref with `git merge-base --is-ancestor` to set `forced`;
3. writes `RepositoryPushed` in a transaction that locks the repository row (`FOR SHARE`). A delete running at the same time waits, so its `RepositoryDeleted` comes after the push event. If the repository is already deleted, no event is written.

Steps 2 and 3 have a time budget each (30 s), so a slow check cannot cost the event. A push with `--mirror` can update thousands of refs, and git has no single command that answers "was this a fast-forward?" for many old/new pairs, so each takes a git call. `forced` therefore has three states:
- `true`: not a fast-forward;
- `false`: a fast-forward, or the ref was created or deleted;
- not set: git-svc could not tell, because the budget ran out or the objects are not commits (a tag moved from one tree to another).

A wrong answer would be worse than none: a consumer may act on a forced push, so git-svc never guesses.

This gives three properties:
- Refs that the server rejected are never in the event, because git passes only the updated ones to the hook.
- A hook inside a repository directory never runs, because `core.hooksPath` replaces the repository's hooks.
- The hook is a two-line `sh` script, so pushes need a storage root on which files can be executed (not mounted `noexec`). Git skips a hook it cannot execute and still accepts the push, so on such a root every event would be lost without a trace. git-svc therefore runs the hook once at startup and refuses to start if it cannot (except on Windows, which has no `noexec`).

**The event is written after the push.** Git updates the refs on disk, then git-svc writes the event. The two cannot share a transaction.
- If git-svc stops, or its database fails, in between, the push has happened without an event. git-svc logs this at ERROR level (`RepositoryPushed is lost`).
- The opposite never happens: there is no event without a push.
- We considered writing the event from a `pre-receive` hook, before the refs change. Then a push that fails later would still have an event, and ci-svc would build a commit that no branch points to. A lost event is the smaller problem; a reconciler can find it later.

**Events have no guaranteed order.** The events of two pushes to one repository can be written in either order, and consumers must not rely on it. A stronger lock (`FOR UPDATE`) or a sequence per repository would not change this: they order the transactions, and the check for `forced` runs before the transaction, so a push can reach it after a later push. [ADR 0007](0007-outbox-format.md) also says that `id` order is not commit order, and delivery retries reorder events as well. `old_sha` and `new_sha` show how the updates of a ref follow each other, for a consumer that needs the sequence. The relay design proposed to ci-svc (git2-runner #33) starts a pipeline per ref update, which needs no order.

**A push finishes even if the client goes away.** Once git has the whole push, the push completes and is recorded:
- the push runs on a context owned by the server, not by the request;
- output for a client that is gone is dropped instead of failing git.

A clone or fetch stops as soon as its client disconnects.

**A stalled client cannot hold a git process.** Every read of a request body and every write of a response has a deadline of 5 minutes, renewed each time. So a slow client is fine as long as data moves, and git can take as long as it needs between two reads.
- **A client that stops sending** gets `408`. A clone or fetch is stopped. A push is too: git sees its input end, finds the pack incomplete and changes no ref.
- **A client that stops reading** is dropped. A clone or fetch is stopped; a push that git already accepted still finishes and is recorded.
- **Why not simply a timeout on git's context.** It does not cover this: when a client stops reading, the write of git's output to the client blocks, and `os/exec` waits for that write even after git was stopped. Only a deadline on the write ends it. `http.Server.WriteTimeout` would bound the whole response however fast the client reads, so it would cut off a long clone.
- **The deadline must end with the body.** When a body has been read, `net/http` watches the connection in the background to notice a client that goes away. A deadline left behind looks like that, and would cancel a clone that is still running.

The 5 minutes match the gateway's idle timeout (git2-deploy, `docs/api/gateway.md`), so a stalled client costs the same on both.

**The number of Git operations is limited.** At most 32 clones, fetches, pushes and ref advertisements run at once; more get `503` with `Retry-After: 30`. They do not wait in a queue, which stalled clients could fill. The limit is for the whole service, so one user can still take all the slots, for 5 minutes per stalled request. A limit per user can follow when the gateway passes a user on every request.

**The commands of a push are limited.** `receive.maxInputSize` bounds the pack but not the commands before it (the pkt-lines up to the first flush-pkt), and git keeps those in memory. The body can be compressed, so a few megabytes could become gigabytes inside `receive-pack`. git-svc follows the pkt-lines itself and answers `413` past 64 MiB, about 500,000 refs. We did not cap the whole decompressed body instead: a cap above the pack limit would still allow 2 GiB of commands in memory.

**Limits and timeouts.**

| | Limit |
|---|---|
| Pack of one push | 2 GiB (`receive.maxInputSize`; git tells the client why the push failed) |
| Commands of one push, after decompression | 64 MiB, then `413` |
| Body of a fetch request, after decompression | 64 MiB, then `413`; it holds only the client's wants and haves, and `http-backend` allows 10 MB |
| One clone, fetch, push or ref advertisement | 2 hours |
| One read of a request body or write of a response | 5 minutes; a request body that stops arriving gets `408` |
| Git operations at once | 32, then `503` with `Retry-After: 30` |
| Checking `forced` for one push | 30 s, then the rest stay unset |
| Writing the event of one push | 30 s, then the event is lost and logged |
| Request headers | 10 s |
| Idle keep-alive connection | 2 minutes |
| Shutdown (SIGTERM) | in-flight requests get the shared 20 s; then git gets SIGTERM, which lets it remove a push's quarantined objects, and is killed 2 s later |

The limits are constants. They become configuration when someone needs to change them.

**Malformed objects are refused** (added on 2026-12-04, #19). `receive-pack` runs with `receive.fsckObjects=true`, so git checks every object a push sends. Before, a tree entry named `..` was stored and later came out of `git archive` as `sub/..` (ADR 0016).
- One bad object refuses the whole push, and no ref moves. The client sees git's reason, for example `remote: error: object <sha>: hasDotdot: contains '..'`.
- `receive.fsck.zeroPaddedFilemode=ignore`: old tools wrote modes such as `0100644`. They are harmless, and refusing them would block importing old projects. Every other check stays an error until a real push needs one relaxed.
- `receive.*`, not `transfer.*`: `transfer.fsckObjects` would also check the `git fetch` of a bundle restore (ADR 0015), and an old backup must still restore.
- Only the objects a push sends are checked. Objects stored before this change are not checked again, and a later push may reuse them, so archives stay untrusted (ADR 0016). `git fsck` finds them if we ever need to.
- Cost: a first push of 93,624 objects (a 99 MiB pack) took 3.9 s instead of 3.6 s (git 2.42, Windows host).

**No maintenance inside a push.** `receive.autogc` is off, so a push never starts `git gc`. Since 2026-12-04 (#29), a job outside requests does it instead (package `maintenance`):
- **What.** Every hour, starting one minute after git-svc starts, it walks `<root>/repositories/<shard>/<id>.git` and runs `git gc --auto` in each repository, one at a time, in a fixed order.
- **`--auto`.** git makes the same cheap check that `receive.autogc` would make after a push: gc does real work only past about 6,700 loose objects or 50 packs, so a quiet repository costs almost nothing.
- **A bounded repack** (Deploy's review of #41): `pack.threads=1` and `pack.windowMemory=256m`, passed with `-c` so they win over a repository's own config. By default git repacks on every CPU with no cap on its delta window's memory, and git-svc shares its host with PostgreSQL, with no CPU or memory limit in Compose. One thread makes a large repack slower, which a background job can afford.
- **A full repack needs room:** while it runs, it holds the old packs and the new one, so about the repository's pack size again in free space under the storage root.
- **Slow repositories are logged:** a gc that takes 5 seconds or more is logged at INFO with its repository and duration, as git-svc has no metrics yet.
- **In the foreground** (`gc.autoDetach=false`), under git-svc's control: 30 minutes per repository, and SIGTERM on shutdown, which waits for git to exit. A detached gc that hit a warning would leave a `gc.log`, which makes later `--auto` runs skip the repository for a day.
- **git's prune expiry is kept** (two weeks by default), never `--prune=now`. `MergeBranches` commits a tree that `merge-tree` stored moments before (ADR 0017), and a push's objects are unreferenced until its refs move.
- **The disk, not the database,** decides what is a repository. That needs no database and sees exactly what takes space. Repositories being created or restored are under `tmp/` until complete, so they are never visited. A repository deleted during its gc is logged at INFO and skipped; any other failure at ERROR, and the pass goes on.
- **`--git-dir` and git-svc's hooks directory** are passed explicitly, so git never searches parent directories for a repository and no hook inside a repository runs (`pre-auto-gc`).
- **No lock against backups.** `git bundle create` may read a pack that gc is replacing: an open pack stays readable after it is deleted on Linux, and git looks for packs again when an object is missing. Checked by hand in the devcontainer (git 2.39.5): `gc --auto` merged 41 packs (200 MB) into one while six `git bundle create --all` ran; all six bundles cloned and passed `fsck --strict`. Deploy repeated it on the image's git (Alpine 3.22, git 2.49.1, which writes cruft packs by default): `gc --auto` merged 40 packs into one next to six `git bundle create --all` and five pushes, and left alone the five packs that arrived during the repack. Every push succeeded, the repository passed `fsck --strict --no-dangling`, and all six bundles cloned and passed fsck.
- **Constants, not configuration,** and no off switch, as for the other limits here.
- **Not done here:** purging `trash/` and the orphan sweeper (ADR 0005).

## Consequences

- **Deploy** exposes port 9080 on the internal network and routes `/<owner>/<repo>.git/*` there. The gateway must:
  - stream bodies in both directions without buffering them;
  - forward `Content-Type`, `Content-Encoding` and `Git-Protocol`;
  - set `X-Git2-User-Id` and `X-Request-Id`;
  - pass `408`, `413` and `503` to the client with their plain-text bodies, which git shows to the user.

  Probes can use `/healthz` and `/readyz`.
- **ci-svc** receives `RepositoryPushed` as soon as the outbox relay (WBS-1.3) exists. It must treat a missing `forced` as unknown and must not rely on the order of events.
- **Without a gateway** (development and tests), a push must set the header itself:
  ```sh
  git -c http.extraHeader="X-Git2-User-Id: <user-uuid>" push
  ```
- **Repositories are repacked in the background.** One pack per push accumulates until the hourly job's `gc --auto` passes git's threshold; then the storage volume sees CPU and disk use for a while, one repository at a time.
- **Tests** run real git on both sides over HTTP: without a database through fakes, and with PostgreSQL in both pgx modes. On a Windows host the hook runs through Git for Windows' `sh`.
