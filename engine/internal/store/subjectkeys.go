package store

// Subjects are keyed origin/kind/id (core.SubjectKey), so a subject need not be a
// GitHub PR or issue. Migration 11 rewrites every table keyed on (repo, number)
// to that key, and renames the columns that held a head to version.
//
// Every row it finds came from the one GitHub connection a deploy had before
// connections, named github, so each key is github/<kind>/<repo>#<number>. A
// row's kind comes from its subject or its runs; GitHub numbers PRs and issues
// from one sequence per repo, so either tells it. A row neither knows (an agent's
// state on a subject retention already forgot) takes its own snapshot's kind, else
// pr. Snapshots become {"type": "github.<kind>", "value": ...}, with the
// connection in Origin, and their open state and close time become columns.
//
// It is frozen: a one-time migration of what deploys stored before adapters,
// which is why it alone in the engine names GitHub's origin, kinds, and push
// path. Migrations are append-only, so it never changes; nothing else may
// depend on what it names.

func init() {
	migrations = append(migrations,
		// 11: subject keys.
		`
CREATE TEMP TABLE subject_kinds AS
	SELECT repo, number, MIN(kind) AS kind FROM (
		SELECT repo, number, kind FROM subjects UNION ALL SELECT repo, number, kind FROM runs
	) GROUP BY repo, number;

CREATE TABLE runs_new (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	agent            TEXT    NOT NULL,
	subject          TEXT    NOT NULL,
	trigger          TEXT    NOT NULL,
	version          TEXT    NOT NULL DEFAULT '',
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
	ended_at         INTEGER NOT NULL DEFAULT 0,
	end_applied      INTEGER NOT NULL DEFAULT 0
);
INSERT INTO runs_new SELECT id, agent, 'github/' || kind || '/' || repo || '#' || number, trigger,
	head_sha, status, end_state, detail, agents_configmap, token_hash, pushed, cost_usd, error,
	created_at, started_at, ended_at, end_applied FROM runs;

CREATE TABLE subjects_new (
	subject    TEXT    PRIMARY KEY,
	origin     TEXT    NOT NULL,
	kind       TEXT    NOT NULL,
	snapshot   TEXT    NOT NULL, -- JSON; '' once retention dropped it
	open       INTEGER NOT NULL DEFAULT 0,
	closed_at  INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL
);
INSERT INTO subjects_new SELECT 'github/' || kind || '/' || repo || '#' || number, 'github', kind,
	CASE WHEN snapshot = '' THEN '' ELSE json_object('type', 'github.' || kind,
		'value', json_set(json_extract(snapshot, '$.' || kind), '$.Origin', 'github')) END,
	CASE WHEN snapshot = '' THEN 0 ELSE json_extract(snapshot, '$.' || kind || '.State') = 'open' END,
	CASE WHEN closed_at != 0 OR snapshot = '' THEN closed_at ELSE
		coalesce((SELECT CASE WHEN t LIKE '0001-%' THEN 0
			ELSE CAST(round((julianday(t) - 2440587.5) * 86400) AS INTEGER) * 1000000000 END
			FROM (SELECT json_extract(snapshot, '$.' || kind || '.ClosedAt') AS t)), 0) END,
	updated_at FROM subjects;

CREATE TABLE agent_subjects_new (
	agent        TEXT    NOT NULL,
	subject      TEXT    NOT NULL,
	snapshot     TEXT    NOT NULL DEFAULT '', -- JSON
	first_seen   INTEGER NOT NULL,
	rounds       INTEGER NOT NULL DEFAULT 0,
	dormant      INTEGER NOT NULL DEFAULT 0,
	hold_since   INTEGER NOT NULL DEFAULT 0,
	hold_version TEXT    NOT NULL DEFAULT '',
	hold_trigger TEXT    NOT NULL DEFAULT '',
	last_version TEXT    NOT NULL DEFAULT '',
	updated_at   INTEGER NOT NULL,
	PRIMARY KEY (agent, subject)
);
INSERT INTO agent_subjects_new SELECT agent, 'github/' || k || '/' || repo || '#' || number,
	CASE WHEN snapshot = '' THEN '' ELSE json_object('type', 'github.' || json_extract(snapshot, '$.kind'),
		'value', json_set(json_extract(snapshot, '$.' || json_extract(snapshot, '$.kind')), '$.Origin', 'github')) END,
	first_seen, rounds, dormant, hold_since, hold_head, hold_trigger, last_head, updated_at
	FROM (SELECT a.*, coalesce(sk.kind, CASE WHEN a.snapshot = '' THEN NULL ELSE json_extract(a.snapshot, '$.kind') END, 'pr') AS k
		FROM agent_subjects a LEFT JOIN subject_kinds sk ON sk.repo = a.repo AND sk.number = a.number);

CREATE TABLE audit_new (
	run_id       INTEGER NOT NULL REFERENCES runs_new (id),
	seq          INTEGER NOT NULL,
	at           INTEGER NOT NULL,
	agent        TEXT    NOT NULL,
	subject      TEXT    NOT NULL,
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
	version      TEXT    NOT NULL DEFAULT '', -- the subject version the call left (a push's commit)
	PRIMARY KEY (run_id, seq)
);
-- A call's subject is its run's. A landed push left its commit, which the push
-- recorded as its response id.
INSERT INTO audit_new SELECT a.run_id, a.seq, a.at, a.agent, r.subject, a.action, a.method, a.path,
	a.summary, a.body, a.outcome, a.reason, a.marker, a.status, a.response_id, a.response_url,
	CASE WHEN a.path = '/builtin/push' AND a.outcome = 'ok' THEN a.response_id ELSE '' END
	FROM audit a JOIN runs_new r ON r.id = a.run_id;

CREATE TABLE review_drafts_new (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id     INTEGER NOT NULL REFERENCES runs_new (id),
	agent      TEXT    NOT NULL,
	subject    TEXT    NOT NULL,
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
INSERT INTO review_drafts_new SELECT d.id, d.run_id, d.agent, r.subject, d.commit_id, d.event, d.body,
	d.comments, d.mode, d.status, d.review_id, d.marker, d.error, d.created_at, d.updated_at
	FROM review_drafts d JOIN runs_new r ON r.id = d.run_id;

CREATE TABLE review_feedback_new (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	agent      TEXT    NOT NULL,
	run_id     INTEGER NOT NULL REFERENCES runs_new (id),
	draft_id   INTEGER NOT NULL REFERENCES review_drafts_new (id),
	subject    TEXT    NOT NULL,
	path       TEXT    NOT NULL DEFAULT '',
	line       INTEGER NOT NULL DEFAULT 0,
	finding    TEXT    NOT NULL, -- the agent's comment, without its marker
	signal     TEXT    NOT NULL, -- bad (I deleted it) or edited
	created_at INTEGER NOT NULL
);
INSERT INTO review_feedback_new SELECT f.id, f.agent, f.run_id, f.draft_id, r.subject, f.path, f.line,
	f.finding, f.signal, f.created_at FROM review_feedback f JOIN runs_new r ON r.id = f.run_id;

CREATE TABLE pings_new (
	kind    TEXT    NOT NULL,
	subject TEXT    NOT NULL,
	version TEXT    NOT NULL,
	sent_at INTEGER NOT NULL,
	PRIMARY KEY (kind, subject, version)
);
INSERT INTO pings_new SELECT p.kind, 'github/' || coalesce(sk.kind, 'pr') || '/' || p.repo || '#' || p.number,
	p.head, p.sent_at FROM pings p LEFT JOIN subject_kinds sk ON sk.repo = p.repo AND sk.number = p.number;

CREATE TABLE script_state_new (
	agent      TEXT    NOT NULL,
	subject    TEXT    NOT NULL,
	version    TEXT    NOT NULL,
	value      TEXT    NOT NULL, -- JSON
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (agent, subject, version)
);
INSERT INTO script_state_new SELECT s.agent, 'github/' || coalesce(sk.kind, 'pr') || '/' || s.repo || '#' || s.number,
	s.head, s.value, s.updated_at FROM script_state s LEFT JOIN subject_kinds sk ON sk.repo = s.repo AND sk.number = s.number;

CREATE TABLE agent_marks_new (
	agent     TEXT    NOT NULL,
	subject   TEXT    NOT NULL,
	active_at INTEGER NOT NULL DEFAULT 0, -- last trigger, run, or wake; dormancy counts from it
	acked_at  INTEGER NOT NULL DEFAULT 0, -- newest comment hold.ack reacted to
	PRIMARY KEY (agent, subject)
);
INSERT INTO agent_marks_new SELECT m.agent, 'github/' || coalesce(sk.kind, 'pr') || '/' || m.repo || '#' || m.number,
	m.active_at, m.acked_at FROM agent_marks m LEFT JOIN subject_kinds sk ON sk.repo = m.repo AND sk.number = m.number;

CREATE TABLE pending_pings_new (
	agent       TEXT    NOT NULL,
	subject     TEXT    NOT NULL,
	kind        TEXT    NOT NULL,
	version     TEXT    NOT NULL,
	run_version TEXT    NOT NULL DEFAULT '', -- the version a pinging run started on when it made a newer one
	end_state   TEXT    NOT NULL DEFAULT '',
	detail      TEXT    NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL,
	PRIMARY KEY (agent, subject)
);
INSERT INTO pending_pings_new SELECT p.agent, 'github/' || coalesce(sk.kind, 'pr') || '/' || p.repo || '#' || p.number,
	p.kind, p.head, p.run_head, p.end_state, p.detail, p.created_at
	FROM pending_pings p LEFT JOIN subject_kinds sk ON sk.repo = p.repo AND sk.number = p.number;

-- When each agent first watched each part of an origin its source lists: for
-- GitHub, a repo, as github/<owner>/<name>.
CREATE TABLE agent_scopes (
	agent         TEXT    NOT NULL,
	scope         TEXT    NOT NULL,
	watched_since INTEGER NOT NULL,
	PRIMARY KEY (agent, scope)
);
INSERT INTO agent_scopes SELECT agent, 'github/' || repo, watched_since FROM agent_repos;

-- The new tables replace the old ones. The new children reference runs_new and
-- review_drafts_new, which the renames rewrite; the old children go first, so
-- nothing references the old runs when it goes.
DROP TABLE review_feedback;
DROP TABLE review_drafts;
DROP TABLE audit;
DROP TABLE runs;
DROP TABLE subjects;
DROP TABLE agent_subjects;
DROP TABLE pings;
DROP TABLE script_state;
DROP TABLE agent_marks;
DROP TABLE pending_pings;
DROP TABLE agent_repos;
ALTER TABLE runs_new RENAME TO runs;
ALTER TABLE subjects_new RENAME TO subjects;
ALTER TABLE agent_subjects_new RENAME TO agent_subjects;
ALTER TABLE audit_new RENAME TO audit;
ALTER TABLE review_drafts_new RENAME TO review_drafts;
ALTER TABLE review_feedback_new RENAME TO review_feedback;
ALTER TABLE pings_new RENAME TO pings;
ALTER TABLE script_state_new RENAME TO script_state;
ALTER TABLE agent_marks_new RENAME TO agent_marks;
ALTER TABLE pending_pings_new RENAME TO pending_pings;
DROP TABLE subject_kinds;

CREATE INDEX runs_subject ON runs (subject, agent);
CREATE INDEX runs_status_ended ON runs (status, ended_at);
CREATE UNIQUE INDEX runs_token ON runs (token_hash) WHERE token_hash != '';
CREATE INDEX subjects_open ON subjects (origin, kind, open);
CREATE INDEX audit_subject ON audit (subject, agent, action);
CREATE INDEX review_drafts_subject ON review_drafts (subject, status);
CREATE INDEX review_drafts_review ON review_drafts (review_id) WHERE review_id != 0;
CREATE INDEX review_feedback_agent ON review_feedback (agent, created_at);
`,
		// 12: records (records.go).
		recordsMigration,
		// 13: end actions that wait for their adapter (engine.go).
		endActionsMigration)
}
