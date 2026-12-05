package store

// migrations are applied in order; PRAGMA user_version records how many ran.
// Never edit one that has shipped: append a new one.
//
// Columns named head (head_sha, hold_head, last_head, pings.head,
// pending_pings.head and run_head) hold a subject's version, which for a PR is
// its head commit. They keep their names until the subject key migration
// rebuilds these tables.
var migrations = []string{
	// 1: the engine's state.
	`
CREATE TABLE runs (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	agent            TEXT    NOT NULL,
	kind             TEXT    NOT NULL,
	repo             TEXT    NOT NULL,
	number           INTEGER NOT NULL,
	trigger          TEXT    NOT NULL,
	head_sha         TEXT    NOT NULL DEFAULT '',
	status           TEXT    NOT NULL,
	end_state        TEXT    NOT NULL DEFAULT '',
	detail           TEXT    NOT NULL DEFAULT '',
	agents_configmap TEXT    NOT NULL DEFAULT '',
	token_hash       TEXT    NOT NULL DEFAULT '',
	pushed           INTEGER NOT NULL DEFAULT 0,
	cost_usd         REAL    NOT NULL DEFAULT 0,
	error            TEXT    NOT NULL DEFAULT '',
	created_at       INTEGER NOT NULL,
	started_at       INTEGER NOT NULL DEFAULT 0,
	ended_at         INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX runs_subject ON runs (repo, number, agent);
CREATE INDEX runs_status ON runs (status);
CREATE UNIQUE INDEX runs_token ON runs (token_hash) WHERE token_hash != '';

-- The newest snapshot of each subject, shared by every agent watching it.
CREATE TABLE subjects (
	repo       TEXT    NOT NULL,
	number     INTEGER NOT NULL,
	kind       TEXT    NOT NULL,
	snapshot   TEXT    NOT NULL, -- JSON
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (repo, number)
);

-- Each agent's view of a subject: what it last compared against (its baseline
-- at first sight), its loop count, dormancy, hold, and last successful head.
CREATE TABLE agent_subjects (
	agent        TEXT    NOT NULL,
	repo         TEXT    NOT NULL,
	number       INTEGER NOT NULL,
	snapshot     TEXT    NOT NULL DEFAULT '', -- JSON
	first_seen   INTEGER NOT NULL,
	rounds       INTEGER NOT NULL DEFAULT 0,
	dormant      INTEGER NOT NULL DEFAULT 0,
	hold_since   INTEGER NOT NULL DEFAULT 0,
	hold_head    TEXT    NOT NULL DEFAULT '',
	hold_trigger TEXT    NOT NULL DEFAULT '',
	last_head    TEXT    NOT NULL DEFAULT '',
	updated_at   INTEGER NOT NULL,
	PRIMARY KEY (agent, repo, number)
);

CREATE TABLE audit (
	run_id       INTEGER NOT NULL REFERENCES runs (id),
	seq          INTEGER NOT NULL,
	at           INTEGER NOT NULL,
	agent        TEXT    NOT NULL,
	repo         TEXT    NOT NULL,
	number       INTEGER NOT NULL,
	action       TEXT    NOT NULL DEFAULT '',
	method       TEXT    NOT NULL DEFAULT '',
	path         TEXT    NOT NULL DEFAULT '',
	summary      TEXT    NOT NULL DEFAULT '',
	body         TEXT    NOT NULL DEFAULT '',
	outcome      TEXT    NOT NULL,
	reason       TEXT    NOT NULL DEFAULT '',
	marker       TEXT    NOT NULL DEFAULT '',
	status       INTEGER NOT NULL DEFAULT 0,
	response_id  TEXT    NOT NULL DEFAULT '',
	response_url TEXT    NOT NULL DEFAULT '',
	PRIMARY KEY (run_id, seq)
);
CREATE INDEX audit_subject ON audit (repo, number, agent, action);

-- Reviews on their way to GitHub through review delivery: waiting drafts in
-- manual mode, and pending reviews followed by id.
CREATE TABLE review_drafts (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id     INTEGER NOT NULL REFERENCES runs (id),
	agent      TEXT    NOT NULL,
	repo       TEXT    NOT NULL,
	number     INTEGER NOT NULL,
	commit_id  TEXT    NOT NULL,
	event      TEXT    NOT NULL DEFAULT '',
	body       TEXT    NOT NULL DEFAULT '',
	comments   TEXT    NOT NULL DEFAULT '[]', -- JSON
	mode       TEXT    NOT NULL,
	status     TEXT    NOT NULL,
	review_id  INTEGER NOT NULL DEFAULT 0,
	marker     TEXT    NOT NULL DEFAULT '',
	error      TEXT    NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX review_drafts_subject ON review_drafts (repo, number, status);

-- One ping of each kind per head.
CREATE TABLE pings (
	kind    TEXT    NOT NULL,
	repo    TEXT    NOT NULL,
	number  INTEGER NOT NULL,
	head    TEXT    NOT NULL,
	sent_at INTEGER NOT NULL,
	PRIMARY KEY (kind, repo, number, head)
);

-- Script agents' decisions (the assigner's and CI approver's), through the
-- state API.
CREATE TABLE script_state (
	agent      TEXT    NOT NULL,
	repo       TEXT    NOT NULL,
	number     INTEGER NOT NULL,
	head       TEXT    NOT NULL,
	value      TEXT    NOT NULL, -- JSON
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (agent, repo, number, head)
);

CREATE TABLE kv (
	key        TEXT    PRIMARY KEY,
	value      TEXT    NOT NULL,
	updated_at INTEGER NOT NULL
);
`,
	// 2: feedback from my edits to agent reviews (DESIGN 6.3): agent comments I
	// deleted or edited before submitting a pending review, for that agent's next runs.
	`
CREATE TABLE review_feedback (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	agent      TEXT    NOT NULL,
	run_id     INTEGER NOT NULL REFERENCES runs (id),
	draft_id   INTEGER NOT NULL REFERENCES review_drafts (id),
	repo       TEXT    NOT NULL,
	number     INTEGER NOT NULL,
	path       TEXT    NOT NULL DEFAULT '',
	line       INTEGER NOT NULL DEFAULT 0,
	finding    TEXT    NOT NULL, -- the agent's comment, without its marker
	signal     TEXT    NOT NULL, -- bad (I deleted it) or edited
	created_at INTEGER NOT NULL
);
CREATE INDEX review_feedback_agent ON review_feedback (agent, created_at);
CREATE INDEX review_drafts_review ON review_drafts (review_id) WHERE review_id != 0;
`,
}
