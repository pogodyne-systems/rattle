// Package db is the embedded SQLite dual-graph store.
//
// System Graph: canonical map of what exists on the target
// (product -> interface -> endpoint/state), deduplicated by key.
// Exploration Graph: ledger of what was tested (goal -> intent -> fact/finding),
// plus raw worker traces. Anchors link the two for coverage.
package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Store wraps the SQLite handle.
type Store struct {
	db *sql.DB
}

// Open creates/opens the database at path and applies forward migrations.
func Open(path string) (*Store, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
	}
	dsn := path + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)"
	if path == ":memory:" {
		dsn = "file::memory:?_pragma=foreign_keys(1)"
	}
	h, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	h.SetMaxOpenConns(1) // single writer; keeps :memory: coherent too
	s := &Store{db: h}
	if err := s.migrate(context.Background()); err != nil {
		h.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// ---- runs ----

// Run is one `rattle run` invocation.
type Run struct {
	ID        string
	StartedAt string
	EndedAt   string
	Status    string
	Turns     int
	Tokens    int
	Todo      string
}

// StartRun inserts a run row.
func (s *Store) StartRun(ctx context.Context, id, cfgJSON string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO runs(id, started_at, status, config) VALUES(?,?,?,?)`, id, now(), "running", cfgJSON)
	return err
}

// EndRun finalises a run row.
func (s *Store) EndRun(ctx context.Context, id, status string, turns, tokens int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runs SET ended_at=?, status=?, turns=?, tokens=? WHERE id=?`, now(), status, turns, tokens, id)
	return err
}

// SetTodo stores the planner's durable todolist (JSON).
func (s *Store) SetTodo(ctx context.Context, runID, todoJSON string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runs SET todo=? WHERE id=?`, todoJSON, runID)
	return err
}

// Runs lists runs newest first.
func (s *Store) Runs(ctx context.Context, limit int) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, started_at, COALESCE(ended_at,''), status, turns, tokens, COALESCE(todo,'') FROM runs ORDER BY started_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		if err := rows.Scan(&r.ID, &r.StartedAt, &r.EndedAt, &r.Status, &r.Turns, &r.Tokens, &r.Todo); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- system graph ----

// SystemNode is a canonical thing on the target.
type SystemNode struct {
	ID       int64
	Kind     string // product | interface | endpoint | state
	Key      string
	ParentID int64
	Label    string
	Hits     int // anchors pointing at it (filled by Coverage)
}

// UpsertSystemNode deduplicates by key and returns the node id.
func (s *Store) UpsertSystemNode(ctx context.Context, kind, key string, parentID int64, label string, attrs map[string]any) (int64, error) {
	a, _ := json.Marshal(attrs)
	var parent any
	if parentID > 0 {
		parent = parentID
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO system_nodes(kind, key, parent_id, label, attrs, created_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(key) DO NOTHING`, kind, key, parent, label, string(a), now())
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.db.QueryRowContext(ctx, `SELECT id FROM system_nodes WHERE key=?`, key).Scan(&id)
	return id, err
}

// Coverage lists system nodes with their anchor counts.
func (s *Store) Coverage(ctx context.Context) ([]SystemNode, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT n.id, n.kind, n.key, COALESCE(n.parent_id,0), n.label, COUNT(a.system_id)
		FROM system_nodes n LEFT JOIN anchors a ON a.system_id=n.id GROUP BY n.id ORDER BY n.key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SystemNode
	for rows.Next() {
		var n SystemNode
		if err := rows.Scan(&n.ID, &n.Kind, &n.Key, &n.ParentID, &n.Label, &n.Hits); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ---- exploration graph ----

// ExplorationNode is a goal, intent, fact or finding.
type ExplorationNode struct {
	ID       int64
	RunID    string
	Kind     string
	ParentID int64
	Actor    string
	Title    string
	Body     string
	Status   string
}

// AddExploration inserts an exploration node.
func (s *Store) AddExploration(ctx context.Context, n ExplorationNode) (int64, error) {
	var parent any
	if n.ParentID > 0 {
		parent = n.ParentID
	}
	t := now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO exploration_nodes(run_id, kind, parent_id, actor, title, body, status, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?)`, n.RunID, n.Kind, parent, n.Actor, n.Title, n.Body, n.Status, t, t)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateExploration sets status and body.
func (s *Store) UpdateExploration(ctx context.Context, id int64, status, body string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE exploration_nodes SET status=?, body=?, updated_at=? WHERE id=?`, status, body, now(), id)
	return err
}

// Explorations lists a run's exploration nodes of a kind ("" for all).
func (s *Store) Explorations(ctx context.Context, runID, kind string) ([]ExplorationNode, error) {
	q := `SELECT id, run_id, kind, COALESCE(parent_id,0), actor, title, body, status FROM exploration_nodes WHERE run_id=?`
	args := []any{runID}
	if kind != "" {
		q += ` AND kind=?`
		args = append(args, kind)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExplorationNode
	for rows.Next() {
		var n ExplorationNode
		if err := rows.Scan(&n.ID, &n.RunID, &n.Kind, &n.ParentID, &n.Actor, &n.Title, &n.Body, &n.Status); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Anchor links an exploration node to a system node (idempotent).
func (s *Store) Anchor(ctx context.Context, explorationID, systemID int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO anchors(exploration_id, system_id) VALUES(?,?)`, explorationID, systemID)
	return err
}

// ---- wire events ----

// WireEvent indexes one tape exchange.
type WireEvent struct {
	RunID      string
	TapeID     string
	Seq        int
	Kind       string
	Method     string
	Path       string
	Status     int
	ReqBytes   int
	RespBytes  int
	ReqSHA256  string
	RespSHA256 string
	Error      string
	DurationMS int64
}

// AddWireEvent inserts a wire_events row.
func (s *Store) AddWireEvent(ctx context.Context, e WireEvent) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO wire_events(run_id, tape_id, seq, kind, method, path, status, req_bytes, resp_bytes, req_sha256, resp_sha256, error, duration_ms, created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, e.RunID, e.TapeID, e.Seq, e.Kind, e.Method, e.Path, e.Status, e.ReqBytes, e.RespBytes, e.ReqSHA256, e.RespSHA256, e.Error, e.DurationMS, now())
	return err
}

// CountWireEvents counts exchanges on a tape.
func (s *Store) CountWireEvents(ctx context.Context, tapeID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM wire_events WHERE tape_id=?`, tapeID).Scan(&n)
	return n, err
}

// ---- findings ----

// Finding is a violated invariant backed by a wire tape.
type Finding struct {
	ID           string
	RunID        string
	IntentID     int64
	Actor        string
	Title        string
	Severity     string
	InvariantID  string
	Invariant    string // JSON of invariant.Invariant, so replay needs no pack
	WireTapeID   string
	ExchangeSeq  int
	Evidence     string
	Status       string // open | reproducible | fixed
	ReplayCount  int
	LastReplayAt string
	CreatedAt    string
}

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// AddFinding inserts a finding and assigns an id.
func (s *Store) AddFinding(ctx context.Context, f *Finding) error {
	if f.ID == "" {
		h := sha256.Sum256([]byte(f.WireTapeID + "|" + f.InvariantID + "|" + fmt.Sprint(f.ExchangeSeq)))
		f.ID = "f_" + hex.EncodeToString(h[:6])
	}
	if f.Status == "" {
		f.Status = "open"
	}
	f.CreatedAt = now()
	_, err := s.db.ExecContext(ctx, `INSERT INTO findings(id, run_id, intent_id, actor, title, severity, invariant_id, invariant, wire_tape_id, exchange_seq, evidence, status, created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, f.ID, f.RunID, f.IntentID, f.Actor, f.Title, f.Severity, f.InvariantID, f.Invariant, f.WireTapeID, f.ExchangeSeq, f.Evidence, f.Status, f.CreatedAt)
	return err
}

const findingCols = `id, run_id, intent_id, actor, title, severity, invariant_id, invariant, wire_tape_id, exchange_seq, evidence, status, replay_count, COALESCE(last_replay_at,''), created_at`

func scanFinding(sc interface{ Scan(...any) error }) (Finding, error) {
	var f Finding
	err := sc.Scan(&f.ID, &f.RunID, &f.IntentID, &f.Actor, &f.Title, &f.Severity, &f.InvariantID, &f.Invariant, &f.WireTapeID, &f.ExchangeSeq, &f.Evidence, &f.Status, &f.ReplayCount, &f.LastReplayAt, &f.CreatedAt)
	return f, err
}

// Findings lists findings, optionally filtered by run or tape.
func (s *Store) Findings(ctx context.Context, runID, tapeID string) ([]Finding, error) {
	q := `SELECT ` + findingCols + ` FROM findings WHERE 1=1`
	var args []any
	if runID != "" {
		q += ` AND run_id=?`
		args = append(args, runID)
	}
	if tapeID != "" {
		q += ` AND wire_tape_id=?`
		args = append(args, tapeID)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY created_at`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Finding
	for rows.Next() {
		f, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// Finding fetches one finding by id.
func (s *Store) Finding(ctx context.Context, id string) (Finding, error) {
	f, err := scanFinding(s.db.QueryRowContext(ctx, `SELECT `+findingCols+` FROM findings WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return f, ErrNotFound
	}
	return f, err
}

// RecordReplay stores a replay verdict and updates the finding status.
func (s *Store) RecordReplay(ctx context.Context, tapeID, findingID, verdict, detail string, llmCalls int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t := now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO replays(tape_id, finding_id, verdict, detail, llm_calls, created_at) VALUES(?,?,?,?,?,?)`, tapeID, findingID, verdict, detail, llmCalls, t); err != nil {
		return err
	}
	if findingID != "" {
		status := map[string]string{"still_reproducible": "reproducible", "fixed": "fixed"}[verdict]
		if _, err := tx.ExecContext(ctx, `UPDATE findings SET status=COALESCE(NULLIF(?,''), status), replay_count=replay_count+1, last_replay_at=? WHERE id=?`, status, t, findingID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- worker traces ----

// Trace is one raw message in a worker conversation.
type Trace struct {
	ID       int64
	RunID    string
	IntentID int64
	Actor    string
	Turn     int
	Role     string
	Content  string
}

// AddTrace appends a worker trace.
func (s *Store) AddTrace(ctx context.Context, t Trace) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO worker_traces(run_id, intent_id, actor, turn, role, content, created_at) VALUES(?,?,?,?,?,?,?)`,
		t.RunID, t.IntentID, t.Actor, t.Turn, t.Role, t.Content, now())
	return err
}

// SearchTraces does a case-insensitive substring search over a run's traces,
// excluding one intent (the caller's own).
func (s *Store) SearchTraces(ctx context.Context, runID string, excludeIntent int64, query string, limit int) ([]Trace, error) {
	like := "%" + strings.ToLower(query) + "%"
	rows, err := s.db.QueryContext(ctx, `SELECT id, run_id, intent_id, actor, turn, role, content FROM worker_traces
		WHERE run_id=? AND intent_id<>? AND lower(content) LIKE ? ORDER BY id DESC LIMIT ?`, runID, excludeIntent, like, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Trace
	for rows.Next() {
		var t Trace
		if err := rows.Scan(&t.ID, &t.RunID, &t.IntentID, &t.Actor, &t.Turn, &t.Role, &t.Content); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ---- fingerprint ----

// Fingerprint summarises graph state for a run; it changes whenever a node,
// anchor, finding or wire event is added or an exploration node is updated.
func (s *Store) Fingerprint(ctx context.Context, runID string) (string, error) {
	var a, b, c, d int64
	var e string
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM system_nodes),
		(SELECT COUNT(*) FROM anchors),
		(SELECT COUNT(*) FROM findings WHERE run_id=?1),
		(SELECT COUNT(*) FROM exploration_nodes WHERE run_id=?1),
		(SELECT COALESCE(MAX(updated_at),'') FROM exploration_nodes WHERE run_id=?1)`, runID).Scan(&a, &b, &c, &d, &e)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256([]byte(fmt.Sprintf("%d|%d|%d|%d|%s", a, b, c, d, e)))
	return hex.EncodeToString(h[:8]), nil
}
