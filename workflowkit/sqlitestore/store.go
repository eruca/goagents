package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/eruca/goagents/workflowkit"
	_ "modernc.org/sqlite"
)

type Store struct {
	db *sql.DB
}

type runQueryExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

const SchemaVersion = 4

// runColumns is the column list every query reads and writes, in scanRun order.
// Step records live in workflow_step_records, one row each, so a save writes
// only the records that changed instead of re-encoding the whole history.
const runColumns = `id, status, input_ref, output_ref, agent_run_id, audit_ref, error,
	approval_ref, waiting_reason, current_step, completed_steps_json,
	step_attempts_json, step_retries, next_attempt_at, metadata_json,
	lease_owner, lease_until, created_at, updated_at`

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	store := &Store{db: db}
	if err := store.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

// dsn sets per-connection options: wait on locks held by other processes
// instead of failing, and take the write lock when a transaction begins so
// read-then-write transactions cannot deadlock on lock upgrade.
func dsn(path string) string {
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator + "_pragma=busy_timeout(5000)&_txlock=immediate"
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) Save(ctx context.Context, run workflowkit.WorkflowRun) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveRun(ctx, tx, run); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Create(ctx context.Context, run workflowkit.WorkflowRun) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_runs WHERE id = ?)`, run.ID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return workflowkit.ErrRunExists
	}
	if err := saveRun(ctx, tx, run); err != nil {
		return err
	}
	return tx.Commit()
}

func saveRun(ctx context.Context, db runQueryExecer, run workflowkit.WorkflowRun) error {
	if run.CreatedAt.IsZero() {
		run.CreatedAt = time.Now()
	}
	run.UpdatedAt = time.Now()
	row, err := encodeRun(run)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `
INSERT INTO workflow_runs (`+runColumns+`)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	status=excluded.status,
	input_ref=excluded.input_ref,
	output_ref=excluded.output_ref,
	agent_run_id=excluded.agent_run_id,
	audit_ref=excluded.audit_ref,
	error=excluded.error,
	approval_ref=excluded.approval_ref,
	waiting_reason=excluded.waiting_reason,
	current_step=excluded.current_step,
	completed_steps_json=excluded.completed_steps_json,
	step_attempts_json=excluded.step_attempts_json,
	step_retries=excluded.step_retries,
	next_attempt_at=excluded.next_attempt_at,
	metadata_json=excluded.metadata_json,
	lease_owner=excluded.lease_owner,
	lease_until=excluded.lease_until,
	created_at=excluded.created_at,
	updated_at=MAX(workflow_runs.updated_at + 1, excluded.updated_at)
`, row.ID, row.Status, row.InputRef, row.OutputRef, row.AgentRunID, row.AuditRef, row.Error,
		row.ApprovalRef, row.WaitingReason, row.CurrentStep, row.CompletedStepsJSON,
		row.StepAttemptsJSON, row.StepRetries, dbTime(row.NextAttemptAt), row.MetadataJSON,
		row.LeaseOwner, dbTime(row.LeaseUntil), dbTime(row.CreatedAt), dbTime(row.UpdatedAt))
	if err != nil {
		return err
	}
	return saveStepRecords(ctx, db, run.ID, run.StepRecords)
}

// saveStepRecords writes the records that differ from the stored ones and
// drops stored records past the end. Executors only append records, so a save
// usually inserts one row however long the history is.
func saveStepRecords(ctx context.Context, db runQueryExecer, runID string, records []workflowkit.StepRecord) error {
	rows, err := db.QueryContext(ctx, `SELECT record_json FROM workflow_step_records WHERE run_id = ? ORDER BY seq`, runID)
	if err != nil {
		return err
	}
	var stored []string
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			_ = rows.Close()
			return err
		}
		stored = append(stored, data)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for seq, record := range records {
		data, err := marshalJSON(record)
		if err != nil {
			return err
		}
		if seq < len(stored) && stored[seq] == data {
			continue
		}
		if _, err := db.ExecContext(ctx, `
INSERT INTO workflow_step_records (run_id, seq, record_json) VALUES (?, ?, ?)
ON CONFLICT(run_id, seq) DO UPDATE SET record_json=excluded.record_json
`, runID, seq, data); err != nil {
			return err
		}
	}
	if len(stored) > len(records) {
		if _, err := db.ExecContext(ctx, `DELETE FROM workflow_step_records WHERE run_id = ? AND seq >= ?`, runID, len(records)); err != nil {
			return err
		}
	}
	return nil
}

func loadStepRecords(ctx context.Context, db runQueryExecer, run *workflowkit.WorkflowRun) error {
	rows, err := db.QueryContext(ctx, `SELECT record_json FROM workflow_step_records WHERE run_id = ? ORDER BY seq`, run.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var records []workflowkit.StepRecord
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return err
		}
		var record workflowkit.StepRecord
		if err := unmarshalJSON(data, &record); err != nil {
			return err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	run.StepRecords = records
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRun(scanner rowScanner) (workflowkit.WorkflowRun, error) {
	row := runRow{}
	if err := scanner.Scan(&row.ID, &row.Status, &row.InputRef, &row.OutputRef, &row.AgentRunID, &row.AuditRef, &row.Error,
		&row.ApprovalRef, &row.WaitingReason, &row.CurrentStep, &row.CompletedStepsJSON,
		&row.StepAttemptsJSON, &row.StepRetries, scanTime(&row.NextAttemptAt), &row.MetadataJSON,
		&row.LeaseOwner, scanTime(&row.LeaseUntil), scanTime(&row.CreatedAt), scanTime(&row.UpdatedAt)); err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	return decodeRun(row)
}

func (s *Store) Get(ctx context.Context, id string) (workflowkit.WorkflowRun, error) {
	return getRun(ctx, s.db, id)
}

func getRun(ctx context.Context, db runQueryExecer, id string) (workflowkit.WorkflowRun, error) {
	run, err := scanRun(db.QueryRowContext(ctx, `SELECT `+runColumns+` FROM workflow_runs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return workflowkit.WorkflowRun{}, workflowkit.ErrRunNotFound
	}
	if err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	if err := loadStepRecords(ctx, db, &run); err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	return run, nil
}

func (s *Store) Update(ctx context.Context, id string, mutate func(workflowkit.WorkflowRun) (workflowkit.WorkflowRun, error)) (workflowkit.WorkflowRun, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	defer tx.Rollback()

	current, err := getRun(ctx, tx, id)
	if err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	updated, err := mutate(current)
	if err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	if updated.ID != id {
		return workflowkit.WorkflowRun{}, workflowkit.ErrRunIDChanged
	}
	if updated.CreatedAt.IsZero() {
		updated.CreatedAt = current.CreatedAt
	}
	if err := saveRun(ctx, tx, updated); err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	persisted, err := getRun(ctx, tx, updated.ID)
	if err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	if err := tx.Commit(); err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	return persisted, nil
}

func (s *Store) ListWorkflows(ctx context.Context, query workflowkit.WorkflowQuery) ([]workflowkit.WorkflowRun, error) {
	if query.Status != "" && !query.Status.IsValid() {
		return nil, fmt.Errorf("invalid workflow status: %s", query.Status)
	}
	if !query.Order.IsValid() {
		return nil, fmt.Errorf("invalid workflow order: %s", query.Order)
	}
	order := "ASC"
	if query.Order == workflowkit.WorkflowOrderDesc {
		order = "DESC"
	}

	where, args := "", []any{}
	if query.Status != "" {
		where, args = "WHERE status = ?", append(args, string(query.Status))
	}
	statement := fmt.Sprintf(`SELECT `+runColumns+` FROM workflow_runs %s ORDER BY created_at %s, id %s`, where, order, order)
	if query.Limit > 0 && len(query.MetadataEquals) == 0 {
		statement += " LIMIT ?"
		args = append(args, query.Limit)
	}
	rows, err := s.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	runs := []workflowkit.WorkflowRun{}
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		if !workflowMetadataMatches(run, query.MetadataEquals) {
			continue
		}
		runs = append(runs, run)
		if query.Limit > 0 && len(runs) >= query.Limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The store holds one connection, so records load after rows is closed.
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := loadListedStepRecords(ctx, s.db, runs); err != nil {
		return nil, err
	}
	return runs, nil
}

func loadListedStepRecords(ctx context.Context, db runQueryExecer, runs []workflowkit.WorkflowRun) error {
	if len(runs) == 0 {
		return nil
	}
	ids := make([]string, len(runs))
	byID := make(map[string]*workflowkit.WorkflowRun, len(runs))
	for i := range runs {
		ids[i] = runs[i].ID
		byID[ids[i]] = &runs[i]
	}
	// One JSON array keeps even an unlimited list below SQLite's bind limit.
	keys, err := marshalJSON(ids)
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, `SELECT run_id, record_json FROM workflow_step_records
WHERE run_id IN (SELECT value FROM json_each(?)) ORDER BY run_id, seq`, keys)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			return err
		}
		var record workflowkit.StepRecord
		if err := unmarshalJSON(data, &record); err != nil {
			return fmt.Errorf("workflow run %s: %w", id, err)
		}
		run := byID[id]
		run.StepRecords = append(run.StepRecords, record)
	}
	return rows.Err()
}

func workflowMetadataMatches(run workflowkit.WorkflowRun, equals map[string]string) bool {
	for key, want := range equals {
		got, ok := run.Metadata[key]
		if !ok {
			return false
		}
		if workflowkit.MetadataValueString(got) != want {
			return false
		}
	}
	return true
}

func (s *Store) ClaimRunnable(ctx context.Context, workerID string, lease time.Duration) (workflowkit.WorkflowRun, error) {
	if workerID == "" {
		return workflowkit.WorkflowRun{}, fmt.Errorf("worker id is required")
	}
	if lease <= 0 {
		return workflowkit.WorkflowRun{}, fmt.Errorf("lease must be greater than zero")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	defer tx.Rollback()

	now := time.Now().UTC()
	leaseUntil := now.Add(lease)
	var id string
	err = tx.QueryRowContext(ctx, `
SELECT id
FROM workflow_runs
WHERE status = ?
  AND next_attempt_at <= ?
  AND (lease_owner = '' OR lease_until <= ?)
ORDER BY created_at ASC, id ASC
LIMIT 1
`, string(workflowkit.StatusPending), dbTime(now), dbTime(now)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return workflowkit.WorkflowRun{}, workflowkit.ErrNoRunnableWorkflow
	}
	if err != nil {
		return workflowkit.WorkflowRun{}, err
	}

	result, err := tx.ExecContext(ctx, `
UPDATE workflow_runs
SET lease_owner = ?, lease_until = ?, updated_at = MAX(updated_at + 1, ?)
WHERE id = ?
  AND status = ?
  AND (lease_owner = '' OR lease_until <= ?)
`, workerID, dbTime(leaseUntil), dbTime(now), id, string(workflowkit.StatusPending), dbTime(now))
	if err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	if affected == 0 {
		return workflowkit.WorkflowRun{}, workflowkit.ErrNoRunnableWorkflow
	}
	// Return the exact revision acquired by this claim, even if another
	// worker can reclaim it immediately after the transaction commits.
	claimed, err := getRun(ctx, tx, id)
	if err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	if err := tx.Commit(); err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	return claimed, nil
}

func (s *Store) ExtendLease(ctx context.Context, id string, workerID string, lease time.Duration) (workflowkit.WorkflowRun, error) {
	if id == "" {
		return workflowkit.WorkflowRun{}, fmt.Errorf("workflow id is required")
	}
	if workerID == "" {
		return workflowkit.WorkflowRun{}, fmt.Errorf("worker id is required")
	}
	if lease <= 0 {
		return workflowkit.WorkflowRun{}, fmt.Errorf("lease must be greater than zero")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	defer tx.Rollback()

	// The lease may expire while waiting for a connection or the row lock.
	// Check it against the store clock only once we own the lock.
	run, err := getRun(ctx, tx, id)
	if err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	current := time.Now().UTC()
	if run.LeaseOwner != workerID || !run.LeaseUntil.After(current) {
		return workflowkit.WorkflowRun{}, workflowkit.ErrWorkflowLeaseNotOwned
	}
	run.LeaseUntil = current.Add(lease)
	if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET lease_until = ? WHERE id = ?`, dbTime(run.LeaseUntil), id); err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	if err := tx.Commit(); err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	return run, nil
}

func (s *Store) ReleaseLease(ctx context.Context, id string, workerID string) (workflowkit.WorkflowRun, error) {
	if id == "" {
		return workflowkit.WorkflowRun{}, fmt.Errorf("workflow id is required")
	}
	if workerID == "" {
		return workflowkit.WorkflowRun{}, fmt.Errorf("worker id is required")
	}
	now := time.Now().UTC()
	// A run still running keeps its owner and expires now, so recovery fails it.
	result, err := s.db.ExecContext(ctx, `
UPDATE workflow_runs
SET lease_owner = CASE WHEN status = ? THEN lease_owner ELSE '' END,
    lease_until = CASE WHEN status = ? THEN ? ELSE 0 END,
    updated_at = MAX(updated_at + 1, ?)
WHERE id = ?
  AND lease_owner = ?
`, string(workflowkit.StatusRunning), string(workflowkit.StatusRunning), dbTime(now), dbTime(now), id, workerID)
	if err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	if affected == 0 {
		if _, err := s.Get(ctx, id); err != nil {
			return workflowkit.WorkflowRun{}, err
		}
		return workflowkit.WorkflowRun{}, workflowkit.ErrWorkflowLeaseNotOwned
	}
	return s.Get(ctx, id)
}

func (s *Store) FailExpiredRunning(ctx context.Context, reason string) ([]workflowkit.WorkflowRun, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	now := time.Now().UTC()
	rows, err := tx.QueryContext(ctx, `
SELECT id
FROM workflow_runs
WHERE status = ?
  AND lease_owner != ''
  AND lease_until <= ?
ORDER BY id ASC
`, string(workflowkit.StatusRunning), dbTime(now))
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	failed := make([]workflowkit.WorkflowRun, 0, len(ids))
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `
UPDATE workflow_runs
SET status = ?, error = ?, step_retries = 0, next_attempt_at = 0, lease_owner = '', lease_until = 0, updated_at = MAX(updated_at + 1, ?)
WHERE id = ?
`, string(workflowkit.StatusFailed), reason, dbTime(now), id); err != nil {
			return nil, err
		}
		run, err := getRun(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		failed = append(failed, run)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return failed, nil
}

func (s *Store) migrate(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS workflowkit_schema (
	id TEXT PRIMARY KEY,
	version INTEGER NOT NULL,
	updated_at TIMESTAMP NOT NULL
);

INSERT INTO workflowkit_schema (id, version, updated_at)
VALUES ('sqlitestore', ?, CURRENT_TIMESTAMP)
ON CONFLICT(id) DO UPDATE SET
	version=excluded.version,
	updated_at=excluded.updated_at;

CREATE TABLE IF NOT EXISTS workflow_runs (
	id TEXT PRIMARY KEY,
	status TEXT NOT NULL,
	input_ref TEXT NOT NULL DEFAULT '',
	output_ref TEXT NOT NULL DEFAULT '',
	agent_run_id TEXT NOT NULL DEFAULT '',
	audit_ref TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	approval_ref TEXT NOT NULL DEFAULT '',
	waiting_reason TEXT NOT NULL DEFAULT '',
	current_step TEXT NOT NULL DEFAULT '',
	completed_steps_json TEXT NOT NULL DEFAULT '[]',
	step_attempts_json TEXT NOT NULL DEFAULT '{}',
	step_records_json TEXT NOT NULL DEFAULT '[]',
	metadata_json TEXT NOT NULL DEFAULT '{}',
	step_retries INTEGER NOT NULL DEFAULT 0,
	next_attempt_at INTEGER NOT NULL DEFAULT 0,
	lease_owner TEXT NOT NULL DEFAULT '',
	lease_until INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
)`, SchemaVersion)
	if err != nil {
		return err
	}
	for _, column := range []struct{ name, definition string }{
		{"lease_owner", "TEXT NOT NULL DEFAULT ''"},
		{"lease_until", "INTEGER NOT NULL DEFAULT 0"},
		{"step_retries", "INTEGER NOT NULL DEFAULT 0"},
		{"next_attempt_at", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if err := s.addColumnIfMissing(ctx, column.name, column.definition); err != nil {
			return err
		}
	}
	if err := convertTextTimes(ctx, s.db, "workflow_runs", "lease_until", "created_at", "updated_at"); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS workflow_step_records (
	run_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	record_json TEXT NOT NULL,
	PRIMARY KEY (run_id, seq)
) WITHOUT ROWID`); err != nil {
		return err
	}
	if err := s.moveInlineStepRecords(ctx); err != nil {
		return err
	}
	// The worker claims the oldest pending run on every poll.
	_, err = s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS workflow_runs_status_created ON workflow_runs (status, created_at, id)`)
	return err
}

// moveInlineStepRecords moves step records that schema version 3 and earlier
// kept as one JSON array in workflow_runs.step_records_json into
// workflow_step_records. The column stays, always '[]', so older binaries
// still read the table.
func (s *Store) moveInlineStepRecords(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `SELECT id, step_records_json FROM workflow_runs WHERE step_records_json NOT IN ('', '[]', 'null')`)
	if err != nil {
		return err
	}
	inline := map[string][]workflowkit.StepRecord{}
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			_ = rows.Close()
			return err
		}
		var records []workflowkit.StepRecord
		if err := unmarshalJSON(data, &records); err != nil {
			_ = rows.Close()
			return fmt.Errorf("workflow run %s: %w", id, err)
		}
		inline[id] = records
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, records := range inline {
		if err := saveStepRecords(ctx, tx, id, records); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET step_records_json = '[]' WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) addColumnIfMissing(ctx context.Context, name string, definition string) error {
	rows, err := s.db.QueryContext(ctx, `PRAGMA table_info(workflow_runs)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var columnName string
		var columnType string
		var notNull int
		var defaultValue any
		var pk int
		if err := rows.Scan(&cid, &columnName, &columnType, &notNull, &defaultValue, &pk); err != nil {
			return err
		}
		if columnName == name {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE workflow_runs ADD COLUMN %s %s`, name, definition))
	return err
}

type runRow struct {
	ID                 string
	Status             string
	InputRef           string
	OutputRef          string
	AgentRunID         string
	AuditRef           string
	Error              string
	ApprovalRef        string
	WaitingReason      string
	CurrentStep        string
	CompletedStepsJSON string
	StepAttemptsJSON   string
	StepRetries        int
	NextAttemptAt      time.Time
	MetadataJSON       string
	LeaseOwner         string
	LeaseUntil         time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

func encodeRun(run workflowkit.WorkflowRun) (runRow, error) {
	completedSteps, err := marshalJSON(run.CompletedSteps)
	if err != nil {
		return runRow{}, err
	}
	stepAttempts, err := marshalJSON(run.StepAttempts)
	if err != nil {
		return runRow{}, err
	}
	metadata, err := marshalJSON(run.Metadata)
	if err != nil {
		return runRow{}, err
	}
	return runRow{
		ID:                 run.ID,
		Status:             string(run.Status),
		InputRef:           run.InputRef,
		OutputRef:          run.OutputRef,
		AgentRunID:         run.AgentRunID,
		AuditRef:           run.AuditRef,
		Error:              run.Error,
		ApprovalRef:        run.ApprovalRef,
		WaitingReason:      run.WaitingReason,
		CurrentStep:        run.CurrentStep,
		CompletedStepsJSON: completedSteps,
		StepAttemptsJSON:   stepAttempts,
		StepRetries:        run.StepRetries,
		NextAttemptAt:      run.NextAttemptAt,
		MetadataJSON:       metadata,
		LeaseOwner:         run.LeaseOwner,
		LeaseUntil:         run.LeaseUntil,
		CreatedAt:          run.CreatedAt,
		UpdatedAt:          run.UpdatedAt,
	}, nil
}

func decodeRun(row runRow) (workflowkit.WorkflowRun, error) {
	var completedSteps []string
	if err := unmarshalJSON(row.CompletedStepsJSON, &completedSteps); err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	var stepAttempts map[string]int
	if err := unmarshalJSON(row.StepAttemptsJSON, &stepAttempts); err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	var metadata map[string]any
	if err := unmarshalJSON(row.MetadataJSON, &metadata); err != nil {
		return workflowkit.WorkflowRun{}, err
	}
	return workflowkit.WorkflowRun{
		ID:             row.ID,
		Status:         workflowkit.Status(row.Status),
		InputRef:       row.InputRef,
		OutputRef:      row.OutputRef,
		AgentRunID:     row.AgentRunID,
		AuditRef:       row.AuditRef,
		Error:          row.Error,
		ApprovalRef:    row.ApprovalRef,
		WaitingReason:  row.WaitingReason,
		CurrentStep:    row.CurrentStep,
		CompletedSteps: completedSteps,
		StepAttempts:   stepAttempts,
		StepRetries:    row.StepRetries,
		NextAttemptAt:  row.NextAttemptAt,
		Metadata:       metadata,
		LeaseOwner:     row.LeaseOwner,
		LeaseUntil:     row.LeaseUntil,
		CreatedAt:      row.CreatedAt,
		UpdatedAt:      row.UpdatedAt,
	}, nil
}

func marshalJSON(v any) (string, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("marshal workflow run field: %w", err)
	}
	return string(data), nil
}

func unmarshalJSON[T any](data string, out *T) error {
	if data == "" {
		data = "null"
	}
	if err := json.Unmarshal([]byte(data), out); err != nil {
		return fmt.Errorf("unmarshal workflow run field: %w", err)
	}
	return nil
}
