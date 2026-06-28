// Package store is the persistence layer for pegasus-control. It keeps
// scenarios and run history in a single-file SQLite database using the pure-Go
// modernc.org/sqlite driver (no CGo), so the final binary stays statically
// linkable into a scratch container.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver

	"github.com/lodgvideon/pegasus-control/internal/schema"
)

// ErrNotFound is returned by Get* methods when no row matches the given id.
var ErrNotFound = errors.New("store: not found")

// timeLayout is the canonical on-disk timestamp format: RFC3339 with nanosecond
// precision, always stored in UTC. We format timestamps ourselves rather than
// leaning on driver-specific time handling so the column contents are
// deterministic and portable across SQLite tooling.
const timeLayout = time.RFC3339Nano

const migrations = `
CREATE TABLE IF NOT EXISTS scenarios (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	name       TEXT    NOT NULL,
	source     TEXT    NOT NULL,
	created_at TEXT    NOT NULL
);

CREATE TABLE IF NOT EXISTS runs (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	scenario_id   INTEGER NOT NULL REFERENCES scenarios(id),
	status        TEXT    NOT NULL,
	started_at    TEXT    NOT NULL,
	finished_at   TEXT,
	summary_json  TEXT,
	artifact_path TEXT    NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_runs_scenario ON runs(scenario_id);
`

// Store holds a database handle plus the prepared statements that back each
// query. It carries no global state, so multiple Stores (e.g. in tests) are
// fully independent.
type Store struct {
	db *sql.DB

	stmtInsScenario  *sql.Stmt
	stmtGetScenario  *sql.Stmt
	stmtListScenario *sql.Stmt
	stmtInsRun       *sql.Stmt
	stmtGetRun       *sql.Stmt
	stmtStartRun     *sql.Stmt
	stmtFinishRun    *sql.Stmt
	stmtSetArtifact  *sql.Stmt
}

// New opens (creating if necessary) the SQLite database at path, applies
// migrations, and prepares statements.
func New(ctx context.Context, path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	// SQLite is a single-writer engine. Pinning the pool to one connection
	// serializes writes (the run goroutine writes while API requests read),
	// which trades a little concurrency for zero SQLITE_BUSY errors — the right
	// call for a single-node MVP. It also means the per-connection PRAGMAs below
	// apply for the lifetime of the one connection we keep.
	db.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA journal_mode = WAL;",  // concurrent readers during a write
		"PRAGMA busy_timeout = 5000;", // wait up to 5s instead of erroring
		"PRAGMA foreign_keys = ON;",   // enforce runs.scenario_id integrity
	}
	for _, p := range pragmas {
		if _, err := db.ExecContext(ctx, p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("pragma %q: %w", p, err)
		}
	}

	if _, err := db.ExecContext(ctx, migrations); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}

	// Bring databases created before the artifact feature up to date. The CREATE
	// TABLE above already carries artifact_path for fresh files; this ALTER is the
	// matching path for an existing runs table, which CREATE ... IF NOT EXISTS
	// silently leaves alone.
	if err := ensureColumn(ctx, db, "runs", "artifact_path", "TEXT NOT NULL DEFAULT ''"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate runs.artifact_path: %w", err)
	}

	s := &Store{db: db}
	if err := s.prepare(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// ensureColumn adds column to table if it is not already present, making the
// migration idempotent across restarts. table/column/decl are compile-time
// constants here (never user input), so interpolating them into the DDL is safe.
func ensureColumn(ctx context.Context, db *sql.DB, table, column, decl string) error {
	rows, err := db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return fmt.Errorf("table_info(%s): %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid       int
			name      string
			ctype     string
			notnull   int
			dflt      sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return fmt.Errorf("scan table_info: %w", err)
		}
		if name == column {
			return nil // already present — nothing to do
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate table_info: %w", err)
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, decl)); err != nil {
		return fmt.Errorf("add column %s.%s: %w", table, column, err)
	}
	return nil
}

func (s *Store) prepare(ctx context.Context) error {
	stmts := []struct {
		dst   **sql.Stmt
		query string
	}{
		{&s.stmtInsScenario, `INSERT INTO scenarios(name, source, created_at) VALUES(?, ?, ?)`},
		{&s.stmtGetScenario, `SELECT id, name, source, created_at FROM scenarios WHERE id = ?`},
		{&s.stmtListScenario, `SELECT id, name, source, created_at FROM scenarios ORDER BY id`},
		{&s.stmtInsRun, `INSERT INTO runs(scenario_id, status, started_at) VALUES(?, ?, ?)`},
		{&s.stmtGetRun, `SELECT id, scenario_id, status, started_at, finished_at, summary_json, artifact_path FROM runs WHERE id = ?`},
		{&s.stmtStartRun, `UPDATE runs SET status = ?, started_at = ? WHERE id = ?`},
		{&s.stmtFinishRun, `UPDATE runs SET status = ?, finished_at = ?, summary_json = ? WHERE id = ?`},
		{&s.stmtSetArtifact, `UPDATE runs SET artifact_path = ? WHERE id = ?`},
	}
	for _, st := range stmts {
		stmt, err := s.db.PrepareContext(ctx, st.query)
		if err != nil {
			return fmt.Errorf("prepare %q: %w", st.query, err)
		}
		*st.dst = stmt
	}
	return nil
}

// Close releases prepared statements and the database handle.
func (s *Store) Close() error {
	for _, stmt := range []*sql.Stmt{
		s.stmtInsScenario, s.stmtGetScenario, s.stmtListScenario,
		s.stmtInsRun, s.stmtGetRun, s.stmtStartRun, s.stmtFinishRun, s.stmtSetArtifact,
	} {
		if stmt != nil {
			_ = stmt.Close()
		}
	}
	return s.db.Close()
}

// CreateScenario inserts sc and returns it with ID and CreatedAt populated.
func (s *Store) CreateScenario(ctx context.Context, sc schema.Scenario) (schema.Scenario, error) {
	src, err := json.Marshal(sc.Source)
	if err != nil {
		return schema.Scenario{}, fmt.Errorf("marshal source: %w", err)
	}
	now := time.Now().UTC()
	res, err := s.stmtInsScenario.ExecContext(ctx, sc.Name, string(src), now.Format(timeLayout))
	if err != nil {
		return schema.Scenario{}, fmt.Errorf("insert scenario: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return schema.Scenario{}, fmt.Errorf("last insert id: %w", err)
	}
	sc.ID = id
	sc.CreatedAt = now
	return sc, nil
}

// GetScenario returns the scenario with the given id, or ErrNotFound.
func (s *Store) GetScenario(ctx context.Context, id int64) (schema.Scenario, error) {
	var (
		sc      schema.Scenario
		src     string
		created string
	)
	err := s.stmtGetScenario.QueryRowContext(ctx, id).Scan(&sc.ID, &sc.Name, &src, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return schema.Scenario{}, ErrNotFound
	}
	if err != nil {
		return schema.Scenario{}, fmt.Errorf("get scenario: %w", err)
	}
	if err := json.Unmarshal([]byte(src), &sc.Source); err != nil {
		return schema.Scenario{}, fmt.Errorf("unmarshal source: %w", err)
	}
	if sc.CreatedAt, err = time.Parse(timeLayout, created); err != nil {
		return schema.Scenario{}, fmt.Errorf("parse created_at: %w", err)
	}
	return sc, nil
}

// ListScenarios returns all scenarios ordered by id ascending.
func (s *Store) ListScenarios(ctx context.Context) ([]schema.Scenario, error) {
	rows, err := s.stmtListScenario.QueryContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("list scenarios: %w", err)
	}
	defer rows.Close()

	var out []schema.Scenario
	for rows.Next() {
		var (
			sc      schema.Scenario
			src     string
			created string
		)
		if err := rows.Scan(&sc.ID, &sc.Name, &src, &created); err != nil {
			return nil, fmt.Errorf("scan scenario: %w", err)
		}
		if err := json.Unmarshal([]byte(src), &sc.Source); err != nil {
			return nil, fmt.Errorf("unmarshal source: %w", err)
		}
		if sc.CreatedAt, err = time.Parse(timeLayout, created); err != nil {
			return nil, fmt.Errorf("parse created_at: %w", err)
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

// CreateRun inserts a pending run for scenarioID. Foreign-key enforcement means
// an unknown scenarioID returns an error rather than a dangling row.
func (s *Store) CreateRun(ctx context.Context, scenarioID int64) (schema.Run, error) {
	now := time.Now().UTC()
	res, err := s.stmtInsRun.ExecContext(ctx, scenarioID, string(schema.StatusPending), now.Format(timeLayout))
	if err != nil {
		return schema.Run{}, fmt.Errorf("insert run: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return schema.Run{}, fmt.Errorf("last insert id: %w", err)
	}
	return schema.Run{
		ID:         id,
		ScenarioID: scenarioID,
		Status:     schema.StatusPending,
		StartedAt:  now,
	}, nil
}

// StartRun marks a run as running and stamps its start time.
func (s *Store) StartRun(ctx context.Context, id int64) error {
	_, err := s.stmtStartRun.ExecContext(ctx, string(schema.StatusRunning), time.Now().UTC().Format(timeLayout), id)
	if err != nil {
		return fmt.Errorf("start run: %w", err)
	}
	return nil
}

// FinishRun records the terminal status, finish time, and parsed summary of a
// run. summary may be nil when the run failed before producing output.
func (s *Store) FinishRun(ctx context.Context, id int64, status schema.RunStatus, summary *schema.Result) error {
	var summaryJSON sql.NullString
	if summary != nil {
		b, err := json.Marshal(summary)
		if err != nil {
			return fmt.Errorf("marshal summary: %w", err)
		}
		summaryJSON = sql.NullString{String: string(b), Valid: true}
	}
	_, err := s.stmtFinishRun.ExecContext(ctx, string(status), time.Now().UTC().Format(timeLayout), summaryJSON, id)
	if err != nil {
		return fmt.Errorf("finish run: %w", err)
	}
	return nil
}

// GetRun returns the run with the given id, or ErrNotFound.
func (s *Store) GetRun(ctx context.Context, id int64) (schema.Run, error) {
	var (
		run      schema.Run
		status   string
		started  string
		finished sql.NullString
		summary  sql.NullString
		artifact string
	)
	err := s.stmtGetRun.QueryRowContext(ctx, id).Scan(&run.ID, &run.ScenarioID, &status, &started, &finished, &summary, &artifact)
	if errors.Is(err, sql.ErrNoRows) {
		return schema.Run{}, ErrNotFound
	}
	if err != nil {
		return schema.Run{}, fmt.Errorf("get run: %w", err)
	}
	run.Status = schema.RunStatus(status)
	if run.StartedAt, err = time.Parse(timeLayout, started); err != nil {
		return schema.Run{}, fmt.Errorf("parse started_at: %w", err)
	}
	if finished.Valid {
		t, err := time.Parse(timeLayout, finished.String)
		if err != nil {
			return schema.Run{}, fmt.Errorf("parse finished_at: %w", err)
		}
		run.FinishedAt = &t
	}
	if summary.Valid {
		var r schema.Result
		if err := json.Unmarshal([]byte(summary.String), &r); err != nil {
			return schema.Run{}, fmt.Errorf("unmarshal summary: %w", err)
		}
		run.Summary = &r
	}
	run.ArtifactPath = artifact
	return run, nil
}

// SetRunArtifact records the storage locator for a run's result artifact. It is
// a separate write from FinishRun because the artifact is persisted only after
// the terminal status is recorded, and a failure to write it must not roll back
// the run's outcome.
func (s *Store) SetRunArtifact(ctx context.Context, id int64, path string) error {
	if _, err := s.stmtSetArtifact.ExecContext(ctx, path, id); err != nil {
		return fmt.Errorf("set run artifact: %w", err)
	}
	return nil
}
