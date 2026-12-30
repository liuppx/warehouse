package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/yeying-community/warehouse/internal/domain/user"
)

type NotificationJob struct {
	ID, Token string
	Account   user.User
	Episode   string
	Payload   []byte
	Attempts  int
}

// Claim exactly one event. The statement commits before any network call.
// An expired lease is claimable again, using the same Node idempotency key.
func (r *PostgresNotificationRepository) ClaimNotification(ctx context.Context, lease time.Duration) (*NotificationJob, error) {
	var j NotificationJob
	j.Token = uuid.NewString()
	err := r.db.QueryRowContext(ctx, `
		WITH due AS (
			SELECT event_id FROM notification_outbox
			WHERE status IN ('pending','sending') AND available_at<=NOW()
			ORDER BY available_at,event_id LIMIT 1 FOR UPDATE SKIP LOCKED
		), claimed AS (
			UPDATE notification_outbox o
			SET lease_token=$1, available_at=NOW()+$2*interval '1 second',
				status='sending', attempts=attempts+1, updated_at=NOW()
			FROM due WHERE o.event_id=due.event_id
			RETURNING o.event_id,o.payload,o.attempts,o.user_id
		)
		SELECT c.event_id,c.payload,c.attempts,u.id,u.quota,u.used_space,
			COALESCE(u.identity_did,''),COALESCE(u.wallet_address,''),COALESCE(e.dedupe_key,'')
		FROM claimed c JOIN users u ON u.id=c.user_id
		LEFT JOIN quota_notification_episodes e ON e.user_id=c.user_id`, j.Token, lease.Seconds()).Scan(
		&j.ID, &j.Payload, &j.Attempts, &j.Account.ID, &j.Account.Quota, &j.Account.UsedSpace,
		&j.Account.IdentityDID, &j.Account.WalletAddress, &j.Episode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

const MaxPublishAttempts = 8

func (r *PostgresNotificationRepository) CancelNotification(ctx context.Context, j *NotificationJob) error {
	_, err := r.db.ExecContext(ctx, `UPDATE notification_outbox
		SET status='cancelled',payload=NULL,lease_token=NULL,updated_at=NOW()
		WHERE event_id=$1 AND lease_token=$2 AND status='sending'`, j.ID, j.Token)
	return err
}

// The lease token fences late workers after cancellation, takeover or manual retry.
// Only store a bounded failure category, never a provider response or recipient.
func (r *PostgresNotificationRepository) FinishNotification(ctx context.Context, j *NotificationJob, failure string) error {
	status := "published"
	delay := 0
	if failure != "" {
		status = "pending"
		if j.Attempts >= MaxPublishAttempts {
			status = "failed"
		} else {
			delay = 30 << (j.Attempts - 1)
		}
	}
	_, err := r.db.ExecContext(ctx, `UPDATE notification_outbox SET status=$3,last_error=NULLIF($4,''),
		available_at=NOW()+$5*interval '1 second',lease_token=NULL,updated_at=NOW(),
		payload=CASE WHEN $3='published' THEN NULL ELSE payload END
		WHERE event_id=$1 AND lease_token=$2 AND status='sending'`, j.ID, j.Token, status, failure, delay)
	return err
}

type OutboxStatus struct {
	Status string    `json:"status"`
	Count  int       `json:"count"`
	Oldest time.Time `json:"oldest"`
}

func (r *PostgresNotificationRepository) OutboxStatus(ctx context.Context) ([]OutboxStatus, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT status,count(*),min(created_at) FROM notification_outbox GROUP BY status ORDER BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []OutboxStatus{}
	for rows.Next() {
		var s OutboxStatus
		if err := rows.Scan(&s.Status, &s.Count, &s.Oldest); err != nil {
			return nil, err
		}
		result = append(result, s)
	}
	return result, rows.Err()
}

func (r *PostgresNotificationRepository) RetryFailedNotifications(ctx context.Context, apply bool) (int64, error) {
	if !apply {
		var n int64
		err := r.db.QueryRowContext(ctx, "SELECT count(*) FROM notification_outbox WHERE status='failed'").Scan(&n)
		return n, err
	}
	res, err := r.db.ExecContext(ctx, `UPDATE notification_outbox SET status='pending',attempts=0,available_at=NOW(),
		updated_at=NOW() WHERE status='failed'`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
