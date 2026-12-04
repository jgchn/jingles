CREATE TABLE IF NOT EXISTS prs (
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    author TEXT NOT NULL,
    title TEXT NOT NULL,
    body TEXT NOT NULL DEFAULT '',
    url TEXT NOT NULL,
    state TEXT NOT NULL,                 -- types.PRState
    gh_state TEXT NOT NULL,              -- open | closed | merged
    is_draft INTEGER NOT NULL DEFAULT 0,
    head_sha TEXT NOT NULL,
    base_ref TEXT NOT NULL DEFAULT '',
    review_requested_ever INTEGER NOT NULL DEFAULT 0,
    requested_via TEXT,                  -- my login (direct) or "org/slug" of the team
    mergeable TEXT NOT NULL DEFAULT 'UNKNOWN',
    checks_state TEXT,                   -- success | failure | pending | awaiting_approval | NULL
    additions INTEGER NOT NULL DEFAULT 0,
    deletions INTEGER NOT NULL DEFAULT 0,
    changed_files INTEGER NOT NULL DEFAULT 0,
    last_snapshot_hash TEXT,
    last_activity_at TEXT NOT NULL,      -- last detected change (4.3); drives 48h dormancy
    round_count INTEGER NOT NULL DEFAULT 0,
    dirty INTEGER NOT NULL DEFAULT 0,    -- changed while a run was active; re-run on finish
    snoozed_until TEXT,
    review_held_since TEXT,              -- a review waits for green CI on the head (4.3)
    created_at TEXT NOT NULL,            -- GitHub created_at
    first_seen_at TEXT NOT NULL,
    PRIMARY KEY (repo, number)
);

CREATE TABLE IF NOT EXISTS runs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    kind TEXT NOT NULL,                  -- reviewer | fixer
    trigger TEXT NOT NULL,               -- types.Trigger
    model TEXT NOT NULL,                 -- after litellm alias translation
    posting TEXT NOT NULL,               -- manual | auto
    head_sha TEXT NOT NULL,
    config_sha TEXT,                     -- agent config commit pinned at creation (claude_config)
    status TEXT NOT NULL,                -- queued | running | succeeded | failed
    outcome TEXT,                        -- types.Outcome from the VERDICT/STATUS line
    result_line TEXT,
    detail TEXT,
    cost_usd REAL,
    run_token TEXT NOT NULL UNIQUE,      -- authenticates sandbox-run calls from this run
    job_name TEXT,
    transcript_path TEXT,
    error TEXT,
    created_at TEXT NOT NULL,
    started_at TEXT,
    finished_at TEXT,
    fix_state TEXT,                      -- fixer: pending (to push and reply) | applied
    pushed_sha TEXT                      -- fixer: the commit the controller pushed
);
CREATE INDEX IF NOT EXISTS runs_by_pr ON runs (repo, number, id);
CREATE INDEX IF NOT EXISTS runs_by_status ON runs (status, id);

CREATE TABLE IF NOT EXISTS drafts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id INTEGER NOT NULL UNIQUE REFERENCES runs (id),
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    commit_id TEXT NOT NULL,
    body TEXT NOT NULL,
    comments_json TEXT NOT NULL,         -- JSON list of DraftComment.to_dict()
    status TEXT NOT NULL,                -- types.DraftStatus
    created_at TEXT NOT NULL,
    posted_review_url TEXT,
    posted_at TEXT,
    review_id INTEGER,                   -- the GitHub review it became (manual: pending first)
    event TEXT NOT NULL DEFAULT 'COMMENT' -- COMMENT | APPROVE, once reviewing.py allowed it
);
CREATE INDEX IF NOT EXISTS drafts_by_status ON drafts (status, id);

CREATE TABLE IF NOT EXISTS finding_feedback (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    run_id INTEGER REFERENCES runs (id),
    draft_id INTEGER REFERENCES drafts (id),
    path TEXT,
    line INTEGER,
    finding TEXT NOT NULL,               -- the comment body the signal is about
    signal TEXT NOT NULL,                -- good | bad | edited
    source TEXT NOT NULL,                -- pending_review | github_reaction | thread
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS issues (
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    title TEXT NOT NULL,
    body TEXT NOT NULL DEFAULT '',
    author TEXT NOT NULL,
    url TEXT NOT NULL,
    state TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    first_seen_at TEXT NOT NULL,
    PRIMARY KEY (repo, number)
);

CREATE TABLE IF NOT EXISTS summaries (
    key TEXT PRIMARY KEY,                -- see chime.summaries for the key format
    text TEXT NOT NULL,
    model TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS kv (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS assignments (   -- the assigner's decisions (DESIGN.md 4.7)
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    head_sha TEXT NOT NULL,
    decision TEXT NOT NULL,              -- assign | skip | error
    decided_by TEXT NOT NULL,            -- rule | llm
    reason TEXT NOT NULL,
    evidence_json TEXT NOT NULL,
    config_sha TEXT,                     -- agent config whose pr-assigner.md the model read
    decided_at TEXT NOT NULL,
    requested_at TEXT                    -- when my review was requested on GitHub
);
CREATE INDEX IF NOT EXISTS assignments_by_pr ON assignments (repo, number, id);

CREATE TABLE IF NOT EXISTS ci_approvals (  -- the CI approver's decisions (DESIGN.md 4.8)
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    head_sha TEXT NOT NULL,
    author TEXT NOT NULL,
    run_ids_json TEXT NOT NULL,          -- the held runs the decision is about
    decision TEXT NOT NULL,              -- approve | escalate | error
    decided_by TEXT NOT NULL,            -- rule | llm | me
    reason TEXT NOT NULL,
    concerns_json TEXT NOT NULL DEFAULT '[]',
    evidence_json TEXT NOT NULL,
    config_sha TEXT,                     -- agent config whose pr-ci-approver.md the model read
    decided_at TEXT NOT NULL,
    approved_at TEXT,                    -- when the head's held runs were approved
    approved_by TEXT                     -- auto | me (through Jingles) | other (on GitHub)
);
CREATE INDEX IF NOT EXISTS ci_approvals_by_pr ON ci_approvals (repo, number, id);

CREATE TABLE IF NOT EXISTS commit_emails (  -- commit author email -> GitHub login
    email TEXT PRIMARY KEY,              -- lowercased
    login TEXT NOT NULL                  -- '' when GitHub links the email to no account
);

CREATE TABLE IF NOT EXISTS watched_issues (  -- the issue agents' view of an issue (DESIGN.md 4.9)
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    state TEXT NOT NULL,                 -- open | closed
    updated_at TEXT NOT NULL,            -- GitHub's updated_at when last looked at
    seen_at TEXT NOT NULL,               -- comments and events up to here were handled
    events_at TEXT NOT NULL,             -- the watcher counted reopens up to here
    body_hash TEXT NOT NULL DEFAULT '',  -- of the title and body the last run read
    assignees_json TEXT NOT NULL DEFAULT '[]',
    watch_paths_json TEXT NOT NULL DEFAULT '[]',
    closed_by_jingles INTEGER NOT NULL DEFAULT 0,
    human_reopens INTEGER NOT NULL DEFAULT 0,
    jingles_reopened_at TEXT,            -- tells Jingles' own reopen event from a person's
    implemented_at TEXT,                 -- the assigned event the implementer last ran for
    question_at TEXT,                    -- the implementer's open question, awaiting an answer
    pr_url TEXT,                         -- the implementer's draft PR
    first_seen_at TEXT NOT NULL,
    PRIMARY KEY (repo, number)
);

CREATE TABLE IF NOT EXISTS issue_asks (  -- "can I assign this to you?" (DESIGN.md 4.9)
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    login TEXT NOT NULL,
    comment_id INTEGER NOT NULL,         -- the ask; their reaction on it is consent
    run_id INTEGER,
    asked_at TEXT NOT NULL,
    outcome TEXT NOT NULL DEFAULT 'open', -- open | accepted | declined | lapsed | unassignable
    decided_at TEXT
);
CREATE INDEX IF NOT EXISTS issue_asks_by_issue ON issue_asks (repo, number, id);

CREATE TABLE IF NOT EXISTS issue_actions (  -- what Jingles did on issues, for the digest
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    run_id INTEGER,
    action TEXT NOT NULL,                -- comment | close | reopen | ask | assign | question | pr
    summary TEXT NOT NULL,
    url TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS issue_actions_by_time ON issue_actions (created_at);

CREATE TABLE IF NOT EXISTS team_memberships (
    team TEXT PRIMARY KEY,               -- "org/slug"
    refreshed_at TEXT NOT NULL
);
