package logs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type PostgresSink struct {
	db *sql.DB
}

var _ LogSink = (*PostgresSink)(nil)
var _ LogReader = (*PostgresSink)(nil)
var _ StepLogChunkAppender = (*PostgresSink)(nil)
var _ WorkspacePrepareDiagnosticAppender = (*PostgresSink)(nil)
var _ StepLogChunkReader = (*PostgresSink)(nil)
var _ StepLogChunkTailReader = (*PostgresSink)(nil)

func NewPostgresSink(db *sql.DB) *PostgresSink {
	return &PostgresSink{db: db}
}

func (s *PostgresSink) WriteStepLog(_ context.Context, _ string, _ string, _ string) error {
	// Legacy line-based writes are intentionally ignored for postgres sink.
	return nil
}

func (s *PostgresSink) AppendStepLogChunk(ctx context.Context, chunk StepLogChunk) (StepLogChunk, error) {
	if strings.TrimSpace(chunk.BuildID) == "" {
		return StepLogChunk{}, errors.New("build_id is required")
	}
	if chunk.StepIndex < 0 {
		return StepLogChunk{}, errors.New("step_index must be >= 0")
	}
	if strings.TrimSpace(chunk.ChunkText) == "" {
		return StepLogChunk{}, errors.New("chunk_text is required")
	}
	if chunk.Stream == "" {
		chunk.Stream = StepLogStreamSystem
	}
	if chunk.CreatedAt.IsZero() {
		chunk.CreatedAt = time.Now().UTC()
	}

	const query = `
		WITH target_step AS (
			SELECT id, name
			FROM build_steps
			WHERE build_id = $1 AND step_index = $2
		)
		INSERT INTO build_step_logs (build_id, step_id, step_index, step_name, stream, chunk_text, created_at)
		SELECT $1, target_step.id, $2, COALESCE($3, target_step.name), $4, $5, $6
		FROM target_step
		RETURNING sequence_no, build_id, step_id, step_index, step_name, stream, chunk_text, created_at
	`

	var persisted StepLogChunk
	if err := s.db.QueryRowContext(
		ctx,
		query,
		chunk.BuildID,
		chunk.StepIndex,
		nullIfEmpty(chunk.StepName),
		string(chunk.Stream),
		chunk.ChunkText,
		chunk.CreatedAt,
	).Scan(
		&persisted.SequenceNo,
		&persisted.BuildID,
		&persisted.StepID,
		&persisted.StepIndex,
		&persisted.StepName,
		&persisted.Stream,
		&persisted.ChunkText,
		&persisted.CreatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return StepLogChunk{}, fmt.Errorf("step not found for build_id=%s step_index=%d", chunk.BuildID, chunk.StepIndex)
		}
		return StepLogChunk{}, err
	}

	return persisted, nil
}

func (s *PostgresSink) AppendWorkspacePrepareDiagnostic(ctx context.Context, jobID, claimToken, summary string, createdAt time.Time) error {
	return s.appendExecutionDiagnostic(ctx, jobID, claimToken, "workspace-prepare", summary, createdAt)
}

func (s *PostgresSink) AppendExecutionDiagnostic(ctx context.Context, jobID, claimToken, summary string, createdAt time.Time) error {
	return s.appendExecutionDiagnostic(ctx, jobID, claimToken, "execution-diagnostic", summary, createdAt)
}

func (s *PostgresSink) appendExecutionDiagnostic(ctx context.Context, jobID, claimToken, label, summary string, createdAt time.Time) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var buildID string
	lockErr := tx.QueryRowContext(ctx, `
		SELECT builds.id FROM builds JOIN build_jobs ON build_jobs.build_id = builds.id
		WHERE build_jobs.id = $1 FOR NO KEY UPDATE OF builds`, jobID).Scan(&buildID)
	if errors.Is(lockErr, sql.ErrNoRows) {
		return nil
	}
	if lockErr != nil {
		return lockErr
	}
	_, insertErr := tx.ExecContext(ctx, `
		WITH target_job AS (
			SELECT step_id, step_index,
				$6::text || ' [job=' || id::text || ' attempt=' || attempt_number::text || '] ' AS prefix
			FROM build_jobs
			WHERE id = $1 AND build_id = $2 AND status = 'running'
			  AND claim_token = $3 AND claim_expires_at > clock_timestamp()
			FOR NO KEY UPDATE
		)
		INSERT INTO build_step_logs (build_id, step_id, step_index, step_name, stream, chunk_text, created_at)
		SELECT $2, build_steps.id, target_job.step_index, build_steps.name, 'system', target_job.prefix || $4, $5
		FROM target_job JOIN build_steps ON build_steps.id = target_job.step_id
		WHERE NOT EXISTS (
			SELECT 1 FROM build_step_logs
			WHERE build_id = $2 AND step_index = target_job.step_index AND step_id = target_job.step_id
			  AND stream = 'system' AND starts_with(chunk_text, target_job.prefix)
			)`, jobID, buildID, claimToken, summary, createdAt, label)
	if insertErr != nil {
		return insertErr
	}
	return tx.Commit()
}

func (s *PostgresSink) ListStepLogChunks(ctx context.Context, buildID string, stepIndex int, afterSequence int64, limit int) (chunks []StepLogChunk, err error) {
	if strings.TrimSpace(buildID) == "" {
		return nil, errors.New("build_id is required")
	}
	if stepIndex < 0 {
		return nil, errors.New("step_index must be >= 0")
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 2000 {
		limit = 2000
	}

	const query = `
		SELECT sequence_no, build_id, step_id, step_index, step_name, stream, chunk_text, created_at
		FROM build_step_logs
		WHERE build_id = $1
		  AND step_index = $2
		  AND sequence_no > $3
		ORDER BY sequence_no ASC
		LIMIT $4
	`

	rows, err := s.db.QueryContext(ctx, query, buildID, stepIndex, afterSequence, limit)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	chunks = make([]StepLogChunk, 0)
	for rows.Next() {
		var chunk StepLogChunk
		if scanErr := rows.Scan(
			&chunk.SequenceNo,
			&chunk.BuildID,
			&chunk.StepID,
			&chunk.StepIndex,
			&chunk.StepName,
			&chunk.Stream,
			&chunk.ChunkText,
			&chunk.CreatedAt,
		); scanErr != nil {
			return nil, scanErr
		}
		chunks = append(chunks, chunk)
	}

	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, rowsErr
	}

	return chunks, nil
}

func (s *PostgresSink) ListStepLogChunksTail(ctx context.Context, buildID string, stepIndex *int, limit int) (chunks []StepLogChunk, truncated bool, err error) {
	if strings.TrimSpace(buildID) == "" {
		return nil, false, errors.New("build_id is required")
	}
	if stepIndex != nil && *stepIndex < 0 {
		return nil, false, errors.New("step_index must be >= 0")
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 5000 {
		limit = 5000
	}

	query := `
		SELECT sequence_no, build_id, step_id, step_index, step_name, stream, chunk_text, created_at
		FROM build_step_logs
		WHERE build_id = $1`
	args := []any{buildID}
	argIndex := 2
	if stepIndex != nil {
		query += fmt.Sprintf("\n\t\t  AND step_index = $%d", argIndex)
		args = append(args, *stepIndex)
		argIndex++
	}
	query += fmt.Sprintf("\n\t\tORDER BY sequence_no DESC\n\t\tLIMIT $%d", argIndex)
	args = append(args, limit+1)

	rows, queryErr := s.db.QueryContext(ctx, query, args...)
	if queryErr != nil {
		return nil, false, queryErr
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	chunks = make([]StepLogChunk, 0)
	for rows.Next() {
		var chunk StepLogChunk
		if scanErr := rows.Scan(
			&chunk.SequenceNo,
			&chunk.BuildID,
			&chunk.StepID,
			&chunk.StepIndex,
			&chunk.StepName,
			&chunk.Stream,
			&chunk.ChunkText,
			&chunk.CreatedAt,
		); scanErr != nil {
			return nil, false, scanErr
		}
		chunks = append(chunks, chunk)
	}

	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, false, rowsErr
	}
	if len(chunks) > limit {
		truncated = true
		chunks = chunks[:limit]
	}
	for left, right := 0, len(chunks)-1; left < right; left, right = left+1, right-1 {
		chunks[left], chunks[right] = chunks[right], chunks[left]
	}

	return chunks, truncated, nil
}

func (s *PostgresSink) GetBuildLogs(ctx context.Context, buildID string) (out []BuildLogLine, err error) {
	const query = `
		SELECT step_name, created_at, chunk_text
		FROM build_step_logs
		WHERE build_id = $1
		ORDER BY created_at ASC, id ASC
	`

	rows, err := s.db.QueryContext(ctx, query, buildID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	out = make([]BuildLogLine, 0)
	for rows.Next() {
		var line BuildLogLine
		if scanErr := rows.Scan(&line.StepName, &line.Timestamp, &line.Message); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, line)
	}

	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, rowsErr
	}

	return out, nil
}

func nullIfEmpty(value string) any {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	return trimmed
}
