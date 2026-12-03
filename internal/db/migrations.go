package db

import (
	"context"
	"fmt"
)

// migrations are forward-only; index i upgrades user_version i -> i+1.
var migrations = []string{
	`CREATE TABLE runs(
		id TEXT PRIMARY KEY,
		started_at TEXT NOT NULL,
		ended_at TEXT,
		status TEXT NOT NULL,
		turns INTEGER NOT NULL DEFAULT 0,
		tokens INTEGER NOT NULL DEFAULT 0,
		config TEXT,
		todo TEXT
	);
	CREATE TABLE system_nodes(
		id INTEGER PRIMARY KEY,
		kind TEXT NOT NULL,
		key TEXT NOT NULL UNIQUE,
		parent_id INTEGER REFERENCES system_nodes(id),
		label TEXT NOT NULL,
		attrs TEXT,
		created_at TEXT NOT NULL
	);
	CREATE TABLE exploration_nodes(
		id INTEGER PRIMARY KEY,
		run_id TEXT NOT NULL REFERENCES runs(id),
		kind TEXT NOT NULL CHECK(kind IN ('goal','intent','fact','finding')),
		parent_id INTEGER REFERENCES exploration_nodes(id),
		actor TEXT NOT NULL DEFAULT '',
		title TEXT NOT NULL,
		body TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);
	CREATE INDEX exploration_run ON exploration_nodes(run_id, kind);
	CREATE TABLE anchors(
		exploration_id INTEGER NOT NULL REFERENCES exploration_nodes(id),
		system_id INTEGER NOT NULL REFERENCES system_nodes(id),
		PRIMARY KEY(exploration_id, system_id)
	);
	CREATE TABLE wire_events(
		id INTEGER PRIMARY KEY,
		run_id TEXT NOT NULL,
		tape_id TEXT NOT NULL,
		seq INTEGER NOT NULL,
		kind TEXT NOT NULL,
		method TEXT NOT NULL,
		path TEXT NOT NULL,
		status INTEGER NOT NULL,
		req_bytes INTEGER NOT NULL,
		resp_bytes INTEGER NOT NULL,
		req_sha256 TEXT NOT NULL,
		resp_sha256 TEXT NOT NULL,
		error TEXT NOT NULL DEFAULT '',
		duration_ms INTEGER NOT NULL,
		created_at TEXT NOT NULL,
		UNIQUE(tape_id, seq)
	);
	CREATE TABLE findings(
		id TEXT PRIMARY KEY,
		run_id TEXT NOT NULL,
		intent_id INTEGER NOT NULL,
		actor TEXT NOT NULL,
		title TEXT NOT NULL,
		severity TEXT NOT NULL,
		invariant_id TEXT NOT NULL,
		invariant TEXT NOT NULL,
		wire_tape_id TEXT NOT NULL,
		exchange_seq INTEGER NOT NULL,
		evidence TEXT NOT NULL,
		status TEXT NOT NULL,
		replay_count INTEGER NOT NULL DEFAULT 0,
		last_replay_at TEXT,
		created_at TEXT NOT NULL
	);
	CREATE INDEX findings_tape ON findings(wire_tape_id);
	CREATE TABLE worker_traces(
		id INTEGER PRIMARY KEY,
		run_id TEXT NOT NULL,
		intent_id INTEGER NOT NULL,
		actor TEXT NOT NULL,
		turn INTEGER NOT NULL,
		role TEXT NOT NULL,
		content TEXT NOT NULL,
		created_at TEXT NOT NULL
	);
	CREATE INDEX traces_run ON worker_traces(run_id, intent_id);
	CREATE TABLE replays(
		id INTEGER PRIMARY KEY,
		tape_id TEXT NOT NULL,
		finding_id TEXT NOT NULL DEFAULT '',
		verdict TEXT NOT NULL,
		detail TEXT NOT NULL DEFAULT '',
		llm_calls INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL
	);`,
}

func (s *Store) migrate(ctx context.Context) error {
	var v int
	if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v > len(migrations) {
		return fmt.Errorf("database schema v%d is newer than this rattle (v%d)", v, len(migrations))
	}
	for i := v; i < len(migrations); i++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version=%d`, i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}
