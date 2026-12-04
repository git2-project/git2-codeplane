# 0018. Protected branches

- Status: Proposed. Needs Bilge (Dash), Ceyda (Deploy) and Beste (Console, auth-svc), as a contract change (NFR-28).
- Date: 2026-12-04
- Issue: #25 (WBS-7.1)

## Context

WBS-7.1 is on the critical path with zero float (W6–W7, 30 Nov – 13 Dec), and the E2E suite (WBS-17.2) tests merge rules against it.

| Requirement | What it asks |
|---|---|
| FR-34, UC-14 | A Maintain user saves the push, merge and approval rules of a protected branch |
| FR-35 | Disallowed pushes, every force-push and every deletion of a protected branch are rejected; the refs stay unchanged and `git` shows the reason |
| FR-36 | A merge into a protected branch needs an allowed user and enough approvals |

dash-api's `Branch` schema already has `protected: false`.

Four lanes meet here:
- git-svc sees every push before its refs change.
- dash-api owns merge requests and approvals, and calls `MergeBranches`.
- The gateway signs users in and checks Read and Write on Git routes (FR-28).
- auth-svc owns roles.

## Decision

### Who does what

| Part | Owner | Why |
|---|---|---|
| Store the rules; `ListBranches` fills `protected` | git-svc | The push check runs inside git-svc and must not call another service on every push |
| Refuse pushes, force-pushes and deletions (FR-35) | git-svc, in a `pre-receive` hook | It is the only place that sees every ref update before it happens |
| Refuse `DeleteBranch` of a protected branch | git-svc | It moves the branch itself; the hook does not run |
| Settings page and REST endpoints for the rules (FR-34) | dash-api and Dash | They call git-svc's RPCs after checking the Maintain role |
| Merge rules: who may merge, and the approvals (FR-36) | dash-api | It owns approvals. It reads the rules from git-svc before it calls `MergeBranches` |
| The pusher's role on the repository | gateway, with roles from auth-svc and dash-api | git-svc does not know roles (package rule in `repository.proto`) |

Merges still never run the push hook (ADR 0017). dash-api stays the only gate for merges.

### Rules in v0

- Exact branch names only, no wildcards. A rule may name a branch that does not exist yet, so `main` can be protected before the first push.
- Per branch:
  - `push_access`: who may push directly: `nobody`, `maintainers` or `writers`.
  - `merge_access`: who may merge: `maintainers` or `writers`.
  - `required_approvals`: 0 to 10.
- Force-pushes and deletions of a protected branch are always refused. There is no setting for them, and no bypass, not even for admins.
- Creating a protected branch by push counts as a direct push: `push_access` applies.

`merge_access` and `required_approvals` are stored in git-svc, next to `push_access`, although only dash-api applies them. The rules of a branch then live in one row, are read in one call, and are deleted with the repository. The alternative is a table in dash-api, with the settings page writing to two services.

### Storage

A new table, `git_svc.protected_branches`:

| Column | Type | |
|---|---|---|
| `repository_id` | `uuid`, references `git_svc.repositories` | primary key with `branch` |
| `branch` | `text` | ADR 0009's rules, at most 255 bytes |
| `push_access` | `text`, `CHECK` in `nobody`, `maintainers`, `writers` | |
| `merge_access` | `text`, `CHECK` in `maintainers`, `writers` | |
| `required_approvals` | `smallint`, `CHECK` 0 to 10 | |
| `created_at`, `updated_at` | `timestamptz` | |

- The migration goes into git2 (ADR 0006), with a byte-identical copy in this repo. Open git2 PRs already claim 007 to 011, so the number is chosen when its PR opens.
- Rules of a soft-deleted repository stay until the repository's row is removed, then go with it (`ON DELETE CASCADE`).
- `db.CheckSchema` adds the table to its required tables, so git-svc does not start before the migration is applied (deploy order: migration first).
- No event when rules change in v0. dash-api can log who changed them.

### Contract

- **A new `BranchProtectionService`** in `branch_protection.proto`: `SetBranchProtection` (create or replace), `GetBranchProtection`, `ListBranchProtections` and `DeleteBranchProtection`. It is a service of its own because the rules are settings: they move no branch, so they do not belong in `OperationService`, and `RefService` stays read-only.
- **`Branch.protected`** (`ref.proto`): true when a rule names the branch.
- **`OperationService.DeleteBranch`** refuses a protected branch with `FAILED_PRECONDITION`, as it refuses the default branch.

### The push check

1. Before it starts `receive-pack`, git-svc reads the repository's rules (one query) and the pusher's role from the request.
2. It passes the hook two lists through the environment of that one `receive-pack` process:
   - `GIT2_PROTECTED_BRANCHES`: every protected branch;
   - `GIT2_PUSH_DENIED_BRANCHES`: the protected branches this pusher may not push to directly.

   Branch names cannot contain spaces or line breaks (ADR 0009), so the lists are newline-separated.
3. The `pre-receive` hook reads the ref updates on stdin and refuses the whole push if any update:
   - deletes a protected branch (`new_sha` all zeros);
   - is not a fast-forward of a protected branch (`git merge-base --is-ancestor old new` fails);
   - touches a branch in `GIT2_PUSH_DENIED_BRANCHES`.
4. The hook prints one line per refused ref, which `git` shows as `remote: ...`, for example `remote: git2: main is protected: force-pushes are not allowed`. git adds `! [remote rejected] main -> main (pre-receive hook declined)`.
5. A refused push moves no ref, so `post-receive` does not run and no `RepositoryPushed` is written.

The push uses the rules read at its start. A rule saved while a push is running applies from the next push.

**`pre-receive`, not `update`.** `update` runs once per ref and could refuse only the protected ref. But it starts one process per ref, so a push of 1,000 tags starts 1,000 processes. `pre-receive` runs once and refuses the whole push. A refused push changes nothing, which is easy to explain and to test.

**Not git's own settings.** `receive.denyNonFastForwards` and `receive.denyDeletes` apply to every ref of a repository, not to one branch.

**The hook is the git-svc binary.** git-svc writes a two-line `pre-receive` script into `<storage root>/hooks` at startup, next to `post-receive` (ADR 0012). The script runs `exec <path of git-svc> hook pre-receive`. Then:
- The checks are Go code, with table tests, instead of a shell script.
- The startup check that refuses a `noexec` storage root covers the new hook too.
- The hook must run git with the environment that `receive-pack` gives it, not with `gitcmd`'s rebuilt one. During `pre-receive`, the pushed objects are still in quarantine (`GIT_QUARANTINE_PATH`, `GIT_OBJECT_DIRECTORY`, `GIT_ALTERNATE_OBJECT_DIRECTORIES`), and without those variables `merge-base` cannot see the new commits.
- Tests run the test binary itself as the hook, so they need no separate build.

The alternative is a `sh` script like `post-receive`. It needs no binary path, but its checks could be tested only through real pushes.

### The pusher's role

Proposed: on Git routes, the gateway sets `X-Git2-Repo-Role` (`read`, `write` or `maintain`) next to `X-Git2-User-Id`, and strips it from client requests like every `X-Git2-*` header (FR-99).
- `push_access = maintainers` lets only `maintain` push; `writers` lets `write` and `maintain` push.
- Without the header, git-svc assumes `write`. The gateway lets only writers push (FR-28), so `write` is the lowest role a pusher can have, and a `maintainers` rule still refuses the push.
- While the Git route is owner-only (git2-deploy #13), the gateway sends `maintain` for the owner.

## To agree

- **Ceyda and Beste:** the header's name and values, and where the gateway gets the role. Repository access is proposed to live in dash-api, so the gateway would ask dash-api, or auth-svc on its behalf. Another way for git-svc to learn the role also works, as long as git-svc calls no other service during a push.
- **Bilge:** that `merge_access` and `required_approvals` live in git-svc; the REST shape of the settings page; and that dash-api reads the rules before every `MergeBranches` into a protected branch.

## Consequences

- **Dash (Bilge).** dash-api: the settings endpoints on `BranchProtectionService`, the Maintain check, the merge check of FR-36 with `GetBranchProtection`, and `Branch.protected` from `ListBranches`.
- **Deploy (Ceyda).** The gateway sets and strips `X-Git2-Repo-Role`. The migration is applied before the new git-svc starts.
- **Console, auth-svc (Beste).** Where the repository role comes from, as above.
- **CI (Osman).** Nothing: a refused push writes no event.
- **git-svc.** The migration and its copy, `BranchProtectionService`, `Branch.protected`, the hook, and `DeleteBranch`'s new refusal. Tests with the real `git` CLI, also with the devcontainer's git 2.39:
  - a direct push by a user who may not push, a force-push and a deletion of a protected branch are each refused, with a message;
  - after each refusal the refs are unchanged and no event is written;
  - an allowed push still works, and unprotected branches are not affected.

## Not in v0

- Wildcard rules such as `release/*`.
- Required status checks (a green pipeline before a merge) and code owners.
- Protected tags.
- Bypass lists of users or teams.
