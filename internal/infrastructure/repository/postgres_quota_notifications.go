package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/lib/pq"
	"github.com/yeying-community/warehouse/internal/domain/notification"
	"github.com/yeying-community/warehouse/internal/domain/user"
)

type QuotaState struct {
	User          *user.User
	Key, Severity string
	InboxEnabled  bool
}

type QuotaPlan struct {
	Key          string
	Inbox, Admin *notification.Notification
	Email        *notification.EmailEvent
}

// Include open episodes so recovery and unlimited accounts close old alerts.
// Older releases stored the episode only in the user's inbox.
func (r *PostgresNotificationRepository) QuotaCandidates(ctx context.Context, threshold float64, names []string) ([]string, error) {
	const risk = `u.quota>0 AND u.used_space::double precision / NULLIF(u.quota,0) * 100 >= $1`
	query := `SELECT u.id FROM users u WHERE ` + risk + `
		UNION SELECT user_id FROM quota_notification_episodes
		UNION SELECT split_part(dedupe_key,':',3)
		FROM notifications WHERE type='quota' AND (expires_at IS NULL OR expires_at>NOW())
		AND (dedupe_key LIKE 'quota:user:%' OR dedupe_key LIKE 'quota:admin:%')`
	args := []any{threshold}
	if len(names) > 0 {
		// Bursts of uploads only wake the changed accounts. A periodic pass
		// handles direct SQL edits, legacy notifications and dropped wakeups.
		query = `SELECT u.id FROM users u WHERE u.username=ANY($2::text[]) AND ((` + risk + `)
			OR EXISTS(SELECT FROM quota_notification_episodes e WHERE e.user_id=u.id))`
		args = append(args, pq.Array(names))
	}
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SyncQuota serializes only the database work for this account. Read the episode
// in a second statement so a waiter observes the preceding transaction's commit.
func (r *PostgresNotificationRepository) SyncQuota(ctx context.Context, id string, build func(QuotaState) QuotaPlan) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	u := &user.User{ID: id}
	err = tx.QueryRowContext(ctx, `SELECT username,COALESCE(identity_did,''),COALESCE(wallet_address,''),quota,used_space
		FROM users WHERE id=$1 FOR NO KEY UPDATE`, id).Scan(&u.Username, &u.IdentityDID, &u.WalletAddress, &u.Quota, &u.UsedSpace)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	state := QuotaState{User: u}
	var persisted bool
	err = tx.QueryRowContext(ctx, `SELECT e.user_id IS NOT NULL,
		COALESCE(e.dedupe_key,legacy.dedupe_key,''),COALESCE(e.severity,legacy.severity,''),COALESCE(p.enabled,true)
		FROM (SELECT $1::text AS id) t
		LEFT JOIN quota_notification_episodes e ON e.user_id=t.id
		LEFT JOIN notification_preferences p ON p.user_id=t.id AND p.type='quota'
		LEFT JOIN LATERAL (
			SELECT severity,dedupe_key FROM notifications WHERE recipient_user_id=t.id AND type='quota'
			AND action_url='#quota' AND dedupe_key LIKE 'quota:user:%' AND (expires_at IS NULL OR expires_at>NOW())
			ORDER BY created_at DESC LIMIT 1
		) legacy ON e.user_id IS NULL`, id).Scan(&persisted, &state.Key, &state.Severity, &state.InboxEnabled)
	if err != nil {
		return err
	}
	plan := build(state)
	if !persisted || state.Key != plan.Key {
		// Reuse the legacy inbox row (including read_at) on first adoption.
		_, err = tx.ExecContext(ctx, `UPDATE notifications SET expires_at=NOW(), read_at=COALESCE(read_at,NOW())
			WHERE type='quota' AND (expires_at IS NULL OR expires_at>NOW())
			AND ((recipient_user_id=$1 AND action_url='#quota' AND dedupe_key IS DISTINCT FROM $2)
				OR (recipient_role='admin' AND dedupe_key LIKE 'quota:admin:%' AND split_part(dedupe_key,':',3)=$1))`, id, plan.Key)
		if err != nil {
			return err
		}
		if persisted {
			if _, err = tx.ExecContext(ctx, `UPDATE notification_outbox SET status='cancelled',payload=NULL,lease_token=NULL,updated_at=NOW()
			WHERE user_id=$1 AND status IN ('pending','sending','failed')`, id); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "DELETE FROM quota_notification_episodes WHERE user_id=$1", id); err != nil {
				return err
			}
		}
		if plan.Key != "" {
			_, err = tx.ExecContext(ctx, `INSERT INTO quota_notification_episodes(user_id,severity,dedupe_key)
					VALUES($1,$2,$3)`, id, plan.Admin.Severity, plan.Key)
			if err != nil {
				return err
			}
		}
	}
	for _, item := range []*notification.Notification{plan.Inbox, plan.Admin} {
		if item != nil {
			if err = upsertNotification(ctx, tx, item); err != nil {
				return err
			}
		}
	}
	if plan.Email != nil {
		payload, err := json.Marshal(plan.Email)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO notification_outbox(event_id,user_id,payload)
				VALUES($1,$2,$3)`, plan.Email.EventID, id, string(payload))
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
