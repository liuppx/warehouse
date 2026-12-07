package repository

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/yeying-community/warehouse/internal/domain/replication"
)

const defaultReplicationPendingLimit = 100

// ReplicationOutboxRepository stores durable replication events.
type ReplicationOutboxRepository interface {
	Append(ctx context.Context, event *replication.OutboxEvent) error
	AppendBatch(ctx context.Context, events []*replication.OutboxEvent) error
	ListPending(ctx context.Context, sourceNodeID, targetNodeID string, assignmentGeneration *int64, limit int) ([]*replication.OutboxEvent, error)
	MarkDispatched(ctx context.Context, id int64, dispatchedAt time.Time) error
	MarkFailed(ctx context.Context, id int64, lastError string, nextRetryAt time.Time) error
	GetStatusSummary(ctx context.Context, sourceNodeID, targetNodeID string, assignmentGeneration *int64) (*replication.OutboxStatus, error)
	GetNextOutboxID(ctx context.Context, sourceNodeID, targetNodeID string, generation, afterID int64) (int64, error)
	ListRetainedFileVersions(ctx context.Context, sourceNodeID string) (map[string]struct{}, error)
}

// ReplicationOffsetRepository stores apply progress for a source->target pair.
type ReplicationOffsetRepository interface {
	Upsert(ctx context.Context, offset *replication.Offset) error
	Get(ctx context.Context, sourceNodeID, targetNodeID string) (*replication.Offset, error)
}

// ReplicationReconcileRepository stores historical reconcile jobs and pending items.
type ReplicationReconcileRepository interface {
	CreateJob(ctx context.Context, job *replication.ReconcileJob) error
	ReplaceItems(ctx context.Context, jobID int64, items []*replication.ReconcileItem) error
	UpdateJobResult(ctx context.Context, jobID int64, status string, scannedItems, pendingItems int64, completedAt *time.Time, lastError *string) error
	GetLatestJob(ctx context.Context, sourceNodeID, targetNodeID string) (*replication.ReconcileJob, error)
	GetLatestUnfinishedJob(ctx context.Context, sourceNodeID, targetNodeID string, assignmentGeneration *int64) (*replication.ReconcileJob, error)
	ListPendingItems(ctx context.Context, jobID int64, limit int) ([]*replication.ReconcileItem, error)
	UpdateItemsState(ctx context.Context, itemIDs []int64, state string) error
	CountPendingItems(ctx context.Context, jobID int64) (int64, error)
	PreviewHistoryCleanup(ctx context.Context, itemCutoff, jobCutoff, outboxCutoff time.Time) (*replication.LifecycleCleanupResult, error)
	CleanupHistory(ctx context.Context, itemCutoff, jobCutoff, outboxCutoff time.Time) (*replication.LifecycleCleanupResult, error)
}

// ReplicationLifecycleRepository removes replication history without touching current generations.
type ReplicationLifecycleRepository interface {
	PreviewHistoryCleanup(ctx context.Context, itemCutoff, jobCutoff, outboxCutoff time.Time) (*replication.LifecycleCleanupResult, error)
	CleanupHistory(ctx context.Context, itemCutoff, jobCutoff, outboxCutoff time.Time) (*replication.LifecycleCleanupResult, error)
}

// PostgresReplicationOutboxRepository is the PostgreSQL implementation.
type PostgresReplicationOutboxRepository struct {
	db *sql.DB
}

// PostgresReplicationOffsetRepository is the PostgreSQL implementation.
type PostgresReplicationOffsetRepository struct {
	db *sql.DB
}

// PostgresReplicationReconcileRepository is the PostgreSQL implementation.
type PostgresReplicationReconcileRepository struct {
	db *sql.DB
}

// PreviewHistoryCleanup counts expired replication history without modifying it.
func (r *PostgresReplicationReconcileRepository) PreviewHistoryCleanup(ctx context.Context, itemCutoff, jobCutoff, outboxCutoff time.Time) (*replication.LifecycleCleanupResult, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("failed to begin replication lifecycle preview transaction: %w", err)
	}
	defer tx.Rollback()

	result := &replication.LifecycleCleanupResult{}
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM replication_reconcile_items AS item
		JOIN replication_reconcile_jobs AS job ON job.id = item.job_id
		WHERE job.status <> $1
		  AND job.completed_at IS NOT NULL
		  AND job.completed_at < $2
	`, replication.ReconcileJobStatusRunning, itemCutoff).Scan(&result.DeletedReconcileItems); err != nil {
		return nil, fmt.Errorf("failed to preview replication reconcile items cleanup: %w", err)
	}

	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM replication_reconcile_jobs AS job
		WHERE job.status <> $1
		  AND job.completed_at IS NOT NULL
		  AND job.completed_at < $2
		  AND NOT EXISTS (
			SELECT 1 FROM cluster_replication_assignments AS assignment
			WHERE assignment.last_reconcile_job_id = job.id
		  )
		  AND job.id <> (
			SELECT newest.id
			FROM replication_reconcile_jobs AS newest
			WHERE newest.source_node_id = job.source_node_id
			  AND newest.target_node_id = job.target_node_id
			  AND newest.assignment_generation IS NOT DISTINCT FROM job.assignment_generation
			ORDER BY newest.id DESC
			LIMIT 1
		  )
	`, replication.ReconcileJobStatusRunning, jobCutoff).Scan(&result.DeletedReconcileJobs); err != nil {
		return nil, fmt.Errorf("failed to preview replication reconcile jobs cleanup: %w", err)
	}

	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM replication_outbox AS outbox
		WHERE outbox.assignment_generation IS NOT NULL
		  AND outbox.created_at < $1
		  AND NOT EXISTS (
			SELECT 1 FROM cluster_replication_assignments AS assignment
			WHERE assignment.active_node_id = outbox.source_node_id
			  AND assignment.standby_node_id = outbox.target_node_id
			  AND assignment.generation = outbox.assignment_generation
			  AND assignment.state <> 'released'
		  )
	`, outboxCutoff).Scan(&result.DeletedOutboxEvents); err != nil {
		return nil, fmt.Errorf("failed to preview replication outbox cleanup: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit replication lifecycle preview: %w", err)
	}
	return result, nil
}

// CleanupHistory removes expired reconcile detail and obsolete-generation outbox events atomically.
func (r *PostgresReplicationReconcileRepository) CleanupHistory(ctx context.Context, itemCutoff, jobCutoff, outboxCutoff time.Time) (*replication.LifecycleCleanupResult, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to begin replication lifecycle cleanup transaction: %w", err)
	}
	defer tx.Rollback()

	result := &replication.LifecycleCleanupResult{}
	itemResult, err := tx.ExecContext(ctx, `
		DELETE FROM replication_reconcile_items AS item
		USING replication_reconcile_jobs AS job
		WHERE item.job_id = job.id
		  AND job.status <> $1
		  AND job.completed_at IS NOT NULL
		  AND job.completed_at < $2
	`, replication.ReconcileJobStatusRunning, itemCutoff)
	if err != nil {
		return nil, fmt.Errorf("failed to clean replication reconcile items: %w", err)
	}
	result.DeletedReconcileItems, err = itemResult.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("failed to count cleaned replication reconcile items: %w", err)
	}

	jobResult, err := tx.ExecContext(ctx, `
		DELETE FROM replication_reconcile_jobs AS job
		WHERE job.status <> $1
		  AND job.completed_at IS NOT NULL
		  AND job.completed_at < $2
		  AND NOT EXISTS (
			SELECT 1 FROM cluster_replication_assignments AS assignment
			WHERE assignment.last_reconcile_job_id = job.id
		  )
		  AND job.id <> (
			SELECT newest.id
			FROM replication_reconcile_jobs AS newest
			WHERE newest.source_node_id = job.source_node_id
			  AND newest.target_node_id = job.target_node_id
			  AND newest.assignment_generation IS NOT DISTINCT FROM job.assignment_generation
			ORDER BY newest.id DESC
			LIMIT 1
		  )
	`, replication.ReconcileJobStatusRunning, jobCutoff)
	if err != nil {
		return nil, fmt.Errorf("failed to clean replication reconcile jobs: %w", err)
	}
	result.DeletedReconcileJobs, err = jobResult.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("failed to count cleaned replication reconcile jobs: %w", err)
	}

	outboxResult, err := tx.ExecContext(ctx, `
		DELETE FROM replication_outbox AS outbox
		WHERE outbox.assignment_generation IS NOT NULL
		  AND outbox.created_at < $1
		  AND NOT EXISTS (
			SELECT 1 FROM cluster_replication_assignments AS assignment
			WHERE assignment.active_node_id = outbox.source_node_id
			  AND assignment.standby_node_id = outbox.target_node_id
			  AND assignment.generation = outbox.assignment_generation
			  AND assignment.state <> 'released'
		  )
	`, outboxCutoff)
	if err != nil {
		return nil, fmt.Errorf("failed to clean replication outbox history: %w", err)
	}
	result.DeletedOutboxEvents, err = outboxResult.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("failed to count cleaned replication outbox history: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit replication lifecycle cleanup: %w", err)
	}
	return result, nil
}

// NewPostgresReplicationOutboxRepository creates an outbox repository.
func NewPostgresReplicationOutboxRepository(db *sql.DB) *PostgresReplicationOutboxRepository {
	return &PostgresReplicationOutboxRepository{db: db}
}

// NewPostgresReplicationOffsetRepository creates an offset repository.
func NewPostgresReplicationOffsetRepository(db *sql.DB) *PostgresReplicationOffsetRepository {
	return &PostgresReplicationOffsetRepository{db: db}
}

// NewPostgresReplicationReconcileRepository creates a reconcile repository.
func NewPostgresReplicationReconcileRepository(db *sql.DB) *PostgresReplicationReconcileRepository {
	return &PostgresReplicationReconcileRepository{db: db}
}

// Append inserts a new durable replication event.
func (r *PostgresReplicationOutboxRepository) Append(ctx context.Context, event *replication.OutboxEvent) error {
	return r.AppendBatch(ctx, []*replication.OutboxEvent{event})
}

// AppendBatch inserts multiple durable replication events atomically.
func (r *PostgresReplicationOutboxRepository) AppendBatch(ctx context.Context, events []*replication.OutboxEvent) error {
	if len(events) == 0 {
		return nil
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin replication outbox batch transaction: %w", err)
	}
	defer tx.Rollback()

	query := `
		INSERT INTO replication_outbox (
			source_node_id, target_node_id, op, path, from_path, to_path,
			is_dir, content_sha256, file_size, assignment_generation, status, next_retry_at, last_error, file_version_id
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		RETURNING id, status, attempt_count, next_retry_at, created_at, dispatched_at
	`

	for _, event := range events {
		if event == nil {
			return fmt.Errorf("replication outbox event is required")
		}

		status := strings.TrimSpace(event.Status)
		if status == "" {
			status = replication.StatusPending
		}
		if event.NextRetryAt.IsZero() {
			event.NextRetryAt = time.Now()
		}

		var dispatchedAt sql.NullTime
		err := tx.QueryRowContext(ctx, query,
			event.SourceNodeID,
			event.TargetNodeID,
			event.Op,
			event.Path,
			event.FromPath,
			event.ToPath,
			event.IsDir,
			event.ContentSHA256,
			event.FileSize,
			event.AssignmentGeneration,
			status,
			event.NextRetryAt,
			event.LastError,
			event.FileVersionID,
		).Scan(
			&event.ID,
			&event.Status,
			&event.AttemptCount,
			&event.NextRetryAt,
			&event.CreatedAt,
			&dispatchedAt,
		)
		if err != nil {
			return fmt.Errorf("failed to append replication outbox event: %w", err)
		}
		if dispatchedAt.Valid {
			event.DispatchedAt = &dispatchedAt.Time
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit replication outbox batch transaction: %w", err)
	}

	return nil
}

// ListPending lists ready-to-dispatch events ordered by durable sequence id.
func (r *PostgresReplicationOutboxRepository) ListPending(
	ctx context.Context,
	sourceNodeID, targetNodeID string,
	assignmentGeneration *int64,
	limit int,
) ([]*replication.OutboxEvent, error) {
	if assignmentGeneration == nil || *assignmentGeneration <= 0 {
		return nil, fmt.Errorf("assignment generation is required")
	}
	if limit <= 0 {
		limit = defaultReplicationPendingLimit
	}

	// Limit the ordered pending rows first, then stop at the first retry in backoff.
	query := `
		SELECT id, source_node_id, target_node_id, op, path, from_path, to_path,
		       is_dir, content_sha256, file_size, assignment_generation, status, attempt_count,
		       next_retry_at, last_error, created_at, dispatched_at, file_version_id, next_retry_at <= NOW()
		FROM replication_outbox
		WHERE source_node_id = $1
		  AND target_node_id = $2
		  AND assignment_generation = $3
		  AND status IN ($4, $5)
		ORDER BY id ASC
		LIMIT $6
	`
	args := []any{
		sourceNodeID,
		targetNodeID,
		*assignmentGeneration,
		replication.StatusPending,
		replication.StatusFailed,
		limit,
	}

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list pending replication events: %w", err)
	}
	defer rows.Close()

	var events []*replication.OutboxEvent
	for rows.Next() {
		event, ready, err := scanOutboxEvent(rows)
		if err != nil {
			return nil, err
		}
		if !ready {
			break
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate pending replication events: %w", err)
	}

	return events, nil
}

// GetNextOutboxID resolves a gap in the global BIGSERIAL for one replica.
func (r *PostgresReplicationOutboxRepository) GetNextOutboxID(ctx context.Context, sourceNodeID, targetNodeID string, generation, afterID int64) (int64, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// INSERT takes a row-exclusive table lock before allocating its ID. Wait for
	// outstanding inserts, then read a fresh snapshot so a lower, uncommitted
	// ID cannot masquerade as a gap. Only nonconsecutive deliveries pay this cost.
	if _, err := tx.ExecContext(ctx, `LOCK TABLE replication_outbox IN SHARE MODE`); err != nil {
		return 0, fmt.Errorf("wait for replication outbox writers: %w", err)
	}
	var id int64
	err = tx.QueryRowContext(ctx, `
		SELECT id FROM replication_outbox
		WHERE source_node_id = $1 AND target_node_id = $2 AND assignment_generation = $3 AND id > $4
		ORDER BY id
		LIMIT 1
	`, sourceNodeID, targetNodeID, generation, afterID).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, replication.ErrOutboxEventNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("find next replication outbox event: %w", err)
	}
	return id, tx.Commit()
}

// ListRetainedFileVersions returns snapshots still needed by at least one target.
func (r *PostgresReplicationOutboxRepository) ListRetainedFileVersions(ctx context.Context, sourceNodeID string) (map[string]struct{}, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT DISTINCT file_version_id
		FROM replication_outbox
		WHERE source_node_id = $1 AND file_version_id IS NOT NULL AND status <> 'dispatched'
	`, sourceNodeID)
	if err != nil {
		return nil, fmt.Errorf("list retained replication file versions: %w", err)
	}
	defer rows.Close()
	retained := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan retained replication file version: %w", err)
		}
		retained[id] = struct{}{}
	}
	return retained, rows.Err()
}

// MarkDispatched records that an event was delivered successfully.
func (r *PostgresReplicationOutboxRepository) MarkDispatched(ctx context.Context, id int64, dispatchedAt time.Time) error {
	if dispatchedAt.IsZero() {
		dispatchedAt = time.Now()
	}

	query := `
		UPDATE replication_outbox
		SET status = $2,
		    dispatched_at = $3,
		    last_error = NULL
		WHERE id = $1
	`

	result, err := r.db.ExecContext(ctx, query, id, replication.StatusDispatched, dispatchedAt)
	if err != nil {
		return fmt.Errorf("failed to mark replication event as dispatched: %w", err)
	}
	if err := ensureAffectedRows(result, replication.ErrOutboxEventNotFound); err != nil {
		return err
	}

	return nil
}

// MarkFailed records an attempt failure and schedules the next retry.
func (r *PostgresReplicationOutboxRepository) MarkFailed(ctx context.Context, id int64, lastError string, nextRetryAt time.Time) error {
	if nextRetryAt.IsZero() {
		nextRetryAt = time.Now()
	}

	query := `
		UPDATE replication_outbox
		SET status = $2,
		    attempt_count = attempt_count + 1,
		    next_retry_at = $3,
		    last_error = $4
		WHERE id = $1
	`

	result, err := r.db.ExecContext(ctx, query, id, replication.StatusFailed, nextRetryAt, strings.TrimSpace(lastError))
	if err != nil {
		return fmt.Errorf("failed to mark replication event as failed: %w", err)
	}
	if err := ensureAffectedRows(result, replication.ErrOutboxEventNotFound); err != nil {
		return err
	}

	return nil
}

// GetStatusSummary returns queue depth and lag hints for one source->target pair.
func (r *PostgresReplicationOutboxRepository) GetStatusSummary(ctx context.Context, sourceNodeID, targetNodeID string, assignmentGeneration *int64) (*replication.OutboxStatus, error) {
	args := []any{sourceNodeID, targetNodeID}
	query := `
		WITH pair_events AS (
			SELECT id, status, attempt_count, next_retry_at, last_error, created_at
			FROM replication_outbox
			WHERE source_node_id = $1
			  AND target_node_id = $2
	`
	if assignmentGeneration != nil && *assignmentGeneration > 0 {
		args = append(args, *assignmentGeneration)
		query += fmt.Sprintf("		  AND assignment_generation = $%d\n", len(args))
	}
	failedStatusArg := len(args) + 1
	pendingStatusArg := len(args) + 2
	dispatchedStatusArg := len(args) + 3
	args = append(args,
		replication.StatusFailed,
		replication.StatusPending,
		replication.StatusDispatched,
	)
	query += fmt.Sprintf(`),
		last_failed AS (
			SELECT id, attempt_count, next_retry_at, last_error
			FROM pair_events
			WHERE status = $%d
			ORDER BY id DESC
			LIMIT 1
		)
		SELECT
			COUNT(*) FILTER (WHERE status IN ($%d, $%d)) AS pending_events,
			COUNT(*) FILTER (WHERE status = $%d) AS failed_events,
			MAX(id) AS last_outbox_id,
			MAX(id) FILTER (WHERE status = $%d) AS last_dispatched_outbox_id,
			MIN(created_at) FILTER (WHERE status IN ($%d, $%d)) AS oldest_pending_created_at,
			(SELECT id FROM last_failed),
			(SELECT attempt_count FROM last_failed),
			(SELECT next_retry_at FROM last_failed),
			(SELECT last_error FROM last_failed)
		FROM pair_events
	`, failedStatusArg, pendingStatusArg, failedStatusArg, failedStatusArg, dispatchedStatusArg, pendingStatusArg, failedStatusArg)

	status := &replication.OutboxStatus{}
	var lastOutboxID sql.NullInt64
	var lastDispatchedID sql.NullInt64
	var oldestPendingCreatedAt sql.NullTime
	var lastFailedID sql.NullInt64
	var lastFailureAttempt sql.NullInt64
	var nextRetryAt sql.NullTime
	var lastError sql.NullString
	err := r.db.QueryRowContext(ctx, query, args...).Scan(
		&status.PendingEvents,
		&status.FailedEvents,
		&lastOutboxID,
		&lastDispatchedID,
		&oldestPendingCreatedAt,
		&lastFailedID,
		&lastFailureAttempt,
		&nextRetryAt,
		&lastError,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get replication outbox status summary: %w", err)
	}
	if lastOutboxID.Valid {
		status.LastOutboxID = &lastOutboxID.Int64
	}
	if lastDispatchedID.Valid {
		status.LastDispatchedOutboxID = &lastDispatchedID.Int64
	}
	if oldestPendingCreatedAt.Valid {
		status.OldestPendingCreatedAt = &oldestPendingCreatedAt.Time
	}
	if lastFailedID.Valid {
		status.LastFailedOutboxID = &lastFailedID.Int64
	}
	if lastFailureAttempt.Valid {
		status.LastFailureAttempt = nullableInt(lastFailureAttempt)
	}
	if nextRetryAt.Valid {
		status.NextRetryAt = &nextRetryAt.Time
	}
	status.LastError = nullableString(lastError)

	return status, nil
}

// Upsert stores the latest apply progress for one source->target pair.
func (r *PostgresReplicationOffsetRepository) Upsert(ctx context.Context, offset *replication.Offset) error {
	updatedAt := offset.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now()
	}

	query := `
		INSERT INTO replication_offsets (
			source_node_id, target_node_id, assignment_generation, last_applied_outbox_id, last_applied_at, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (source_node_id, target_node_id)
		DO UPDATE SET
			assignment_generation = EXCLUDED.assignment_generation,
			last_applied_outbox_id = EXCLUDED.last_applied_outbox_id,
			last_applied_at = EXCLUDED.last_applied_at,
			updated_at = EXCLUDED.updated_at
	`

	_, err := r.db.ExecContext(ctx, query,
		offset.SourceNodeID,
		offset.TargetNodeID,
		offset.AssignmentGeneration,
		offset.LastAppliedOutboxID,
		offset.LastAppliedAt,
		updatedAt,
	)
	if err != nil {
		return fmt.Errorf("failed to upsert replication offset: %w", err)
	}
	if offset.UpdatedAt.IsZero() {
		offset.UpdatedAt = updatedAt
	}

	return nil
}

// Get fetches the last applied sequence for one source->target pair.
func (r *PostgresReplicationOffsetRepository) Get(ctx context.Context, sourceNodeID, targetNodeID string) (*replication.Offset, error) {
	query := `
		SELECT source_node_id, target_node_id, assignment_generation, last_applied_outbox_id, last_applied_at, updated_at
		FROM replication_offsets
		WHERE source_node_id = $1 AND target_node_id = $2
	`

	offset := &replication.Offset{}
	var assignmentGeneration sql.NullInt64
	err := r.db.QueryRowContext(ctx, query, sourceNodeID, targetNodeID).Scan(
		&offset.SourceNodeID,
		&offset.TargetNodeID,
		&assignmentGeneration,
		&offset.LastAppliedOutboxID,
		&offset.LastAppliedAt,
		&offset.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, replication.ErrOffsetNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get replication offset: %w", err)
	}
	offset.AssignmentGeneration = nullableInt64(assignmentGeneration)

	return offset, nil
}

// CreateJob inserts one historical reconcile job.
func (r *PostgresReplicationReconcileRepository) CreateJob(ctx context.Context, job *replication.ReconcileJob) error {
	startedAt := job.StartedAt
	if startedAt.IsZero() {
		startedAt = time.Now()
	}

	query := `
		INSERT INTO replication_reconcile_jobs (
			source_node_id, target_node_id, assignment_generation, watermark_outbox_id, status,
			scanned_items, pending_items, started_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id, created_at, updated_at
	`
	err := r.db.QueryRowContext(ctx, query,
		job.SourceNodeID,
		job.TargetNodeID,
		job.AssignmentGeneration,
		job.WatermarkOutboxID,
		job.Status,
		job.ScannedItems,
		job.PendingItems,
		startedAt,
	).Scan(&job.ID, &job.CreatedAt, &job.UpdatedAt)
	if err != nil {
		return fmt.Errorf("failed to create replication reconcile job: %w", err)
	}
	if job.StartedAt.IsZero() {
		job.StartedAt = startedAt
	}

	return nil
}

// ReplaceItems replaces all reconcile items for one job.
func (r *PostgresReplicationReconcileRepository) ReplaceItems(ctx context.Context, jobID int64, items []*replication.ReconcileItem) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin reconcile items transaction: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM replication_reconcile_items WHERE job_id = $1`, jobID); err != nil {
		return fmt.Errorf("failed to clear reconcile items: %w", err)
	}

	if len(items) > 0 {
		query := `
			INSERT INTO replication_reconcile_items (
				job_id, path, is_dir, file_size, modified_at, state
			)
			VALUES ($1, $2, $3, $4, $5, $6)
		`
		for _, item := range items {
			if _, err := tx.ExecContext(ctx, query,
				jobID,
				item.Path,
				item.IsDir,
				item.FileSize,
				item.ModifiedAt,
				item.State,
			); err != nil {
				return fmt.Errorf("failed to insert reconcile item %q: %w", item.Path, err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit reconcile items: %w", err)
	}
	return nil
}

// UpdateJobResult updates one reconcile job status and counters.
func (r *PostgresReplicationReconcileRepository) UpdateJobResult(ctx context.Context, jobID int64, status string, scannedItems, pendingItems int64, completedAt *time.Time, lastError *string) error {
	query := `
		UPDATE replication_reconcile_jobs
		SET status = $2,
			scanned_items = $3,
			pending_items = $4,
			completed_at = $5,
			last_error = $6,
			updated_at = NOW()
		WHERE id = $1
	`
	result, err := r.db.ExecContext(ctx, query, jobID, status, scannedItems, pendingItems, completedAt, lastError)
	if err != nil {
		return fmt.Errorf("failed to update reconcile job result: %w", err)
	}
	if err := ensureAffectedRows(result, replication.ErrReconcileJobNotFound); err != nil {
		return err
	}
	return nil
}

// GetLatestJob loads the latest reconcile job for one source->target pair.
func (r *PostgresReplicationReconcileRepository) GetLatestJob(ctx context.Context, sourceNodeID, targetNodeID string) (*replication.ReconcileJob, error) {
	query := `
		SELECT id, source_node_id, target_node_id, assignment_generation, watermark_outbox_id, status,
		       scanned_items, pending_items, started_at, completed_at, last_error,
		       created_at, updated_at
		FROM replication_reconcile_jobs
		WHERE source_node_id = $1
		  AND target_node_id = $2
		ORDER BY id DESC
		LIMIT 1
	`

	job := &replication.ReconcileJob{}
	var assignmentGeneration sql.NullInt64
	var completedAt sql.NullTime
	var lastError sql.NullString
	err := r.db.QueryRowContext(ctx, query, sourceNodeID, targetNodeID).Scan(
		&job.ID,
		&job.SourceNodeID,
		&job.TargetNodeID,
		&assignmentGeneration,
		&job.WatermarkOutboxID,
		&job.Status,
		&job.ScannedItems,
		&job.PendingItems,
		&job.StartedAt,
		&completedAt,
		&lastError,
		&job.CreatedAt,
		&job.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, replication.ErrReconcileJobNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get latest reconcile job: %w", err)
	}
	if completedAt.Valid {
		job.CompletedAt = &completedAt.Time
	}
	job.AssignmentGeneration = nullableInt64(assignmentGeneration)
	job.LastError = nullableString(lastError)
	return job, nil
}

// GetLatestUnfinishedJob loads the newest running reconcile job for a pair and assignment generation.
func (r *PostgresReplicationReconcileRepository) GetLatestUnfinishedJob(ctx context.Context, sourceNodeID, targetNodeID string, assignmentGeneration *int64) (*replication.ReconcileJob, error) {
	query := `
		SELECT id, source_node_id, target_node_id, assignment_generation, watermark_outbox_id, status,
		       scanned_items, pending_items, started_at, completed_at, last_error,
		       created_at, updated_at
		FROM replication_reconcile_jobs
		WHERE source_node_id = $1
		  AND target_node_id = $2
		  AND status = $3
		  AND (
		      ($4::BIGINT IS NULL AND assignment_generation IS NULL)
		      OR assignment_generation = $4
		  )
		ORDER BY id DESC
		LIMIT 1
	`

	job := &replication.ReconcileJob{}
	var assignmentGenerationValue sql.NullInt64
	if assignmentGeneration != nil {
		assignmentGenerationValue = sql.NullInt64{Int64: *assignmentGeneration, Valid: true}
	}
	var scannedAssignmentGeneration sql.NullInt64
	var completedAt sql.NullTime
	var lastError sql.NullString
	err := r.db.QueryRowContext(ctx, query,
		sourceNodeID,
		targetNodeID,
		replication.ReconcileJobStatusRunning,
		assignmentGenerationValue,
	).Scan(
		&job.ID,
		&job.SourceNodeID,
		&job.TargetNodeID,
		&scannedAssignmentGeneration,
		&job.WatermarkOutboxID,
		&job.Status,
		&job.ScannedItems,
		&job.PendingItems,
		&job.StartedAt,
		&completedAt,
		&lastError,
		&job.CreatedAt,
		&job.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, replication.ErrReconcileJobNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get latest unfinished reconcile job: %w", err)
	}
	if completedAt.Valid {
		job.CompletedAt = &completedAt.Time
	}
	job.AssignmentGeneration = nullableInt64(scannedAssignmentGeneration)
	job.LastError = nullableString(lastError)
	return job, nil
}

// ListPendingItems returns pending reconcile items for one job.
func (r *PostgresReplicationReconcileRepository) ListPendingItems(ctx context.Context, jobID int64, limit int) ([]*replication.ReconcileItem, error) {
	if limit <= 0 {
		limit = defaultReplicationPendingLimit
	}
	query := `
		SELECT id, job_id, path, is_dir, file_size, modified_at, state, created_at, updated_at
		FROM replication_reconcile_items
		WHERE job_id = $1
		  AND state = $2
		ORDER BY id ASC
		LIMIT $3
	`
	rows, err := r.db.QueryContext(ctx, query, jobID, replication.ReconcileItemStatePending, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to list pending reconcile items: %w", err)
	}
	defer rows.Close()

	items := make([]*replication.ReconcileItem, 0, limit)
	for rows.Next() {
		item := &replication.ReconcileItem{}
		var fileSize sql.NullInt64
		var modifiedAt sql.NullTime
		if err := rows.Scan(
			&item.ID,
			&item.JobID,
			&item.Path,
			&item.IsDir,
			&fileSize,
			&modifiedAt,
			&item.State,
			&item.CreatedAt,
			&item.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("failed to scan reconcile item: %w", err)
		}
		item.FileSize = nullableInt64(fileSize)
		if modifiedAt.Valid {
			item.ModifiedAt = &modifiedAt.Time
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate reconcile items: %w", err)
	}
	return items, nil
}

// UpdateItemsState updates reconcile items state by item IDs.
func (r *PostgresReplicationReconcileRepository) UpdateItemsState(ctx context.Context, itemIDs []int64, state string) error {
	if len(itemIDs) == 0 {
		return nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin reconcile item state transaction: %w", err)
	}
	defer tx.Rollback()

	query := `
		UPDATE replication_reconcile_items
		SET state = $2, updated_at = NOW()
		WHERE id = $1
	`
	for _, itemID := range itemIDs {
		if _, err := tx.ExecContext(ctx, query, itemID, state); err != nil {
			return fmt.Errorf("failed to update reconcile item %d state: %w", itemID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit reconcile item state updates: %w", err)
	}
	return nil
}

// CountPendingItems returns pending item count for one job.
func (r *PostgresReplicationReconcileRepository) CountPendingItems(ctx context.Context, jobID int64) (int64, error) {
	query := `
		SELECT COUNT(*)
		FROM replication_reconcile_items
		WHERE job_id = $1
		  AND state = $2
	`
	var pending int64
	if err := r.db.QueryRowContext(ctx, query, jobID, replication.ReconcileItemStatePending).Scan(&pending); err != nil {
		return 0, fmt.Errorf("failed to count pending reconcile items: %w", err)
	}
	return pending, nil
}

func scanOutboxEvent(scanner interface {
	Scan(dest ...interface{}) error
}) (*replication.OutboxEvent, bool, error) {
	event := &replication.OutboxEvent{}
	var path sql.NullString
	var fromPath sql.NullString
	var toPath sql.NullString
	var contentSHA256 sql.NullString
	var fileSize sql.NullInt64
	var assignmentGeneration sql.NullInt64
	var lastError sql.NullString
	var dispatchedAt sql.NullTime
	var fileVersionID sql.NullString
	var ready bool

	if err := scanner.Scan(
		&event.ID,
		&event.SourceNodeID,
		&event.TargetNodeID,
		&event.Op,
		&path,
		&fromPath,
		&toPath,
		&event.IsDir,
		&contentSHA256,
		&fileSize,
		&assignmentGeneration,
		&event.Status,
		&event.AttemptCount,
		&event.NextRetryAt,
		&lastError,
		&event.CreatedAt,
		&dispatchedAt,
		&fileVersionID,
		&ready,
	); err != nil {
		return nil, false, fmt.Errorf("failed to scan replication outbox event: %w", err)
	}

	event.Path = nullableString(path)
	event.FromPath = nullableString(fromPath)
	event.ToPath = nullableString(toPath)
	event.ContentSHA256 = nullableString(contentSHA256)
	event.FileSize = nullableInt64(fileSize)
	event.FileVersionID = nullableString(fileVersionID)
	event.AssignmentGeneration = nullableInt64(assignmentGeneration)
	event.LastError = nullableString(lastError)
	if dispatchedAt.Valid {
		event.DispatchedAt = &dispatchedAt.Time
	}

	return event, ready, nil
}

func nullableString(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	v := value.String
	return &v
}

func nullableInt64(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	v := value.Int64
	return &v
}

func nullableInt(value sql.NullInt64) *int {
	if !value.Valid {
		return nil
	}
	v := int(value.Int64)
	return &v
}

func ensureAffectedRows(result sql.Result, notFound error) error {
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get affected rows: %w", err)
	}
	if rowsAffected == 0 {
		return notFound
	}
	return nil
}
