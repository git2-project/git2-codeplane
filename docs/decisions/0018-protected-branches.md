# 0018. Protected branches

- Status: Proposed. Approved by Bilge (Dash) on 2026-12-11 in #33; needs Ceyda (Deploy), as a contract change (NFR-28).
- Date: 2026-12-04, updated 2026-12-08 and 2026-12-11 after review, and with the implementation
- Issue: #25 (WBS-7.1)

## Context

WBS-7.1 is on the critical path with zero float (W6–W7, 30 Nov – 13 Dec), and the E2E suite (WBS-17.2) tests merge rules against it.

| Requirement | What it asks |
|---|---|
| FR-34, UC-14 | A Maintain user saves the push, merge and approval rules of a protected branch |
| FR-35 | Disallowed pushes, every force-push and every deletion of a protected branch are rejected; the refs stay unchanged and `git` shows the reason |
| FR-36 | A merge into a protected branch needs an allowed user and enough approvals |

dash-api's `Branch` schema already has `protected: false`.

WBS-7.1 also covers LFS (FR-37). This ADR does not: LFS gets its own decision, and #25 stays open until both are done.

Three lanes meet here:
- git-svc sees every push before its refs change.
- dash-api owns merge requests and approvals, and calls `MergeBranches`.
- The gateway signs users in and checks Read and Write on Git routes (FR-28).

A user's level on a repository (`read`, `write` or `maintain`) comes from dash-api's `Access` (repo-access v0, git2 `docs/design/repo-access-v0.md`, git2#76). The level is already capped by the scope of the user's token (repo-access decision 3). The gateway computes it in-process on its own database pool (git2#71), so no service is called to learn it.

## Decision

### Who does what

| Part | Owner | Why |
|---|---|---|
| Store the rules; `ListBranches` fills `protected` | git-svc | The push check runs inside git-svc and must not call another service on every push |
| Refuse pushes, force-pushes and deletions (FR-35) | git-svc, in a `pre-receive` hook | It is the only place that sees every ref update before it happens |
| Refuse `DeleteBranch` of a protected branch | git-svc | It moves the branch itself; the hook does not run |
| Settings page and REST endpoints for the rules (FR-34) | dash-api and Dash | They call git-svc's RPCs after checking the `maintain` level |
| Merge rules: who may merge, and the approvals (FR-36) | dash-api | It owns approvals. It reads the rules from git-svc before it calls `MergeBranches` |
| The pusher's level on the repository | gateway, with dash-api's `Access` | git-svc does not know users or levels (package rule in `repository.proto`) |

Merges still never run the push hook (ADR 0017). dash-api stays the only gate for merges.

### Rules in v0

- Exact branch names only, no wildcards. A rule may name a branch that does not exist yet, so `main` can be protected before the first push.
- Per branch, using the repository levels of repo-access v0 as minimum levels:
  - `push_access`: who may push directly: `nobody`, `maintain` or `write`.
  - `merge_access`: who may merge: `maintain` or `write`.
  - `required_approvals`: 0 to 10.
- Force-pushes and deletions of a protected branch are always refused. There is no setting for them, and no bypass, not even for admins. See [Recovery](#recovery) for what to do when history must be rewritten.
- Creating a protected branch by push counts as a direct push: `push_access` applies.
- At most 100 rules per repository. `SetBranchProtection` refuses a new rule beyond that with `FAILED_PRECONDITION`; replacing an existing rule is always allowed.
- A rule matches the full ref `refs/heads/<branch>`, byte for byte. `refs/tags/main` or `refs/heads/Main` is not caught by a rule for `main`.

`merge_access` and `required_approvals` are stored in git-svc, next to `push_access`, although only dash-api applies them. The rules of a branch then live in one row, are read in one call, and are deleted with the repository. A table in dash-api would make the settings page write to two services for no gain.

### Storage

A new table, `git_svc.protected_branches`:

| Column | Type | |
|---|---|---|
| `repository_id` | `uuid`, references `git_svc.repositories` | primary key with `branch` |
| `branch` | `text` | ADR 0009's rules, at most 255 bytes |
| `push_access` | `text`, `CHECK` in `nobody`, `maintain`, `write` | |
| `merge_access` | `text`, `CHECK` in `maintain`, `write` | |
| `required_approvals` | `smallint`, `CHECK` 0 to 10 | |
| `created_at`, `updated_at` | `timestamptz` | |

- The migration goes into git2 (ADR 0006), with a byte-identical copy in this repo. It takes the next free number when the git-svc PR opens; `helpers/ci/check-migrations.sh origin/dev/main` shows the gaps.
- Rules of a soft-deleted repository stay until the repository's row is removed, then go with it (`ON DELETE CASCADE`).
- `db.CheckSchema` adds the table to its required tables, so git-svc does not start before the migration is applied (deploy order: migration first).
- No event when rules change in v0. dash-api can log who changed them.

### Contract

- **A new `BranchProtectionService`** in `branch_protection.proto`: `SetBranchProtection` (create or replace), `GetBranchProtection` (`NOT_FOUND` when the branch has no rule), `ListBranchProtections` and `DeleteBranchProtection`. It is a service of its own because the rules are settings: they move no branch, so they do not belong in `OperationService`, and `RefService` stays read-only.
- **`Branch.protected`** (`ref.proto`): true when a rule names the branch.
- **`OperationService.DeleteBranch`** refuses a protected branch with `FAILED_PRECONDITION`, as it refuses the default branch. If it cannot read the rules, it refuses with `UNAVAILABLE` and deletes nothing.

### REST endpoints (dash-api)

| Route | Level | |
|---|---|---|
| `GET /repos/{owner}/{repo}/branch-protections` | `read` | `[{branch, push_access, merge_access, required_approvals}]`, ordered by branch name |
| `PUT /repos/{owner}/{repo}/branch-protections?branch=<name>` | `maintain` | body `{push_access, merge_access, required_approvals}`; 201 when added, 200 when changed |
| `DELETE /repos/{owner}/{repo}/branch-protections?branch=<name>` | `maintain` | 404 when there is no rule |

- The branch goes in the query, not the path, because branch names contain `/`. `ref` works the same way everywhere else in dash-api.
- Below `read` the answer is 404, below `maintain` it is 403, as for the access routes in git2#81.

### The merge check (dash-api)

- Before every `MergeBranches`, dash-api calls `GetBranchProtection` for the target branch. `NOT_FOUND` means unprotected. Any other error refuses the merge.
- The merge box uses the same answer to show "needs N approvals" and whether the user may merge.
- "Delete source branch" is hidden when the source branch is protected.

### The push check

1. Before it starts `receive-pack`, git-svc checks the pusher's level from the request (see [The pusher's level](#the-pushers-level)) and reads the repository's rules (one query). If the query fails, git-svc answers 503 and does not start `receive-pack`. It never treats the repository as unprotected because the rules could not be read.
2. It writes the rules for this push to a file, as it does for the `post-receive` lines (ADR 0012), and passes the file's path to the hook in `GIT2_BRANCH_RULES`. The variable is set on every push, also when the repository has no rules (then the file is empty). The file has one line per protected branch:

   ```
   deny refs/heads/main
   allow refs/heads/release
   ```

   `deny` marks a branch this pusher may not push to directly; `allow` one they may. Branch names cannot contain spaces or line breaks (ADR 0009). A file has no size limit, unlike one environment string (128 KiB on Linux).
3. The `pre-receive` hook refuses the whole push if `GIT2_BRANCH_RULES` is missing or its file cannot be read, so a hook started without git-svc's rules never accepts everything. Otherwise it reads the ref updates on stdin and refuses the whole push if any update:
   - deletes a protected branch (`new_sha` all zeros);
   - is not a fast-forward of a protected branch: `old_sha` is not all zeros and `git merge-base --is-ancestor old new` fails. Creating a protected branch (`old_sha` all zeros) is a direct push, checked by `push_access` only;
   - touches a `deny` branch.
4. The hook prints one line per refused ref, which `git` shows as `remote: ...`, for example `remote: git2: main is protected: force-pushes are not allowed`. git adds `! [remote rejected] main -> main (pre-receive hook declined)`.
5. A refused push moves no ref, so `post-receive` does not run and no `RepositoryPushed` is written.

The push uses the rules read at its start. A rule saved while a push is running applies from the next push.

**`pre-receive`, not `update`.** `update` runs once per ref and could refuse only the protected ref. But it starts one process per ref, so a push of 1,000 tags starts 1,000 processes. `pre-receive` runs once and refuses the whole push. A refused push changes nothing, which is easy to explain and to test.

**Not git's own settings.** `receive.denyNonFastForwards` and `receive.denyDeletes` apply to every ref of a repository, not to one branch.

**The hook is the git-svc binary.** git-svc writes a two-line `pre-receive` script into `<storage root>/hooks` at startup, next to `post-receive` (ADR 0012). The script runs `exec <path of git-svc> hook pre-receive`. Then:
- The checks are Go code, with table tests, instead of a shell script.
- The startup check that refuses a `noexec` storage root covers the new hook too.
- If the binary is missing when a push runs, `exec` fails, the script exits non-zero, and git refuses the push.
- The hook must run git with the environment that `receive-pack` gives it, not with `gitcmd`'s rebuilt one. During `pre-receive`, the pushed objects are still in quarantine (`GIT_QUARANTINE_PATH`, `GIT_OBJECT_DIRECTORY`, `GIT_ALTERNATE_OBJECT_DIRECTORIES`), and without those variables `merge-base` cannot see the new commits.
- Tests run the test binary itself as the hook, so they need no separate build.

The alternative is a `sh` script like `post-receive`. It needs no binary path, but its checks could be tested only through real pushes.

### The pusher's level

On Git routes, the gateway sets `X-Git2-Repo-Role` (`read`, `write` or `maintain`) next to `X-Git2-User-Id`.
- The value is the effective level from dash-api's `Access`, after the token-scope cap. A maintainer pushing with a write token therefore pushes as `write`, and a `maintain` rule refuses the push. That is intended.
- The gateway already deletes every `X-Git2-*` header that a client sends (FR-99), on every route, so a client cannot set the level.
- If the gateway cannot compute the level, it answers 503 and does not forward the push.
- While the Git route is owner-only (git2-deploy #13, until git2#71 lands), the gateway sends the owner's level capped by the token's scope, not a flat `maintain`.

In git-svc:
- `push_access = maintain` lets only `maintain` push; `write` lets `write` and `maintain` push; `nobody` lets no one push.
- Without the header, git-svc assumes `write`. The gateway lets only writers push (FR-28), so `write` is the lowest level a pusher can have, and a `maintain` rule still refuses the push.
- An unknown value, or `read` on a push, gets 403 before `receive-pack` starts.

### Recovery

There is no bypass, so rewriting a protected branch takes three steps by a `maintain` user. For example, after a secret was pushed to `main`:
1. Delete the rule for `main` on the settings page.
2. Force-push the cleaned history.
3. Save the rule again.

Between steps 1 and 3 the branch is unprotected. dash-api's log shows who removed and restored the rule. The secret must be revoked anyway: anyone who fetched before step 2 still has it.

## Consequences

- **Dash (Bilge).** dash-api: the REST endpoints above on `BranchProtectionService`, the `maintain` check, the merge check of FR-36 with `GetBranchProtection`, and `Branch.protected` from `ListBranches`.
- **Deploy (Ceyda).**
  - The gateway sets `X-Git2-Repo-Role` from `dashapi.Access.Level`, answers 503 when it cannot, and the header goes into the table in git2-deploy `docs/api/gateway.md` with a version note.
  - The migration is applied before the new git-svc starts.
  - Backups: the rules are in `git_svc`, so `pg_dump` covers them. `RestoreBundle` runs no hooks, so restoring a repository is not affected.
- **Console, auth-svc (Beste).** Nothing: repository levels come from dash-api's `Access`, not from auth-svc.
- **CI (Osman).** Nothing: a refused push writes no event.
- **git-svc.** The migration and its copy, `BranchProtectionService`, `Branch.protected`, the hook, and `DeleteBranch`'s new refusal. Tests with the real `git` CLI, also with the devcontainer's git 2.39:
  - a direct push by a user who may not push, a force-push and a deletion of a protected branch are each refused, with a message;
  - the refusal paths: the rules cannot be read, the hook runs without `GIT2_BRANCH_RULES`, the role header has an unknown value or is `read`, and the hook binary is missing;
  - creating a protected branch by push is allowed or refused by `push_access` alone;
  - after each refusal the refs are unchanged and no event is written;
  - a tag named like a protected branch (`refs/tags/main`) is not affected;
  - an allowed push still works, and unprotected branches are not affected.

## Implementation notes

Choices made while building it, inside the decision above:

- **Contract details.** `push_access` and `merge_access` are enums (`PUSH_ACCESS_NOBODY`, `PUSH_ACCESS_MAINTAIN`, `PUSH_ACCESS_WRITE`; `MERGE_ACCESS_MAINTAIN`, `MERGE_ACCESS_WRITE`), and the unset value is `INVALID_ARGUMENT`. dash-api maps them to its REST strings. `SetBranchProtectionResponse.created` tells dash-api whether to answer `201` or `200`.
- **One page.** `ListBranchProtections` returns every rule at once, without page tokens, unlike other list RPCs (ADR 0008): the 100-rule limit bounds the answer.
- **Two kinds of `NOT_FOUND`.** `GetBranchProtection` and `DeleteBranchProtection` answer `NOT_FOUND` both for a missing repository and for a branch without a rule. The messages tell them apart ("repository not found", "branch protection not found"). dash-api's merge check runs on a repository it has just read, so for it `NOT_FOUND` means unprotected.
- **The 100-rule limit** is checked in a transaction that locks the repository's row (`FOR NO KEY UPDATE`), so two calls cannot both add the 100th rule.
- **Package `hook`** holds the hook: the rules file format and the check, with the git call injected for table tests. `main` runs it for `git-svc hook pre-receive` before it reads any configuration. The rules file is `<storage root>/tmp/push-*.rules`, removed after the push.
- **Fail closed, everywhere.** The hook refuses the whole push if the variable is missing, the file cannot be read, a line of the file or of git's input is malformed, or `merge-base` fails for a reason other than "not an ancestor" (for example a branch moved to a non-commit object).
- **The level header is read for the push's ref advertisement too** (`info/refs?service=git-receive-pack`), so `read` gets `403` before git starts.
- **Startup check.** git-svc runs both hooks once at startup: `pre-receive` with an empty rules file and no updates, so a missing or moved binary fails the start, not every push. The check allows 30 seconds per hook; with `-race`, a loaded machine took more than 10.
- **Tests run the test binary as the hook:** packages `smarthttp` and `main` have a `TestMain` that hands `hook ...` arguments to the hook. Without it, the startup check in any test would start the whole test suite again.
- **`DeleteBranch` order:** the default branch is refused first, then the rule is read (`UNAVAILABLE` when it cannot be), then git deletes.

## Not in v0

- Wildcard rules such as `release/*`.
- Required status checks (a green pipeline before a merge) and code owners.
- Protected tags.
- Bypass lists of users or teams.
- LFS (FR-37), which has its own decision under #25.
