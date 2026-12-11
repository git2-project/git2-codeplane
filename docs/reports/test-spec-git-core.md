# Software Test Report: Git core lane

The Git core lane's section of the Software Test Report (WBS-18.7, due 21 Dec 2026, git2#87).

- **Author:** Abdullah Akcan, the Git core owner.
- **Editor:** Ceyda Akın.
- **What it covers:** the tests of git-svc on git2-codeplane `main` (`3dc0697`, release `v0.5.0` plus the 4 Dec changes), and the CLI's local Git module in review in git2 #77.
- **Draft for the TA meeting on 12 Dec.** Sections 4 and 5 will be updated by Fri 18 Dec.

Headings are numbered from 1 here; the editor renumbers them into the report.

## 1. Scope

**Under test:**
- **git-svc:** repository storage, Smart HTTP (clone, fetch, push), push events and their relay, reads for Dash, compare and merge, commit archives for CI, and bundles for backups.
- The **`git.v1`** gRPC contract and **`events.v1.EventSink`** as git-svc calls it.
- **Migration 002** (`git_svc` schema), as git-svc uses it.
- The CLI's **`gitops`** module (git2 #77).

**Requirements covered:** FR-04, FR-07 (git-svc's part), FR-25 to FR-28, FR-30 to FR-32, FR-39, FR-42, FR-43, FR-51 and FR-55 (git-svc's part), FR-70, FR-71, FR-84; NFR-12, NFR-19, NFR-20, NFR-22, NFR-27, NFR-29, NFR-31.

**Not in this section:**
- Access checks on Git routes (FR-28's read and write rules) and the gateway: Platform section. git-svc's part, refusing a push without a user, is here.
- Dash's pages over these RPCs (FR-30 to FR-43 in the browser): Dash section.
- Protected branches (FR-34 to FR-36) and Git LFS (FR-37): not merged yet (section 5).
- Git over SSH (FR-29): optional, not built.

## 2. Approach

### 2.1 Test levels

| Level | What it checks | Size (11 Dec, `main`) | Where it runs |
|---|---|---|---|
| Unit | Pure logic: name and branch rules, page tokens, diff splitting, error mapping, config parsing, relay backoff | part of the 228 test functions | every PR |
| Integration, real git | git-svc against the real `git` program: repositories in temporary directories, a real `git` client over HTTP for clone, fetch and push | most of the 228; every test that touches a repository uses real git, never a mock | every PR |
| Integration, PostgreSQL | gRPC end to end on an in-memory listener, with a real PostgreSQL 17 and our migration. Each test runs twice, in pgx's direct mode and in the pooler (exec) mode | 23 test functions | every PR |
| Race | every package with Go's race detector | the whole suite | every PR |
| Static | golangci-lint; `buf lint` and `buf format` on the contracts; generated code up to date | the whole repo | every PR |
| System (E2E) | the CI lane's script on git2-deploy's Compose stack drives real pushes through the gateway, git-svc and ci-svc | the checks that cross git-svc (4.3) | before milestones |
| Acceptance | the milestone demos (M1 to M4) at the Friday integration check | per milestone | Fridays |

**Mutation checks.** When a PR adds a test, the author breaks the code it guards on purpose and checks that the test fails. Several PRs list the mutations their tests caught.

### 2.2 Environments and tools

- **Tools:** `go test`; the repo's `testdb` helper, which applies `migrations/` to a throwaway database; git 2.38 or newer (the minimum for `merge-tree --write-tree`); `bufconn` for gRPC without sockets.
- **CI:** GitHub Actions on every PR and on `main`. Two jobs: "lint and proto", and "tests (race, Postgres)" with a PostgreSQL 17 service container.
- **Machines:** the devcontainer (Go 1.26, git 2.39, PostgreSQL), and Windows hosts with Git for Windows (git 2.42).

**Test data and isolation:**
- Every PostgreSQL test makes random owner IDs and deletes its own rows.
- Every repository lives in a temporary directory.
- No test truncates a table or uses the shared development database.

### 2.3 Entry and exit criteria

- **Entry:** a PR is open; the code builds and passes lint.
- **Exit for a PR:** both CI jobs are green, and one human review approved it. A change visible to another lane also needs that lane's approval.
- **Exit for this report:**
  - every Must requirement in section 1 has at least one passing test;
  - coverage is at least 60% (NFR-29);
  - no defect found by these tests is open.

## 3. Test cases and traceability

Each row is one test case. The tests are Go test functions in `git-svc/`, or E2E checks of the 6 Dec run (4.3). "Pass" means it passed on 11 Dec, in CI and in the local run of 4.1.

| ID | Req. | What is checked → expected result | Level | Tests | Status |
|---|---|---|---|---|---|
| TC-GC-01 | FR-25 | Create with the name rules; names clash ignoring case, also under concurrent creates; an invalid request changes nothing | Unit, Integration | `TestValidateName`, `TestCreateRepository`, `TestDuplicateNameIsCaseInsensitive`, `TestConcurrentCreatesWithSameName`, `TestInvalidRequestsChangeNothing` | Pass |
| TC-GC-02 | FR-25 | Branch names get the same verdict as `git check-ref-format --branch`, case by case | Unit | `TestValidateBranch`, `TestValidateBranchMatchesGit` | Pass |
| TC-GC-03 | FR-26 | Delete: the row is soft-deleted, the files go to the trash, the name is free again, the repository is no longer served | Integration | `TestDeleteRepository`, `TestTrash`, `TestDeletedRepositoryIsNotServed` | Pass |
| TC-GC-04 | FR-27, NFR-27 | An unmodified `git` clones, fetches (also gzip) and pushes over HTTP | Integration | `TestCloneAndPush`, `TestCloneAndPushOverFile`, `TestGzipFetchRequest`, `TestAdvertisementHeaders` | Pass |
| TC-GC-05 | FR-28 | A push without `X-Git2-User-Id` gets `403`; an unknown or malformed ID gets `404` | Unit | `TestPushNeedsUser`, `TestUnknownRepository`, `TestHTTPErrors` | Pass |
| TC-GC-06 | FR-04 | A push writes one `RepositoryPushed` with exactly the refs that changed; rejected refs are left out; concurrent pushes are recorded separately; `forced` is true, false or unknown, never guessed | Integration | `TestPushWritesRepositoryPushed`, `TestPushRefUpdates`, `TestRejectedRefsAreNotRecorded`, `TestConcurrentPushesAreRecordedSeparately`, `TestRecordPushForcedStates`, `TestForcedCheckOutOfTime`, `TestForcedIsUnknownForObjectsThatAreNotCommits` | Pass |
| TC-GC-07 | FR-04 | A failure to record does not fail the push; a hook inside a repository never runs | Unit | `TestPushSucceedsWhenRecordingFails`, `TestRepositoryHooksDoNotRun`, `TestInstallHooks` | Pass |
| TC-GC-08 | FR-04, NFR-20 | The relay delivers each event to its subscribers at least once. A lost mark redelivers; a retryable answer (also `UNIMPLEMENTED`) backs off and keeps the event; a refusal is logged and not resent; stopping still marks what was delivered | Unit, Integration, E2E | `TestDeliversSubscribedEventsAndMarksTheRest`, `TestEventIsDeliveredAgainWhenMarkingWasLost`, `TestRetryableAnswerKeepsTheEventsAndBacksOff`, `TestServerWithoutEventSinkIsRetried`, `TestRefusedEventIsMarkedAndLogged`, `TestStoppingStillMarksWhatWasDelivered`, `TestPGStorePendingAndMarkPublished`, E2E S1, S5 | Pass |
| TC-GC-09 | NFR-20 | Delivered events are deleted after the retention; pending ones never are | Unit, Integration | `TestPrune`, `TestPGStoreDeletePublished` | Pass |
| TC-GC-10 | NFR-19 | Limits: an oversized pack (git's own size message), too many push commands and an oversized fetch body are refused; a stalled client is cut, while a slow but moving one and a long clone are not (5 minutes in production, shorter in the tests) | Unit, Integration | `TestPushTooLarge`, `TestPushCommandsTooLarge`, `TestPushCommandsLimitWithRealGit`, `TestFetchRequestTooLarge`, `TestStalledRequestBody`, `TestClientThatStopsReading`, `TestSlowRequestBodyIsNotStalled`, `TestCloneOutlivesTheStallTimeout` | Pass |
| TC-GC-11 | NFR-27 | A push with a malformed object (a tree entry `..`) is refused whole with git's reason; zero-padded modes are still accepted | Integration | `TestPushRefusesMalformedObjects`, `TestPushAcceptsZeroPaddedModes` | Pass |
| TC-GC-12 | FR-30, FR-32 | Branches, tags, trees and files read back as git shows them; an empty repository and large or LFS files are handled | Integration | `TestListBranches`, `TestListTags`, `TestGetTreeRoot`, `TestGetTreeSubdirectory`, `TestGetBlob`, `TestGetBlobLargeAndLFS`, `TestEmptyRepository`, `TestBrowseOverGRPC` | Pass |
| TC-GC-13 | FR-31 | History and commit diffs match git; at most 300 files; patches cut at 256 KiB and 2 MiB; the answer fits one 4 MiB message | Unit, Integration | `TestListCommits`, `TestGetCommit`, `TestGetCommitLimits`, `TestGetCommitFitsInOneMessage`, `TestPatchSplitter` | Pass |
| TC-GC-14 | NFR-19 | Huge directories and commits (200,000 entries) and slow listings stay bounded in memory and time | Integration | `TestGetTreeOverTheLimitKeepsTheFirstEntries`, `TestGetCommitOverTheLimitCountsEveryFile`, `TestListingsRunOutOfTime` | Pass |
| TC-GC-15 | FR-39 | Compare: commits and three-dot diff, ahead and behind counts; nothing to merge is an answer; unrelated histories are `FAILED_PRECONDITION` | Integration | `TestCompareRefs`, `TestCompareRefsNothingToMerge`, `TestCompareRefsUnrelated`, `TestCompareRefsRPC`, `TestNoMergeBaseIsFailedPrecondition` | Pass |
| TC-GC-16 | FR-42, FR-51 | Merge commit, squash and fast-forward give the expected history; each writes one `RepositoryPushed` for the target | Integration | `TestMergeCommit`, `TestMergeCommitEvenWhenFastForwardIsPossible`, `TestSquash`, `TestFastForward`, `TestMergeBranchesRPC` | Pass |
| TC-GC-17 | FR-43 | Conflicts and impossible fast-forwards are reported with their files; the target ref does not change | Integration | `TestCheckMerge`, `TestCheckMergeManyConflicts`, `TestRefusals`, `TestCheckMergeRPC` | Pass |
| TC-GC-18 | FR-42 | Concurrent merges and pushes never overwrite each other; a moved target is merged again; a retry ends as `ALREADY_MERGED` | Integration | `TestConcurrentMerges`, `TestUpdateRefOnlyFromOld`, `TestTargetMovedSinceCheck`, `TestRetryAfterSuccess`, `TestTargetBusyIsAborted` | Pass |
| TC-GC-19 | FR-38 (Dash's "Delete source branch") | A branch is deleted only from the commit the user saw; the default branch is refused | Integration | `TestDeleteBranch`, `TestDeleteBranchRefusals`, `TestDeleteBranchRetry`, `TestDeleteBranchRPCErrors` | Pass |
| TC-GC-20 | FR-51, FR-55 | ci-svc reads `.git2-ci.yml` and gets the commit's exact files; at most 8 archives at once, the rest `UNAVAILABLE` without blocking Git; a cancelled stream is not an error | Integration, E2E | `TestArchive`, `TestOpenArchiveErrors`, `TestGetArchiveLimit`, `TestFullArchivePoolDoesNotBlockGit`, `TestStreamCanceledByClient`, E2E S1, S4 | Pass |
| TC-GC-21 | FR-70, FR-71 | A bundle round trip gives the same refs and objects, also for an empty repository and while pushes run; bad, oversized or duplicate restores keep nothing; restore leftovers are removed; BundleService answers only on its own port | Integration | `TestBundleRoundTrip`, `TestBundleOfEmptyRepository`, `TestBundleWhilePushing`, `TestRestoreRejectsBadBundles`, `TestRestoreOverExistingRepository`, `TestRestoreSizeLimit`, `TestRemoveRestoreLeftovers`, `TestBundleRoundTripOverGRPC`, `TestBundleServiceOnlyOnBackupPort` | Pass |
| TC-GC-22 | FR-75, NFR-23 | Restore on a new server: every repository is back with its refs, and pushes work | System | with the Platform lane's restore test (M4) | **Planned (18 Dec)** |
| TC-GC-23 | FR-07 | gRPC health turns `SERVING` after startup; `/healthz` and `/readyz` answer; `/readyz` answers `503` when its database check fails | Unit | `TestHealthLifecycle`, `TestHealthEndpoints` | Pass |
| TC-GC-24 | NFR-22 | Errors map to safe gRPC codes; a database fault is never `UNAUTHENTICATED`; no DSN or path reaches a client or a log | Unit | `TestToStatus`, `TestStreamError`, `TestLookupFailureIsInternal`, `TestOpenBadDSNDoesNotLeakPassword`, `TestRecoverUnary` | Pass |
| TC-GC-25 | NFR-31 | git-svc refuses to start without its tables and has no migrate command | Integration, Unit | `TestCheckSchema`, `TestRunHasNoMigrateCommand` | Pass |
| TC-GC-26 | NFR-12 | A 100 MB clone takes under 2× plain `git http-backend` | System (timed) | to add: git2-codeplane #50 | **Planned** |
| TC-GC-27 | NFR-29 | Coverage at least 60%, reported in CI | CI | measured by hand (4.1); the CI report is git2-codeplane #49 | **Partly**: 86.4%, not yet in CI |
| TC-GC-28 | FR-84 | The CLI's `gitops`: status, stage, commit, branches, push, pull and clone against a real Git server with HTTP Basic auth; credentials in no file or command line; a refused push shows git's text | Integration | `tests/gitops/` in git2 #77 | **In review** |

## 4. Results (as of 11 Dec)

### 4.1 Automated suite

- **CI:** `main` is green at `3dc0697` (8 Dec), with both jobs, including `-race` with PostgreSQL.
- **Local run on 11 Dec** (Windows 11, git 2.42, PostgreSQL 17 in a container):
  - 228 test functions, 543 cases with subtests and both pgx modes, in 78 s;
  - **225 passed, 3 skipped, 0 failed**. The 3 skips are Windows-only cases (hook permissions, a rename race, a file name that is not UTF-8); they run in CI on Linux.
- **Coverage** (NFR-29): **86.4%** of git-svc's statements, generated code excluded (`go test -coverpkg=./git-svc/...`). Without cross-package counting, the packages range from 80% to 99%, except `cmd/git-svc` (26%), the wiring of `main`.
- **CLI (git2 #77), as reported on the PR:** 123 passed and 6 skipped on Windows; 129 passed on Linux.

### 4.2 Defects found by testing and fixed

| Found by | Defect | Fixed in |
|---|---|---|
| Testing `GetArchive` with real git (#18) | A pushed tree entry named `..` was stored, and `git archive` wrote it as `sub/..` | #34: `receive.fsckObjects` on every push |
| Memory measurement in the review of #8 | `ListBranches` read every branch's commit: 200 branches on a commit with a 1 MiB message took 712 MiB per page | #43: only the requested page is read |
| Review of #17 | `CreateBundle` racing with a delete answered `INTERNAL` instead of `NOT_FOUND` | #17 |
| Review of #17 | A crash during a restore left `tmp/<id>.restore-*` behind | #17: removed at startup |
| Review of #18 | A client that cancelled a stream was logged as an ERROR and mapped to `INTERNAL` | #18: `TestStreamCanceledByClient` |
| Review of git2-runner #49, checked with real git | An annotated tag's pipeline recorded the tag object, not the commit | git2-runner #49 |

Open defects from these tests: none.

### 4.3 System test on the Compose stack (6 Dec)

The CI lane's E2E run (git2-runner #72, `docs/reports/test-evidence/`) used git-svc `v0.4.0` behind the gateway. Its checks that cross git-svc all passed:
- **S1:** a real `git push` through the gateway reached ci-svc through the relay; the job got the commit's files (`GetArchive`).
- **S4:** ci-svc read an invalid `.git2-ci.yml` (`GetBlob`) and showed its errors.
- **S5:** one push of two branches gave two pipelines, one per `RefUpdate`.

## 5. Still to test, by Fri 18 Dec

1. **TC-GC-22:** the M4 restore on a new server, with the Platform lane.
2. **TC-GC-26**, NFR-12: the 100 MB clone benchmark (#50).
3. **TC-GC-27:** the coverage report in CI (#49).
4. **TC-GC-28:** merge git2 #77, then the CLI commands' tests (FR-84, FR-85).
5. **Protected branches** (FR-34 to FR-36) and **Git LFS** (FR-37, FR-70) once ADR 0018 and #61 are merged: refused pushes and force-pushes, and an LFS push, clone and backup.
6. Rerun the E2E script on the release used for the demo, and update 4.3.

## 6. How to rerun

```sh
make tests                                  # every test; Postgres ones skip without TEST_POSTGRES_DSN
TEST_POSTGRES_DSN=postgres://… make tests   # plus PostgreSQL, a throwaway database
go test -count=1 -race ./...
go test -count=1 -coverpkg=./git-svc/... -coverprofile=cover.out ./... && go tool cover -func=cover.out
make lint
```

In the devcontainer `TEST_POSTGRES_DSN` is already set. Tests need `git` 2.38 or newer on `PATH`.
