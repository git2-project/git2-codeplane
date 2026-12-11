-- git-svc: protected branches, whose push rules git-svc enforces (ADR 0018)
-- One row per protected branch of a repository. git-svc applies push_access
-- to pushes in its pre-receive hook; dash-api applies merge_access and
-- required_approvals before it asks git-svc to merge. The source of truth is
-- git2's migrations/. git2-codeplane keeps an identical copy for its tests.
--   branch:             branch name without "refs/heads/", matched exactly
--   push_access:        lowest repository level that may push directly
--   merge_access:       lowest repository level that may merge
--   required_approvals: approvals a merge request needs before a merge
-- The rows of a repository go when its row is removed; a soft delete keeps
-- them.
CREATE TABLE IF NOT EXISTS git_svc.protected_branches (
    repository_id      UUID        NOT NULL REFERENCES git_svc.repositories (id) ON DELETE CASCADE,
    branch             TEXT        NOT NULL CHECK (octet_length(branch) BETWEEN 1 AND 255),
    push_access        TEXT        NOT NULL CHECK (push_access IN ('nobody', 'maintain', 'write')),
    merge_access       TEXT        NOT NULL CHECK (merge_access IN ('maintain', 'write')),
    required_approvals SMALLINT    NOT NULL CHECK (required_approvals BETWEEN 0 AND 10),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (repository_id, branch)
);
