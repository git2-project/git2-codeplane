# 0013. Reading repository content: RefService and CommitService

- Status: Accepted; Bilge (Dash) accepted the six assumptions on 2026-11-08. ADR 0016 adds `GetArchive` to CommitService
- Date: 2026-11-03

## Context

Dash's code browser (WBS-6.1, Bilge, W2–W3, zero float) shows branches, tags, directories, files and commits. The dash-api contract v0 (git2 PR #17, `contracts/dash-api/openapi.yaml`) defines its endpoints: `/branches`, `/tags`, `/tree`, `/blob`, `/raw`, `/commits` and `/commits/{sha}`. Only git-svc may touch repository files, so each endpoint needs a git-svc RPC behind it. ci-svc also needs to read one file (`.git2-ci.yml`) at a commit.

The dash-api contract left some details open. Dash had no code-browser PR open yet, so we assumed the answers below and ask Bilge to review them with this change.

## Decision

**Two services**, as announced in `repository.proto` since W1:
- `RefService` (`ref.proto`): `ListBranches`, `ListTags`.
- `CommitService` (`commit.proto`): `GetTree`, `GetBlob`, `GetRawBlob` (server streaming), `ListCommits`, `GetCommit`.

Each request names the repository by ID; dash-api resolves owner and name and checks access first, as for `RepositoryService`.

**Assumed with Dash (to review):**
1. **Order of work.** Branches and directories first, then files, then commits. All seven RPCs ship together in this change.
2. **Language detection** (`language` in the dash-api `Blob`) is dash-api's job: it is a UI concern, decided from the file name.
3. **Diff limits.** At most 300 files per commit, as in the dash-api contract. Patches are cut at **256 KiB per file and 2 MiB per commit** (64 KiB and 1 MiB until 2026-12-04; raised in #14 at Dash's request: a file with about 6,000 changed lines now shows, against about 1,500 before). A cut file has `truncated = true` and no patch, and once the commit's budget is used up, git is stopped and the remaining files are cut too.
   - **One message.** `GetCommit` is unary, and a gRPC client accepts at most 4 MiB per message unless it raises its limit; dash-api does not. Besides the patches, the answer carries the paths of up to 300 files, twice for a change, and git-svc does not limit paths. 300 files with 4,096-byte paths (Linux's `PATH_MAX`) take 2.4 MiB, which with 2 MiB of patches would pass 4 MiB. So the listed paths and the patches take at most 3 MiB together: when the paths are long, the patch budget shrinks by what they take over 1 MiB. Ordinary commits keep the full 2 MiB. `TestGetCommitFitsInOneMessage` builds that worst case.
   - The commit's own message has no limit (#10), so a commit with a message of several MiB can still pass 4 MiB.
   - Loading one large patch on demand (a `GetFileDiff` RPC, option 2 of #14) can follow if Dash wants "Load diff".
4. **No copy detection.** Renames are detected (git's default 50% similarity); copies are not, so `FILE_STATUS_COPIED` is reserved but never returned. Copy detection reads every unchanged file and is slow.
5. **No `--follow` in history.** `ListCommits` with a path does not follow renames: it does not work for directories and breaks paging.
6. **Tag order.** Newest first by the tag's date (annotated) or its commit's date (lightweight), then by name. Branches: the default branch first, then by name in byte order.

Commit IDs are 40-character SHA-1, as the dash-api contract assumes: git-svc creates every repository with SHA-1 and a push cannot change that.

**Refs.** `ref` is a branch, a tag, `refs/heads/…`, `refs/tags/…` or a full SHA; empty means the default branch. A branch wins over a tag with the same name (git itself prefers the tag; the code browser's branch picker should win). Revision syntax such as `main~1`, `main:path` or `@{…}` is rejected, which keeps every ref a plain name. Each answer returns the commit it read, so links stay stable when a branch moves.

**A ref that looks like a full SHA** (added on 2026-12-04, #11). A push can create a branch named with 40 hex characters, for example one preview branch per commit, and `ListBranches` lists it. Such a ref is tried as an object first, then as a branch, then as a tag. A full SHA that names a commit therefore always means that commit, even when a branch has the same name: Dash builds stable links from the SHAs in answers, and a branch must not be able to redirect them. Such a branch is still readable as `refs/heads/<name>`. Before, a full SHA was only ever tried as an object, so such a branch could not be read by its short name.

A short SHA works only in `GetCommit`, not as a `ref`: links are built from the full SHA that answers return, and a prefix would add its own rules (a branch named like one, a prefix that matches several objects). Accepting it later breaks nobody, so it can wait for a real need.

**Paths** are relative, without empty, `.` or `..` parts, at most 4096 bytes. They reach git only after `--` and with `--literal-pathspecs`, so `*` or `[1]` are file names, not patterns.

**Answers built for the UI:**
- `GetTree`: one directory, directories first, at most 10 000 entries (`truncated`), with the last commit that changed the directory. For a directory untouched for long, git walks most of the history to find that commit, so it gets 10 seconds; after that the answer has the listing without `last_commit`. A failure of git is still an error. A repository without commits answers `empty = true` instead of an error.
- `ListTags`: `message` leaves out the signature of a signed tag. It is `%(contents)` without its `%(contents:signature)` suffix, because `%(contents:subject)` would join the lines of a first paragraph.
- `GetBlob`: up to 1 MiB of content, `truncated` beyond. `binary` is git's own test (a NUL in the first 8000 bytes); binary files come without content. `lfs` marks a Git LFS pointer.
- `GetRawBlob` streams any file in messages of at most 64 KiB; the first message carries size and name.
- Contents and patches are `bytes`: files are not always UTF-8. Names and messages are strings; bytes that are not UTF-8 become U+FFFD.

**Paging.** `page_size` and tokens follow ADR 0008. Ref tokens hold the last ref's sort key, so pages stay correct when refs change. The key's name is stored as bytes: a ref name need not be UTF-8, and JSON would change a string that is not. Commit tokens hold the first page's commit and an offset into its history, which never changes, so later pages ignore new pushes.

**Git, not go-git.** Every read runs git plumbing through `gitcmd` (`for-each-ref`, `rev-parse`, `ls-tree`, `cat-file`, `log`, `diff-tree`), like the rest of git-svc. File contents and patches stream: `GetBlob` stops git after 1 MiB, and `GetCommit` stops git once its patches are full, so these stay bounded in memory whatever the file size. Ref listings read only their page, and directories and diffs stream, as the next two sections say.

**Ref listings read only their page** (changed on 2026-12-04, #9). `ListBranches` and `ListTags` used to read every ref with its commit's or tag's whole message, then sort and cut the page, so 200 branches on one commit with a 1 MiB message cost 713 MiB of allocations on every page. Now:
- `for-each-ref` lists only names, the objects they point to, and the dates that tags sort by. Filtering, sorting and page tokens are unchanged.
- The page's commits are read with `git log --no-walk=unsorted`, by SHA, like every other commit git-svc returns. git log re-encodes a commit with an `encoding` header to UTF-8, which `for-each-ref` did not, so such a commit now reads the same in `ListBranches`, `ListTags`, `ListCommits` and `GetCommit`.
- The messages of the page's annotated tags are read with `for-each-ref` on their exact names. A tag that disappears in between keeps no message; it does not fail the page. On Windows, git cannot be given a name that is not UTF-8 as an argument, so such a tag has no message there; git-svc runs on Linux.
- Measured through `browse.Service` in the devcontainer (git 2.39.5), before and after: 50,000 branches, `page_size=50`: 0.95 s and 104 MiB → 0.13 s and 85 MiB; 50,000 lightweight tags: 1.10 s and 80 MiB → 0.84 s and 28 MiB; 200 branches on a commit with a 1 MiB message, `page_size=1`: 1.15 s and 713 MiB → 0.00 s and 0.3 MiB.
- Every request still lists all ref names, so its cost still grows with the number of refs. Changing that needs a cache.

**Directories and diffs stream** (changed on 2026-12-04, #10). `GetTree` and the file list of `GetCommit` and `CompareRefs` used to hold git's whole output, then sort and cut it. They now read it record by record and keep only what the answer needs, while git runs to the end:
- `GetTree` keeps at most 10,000 directories and 10,000 other entries, then sorts and cuts as before. It cannot stop git at the limit: git prints a directory in its own order, and a directory it prints last can come first in the answer. Sizes come from one `git cat-file --batch-check` for the kept files only, instead of `ls-tree --long` for every entry.
- `GetCommit` keeps the first 300 files; for the others it only counts the file and adds its lines to the totals. It cannot stop git at file 301 either: `stats` are totals over every file, and git prints every `--raw` record before the first `--numstat` record.
- One record (a path) is kept up to 64 KiB; a longer one fails the call, instead of filling memory. The 30 s bound of these git calls stays.
- Measured through `browse.Service` in the devcontainer (git 2.39.5), before and after, peak heap above the start: a directory with 200,000 entries: 0.35 s and 57 MiB → 0.16 s and 10 MiB; a commit with 200,000 files: 0.9 s and 121–157 MiB → 0.6 s and 3 MiB.
- This bounds memory, not time: git still reads the whole directory or diff.

**What is not bounded.** A commit's message, author and committer have no size limit in git or in git-svc. `ListCommits`, `GetCommit`, `last_commit` in `GetTree` and `CompareRefs`' commits return them whole: a commit with an 8 MiB message allocated 40 MiB in `ListCommits` with `page_size=1` and was answered whole. A gRPC client refuses an answer over 4 MiB by default, so such a commit makes these calls fail in dash-api. Streaming does not help, since the message is part of the answer: it needs a limit in the contract, as patches have, to agree with Dash. One git process per step is fast enough for a code browser; a long-running `git cat-file --batch` can come later if profiling asks for it.

**Splitting patches.** `GetCommit` lists the changed files with `diff-tree --raw --numstat`, then reads `diff-tree -p` once and splits it at its `diff --git` lines, in the same order. A type change (file to symlink) prints two sections, which both go to one file. Each section's header is checked against the expected paths, quoted the way git quotes them, so a mismatch fails the request instead of attaching a patch to the wrong file.

## Consequences

- dash-api implements the code browser on these RPCs. The `Blob.language`, `Signature.user` and `Branch.protected` fields of its contract are filled by dash-api (`protected` is false until WBS-7.1).
- ci-svc can read `.git2-ci.yml` with `GetBlob` (`ref` = the pushed commit).
- The diff code is the base for `DiffService` (WBS-8.1, W4): comparing branches uses the same parsing and limits.
- The default branch does not exist until something is pushed to it. A repository with commits only on other branches (`git push origin master` when the default is `main`) is not empty, but an empty `ref` answers `NOT_FOUND`, and Dash offers the branches instead. Moving HEAD on the first push would be a new rule for every repository, so it is not done here.
- A file or ref whose name is not UTF-8 is listed with U+FFFD and cannot be opened. git2 does not create such names; only a push can.
- Creating and deleting branches and tags through the API is still to come; today they change only by push.
