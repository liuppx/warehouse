package repository

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/yeying-community/warehouse/internal/domain/user"
)

type activityThrottle struct {
	mu     sync.Mutex
	recent map[activityKey]time.Time
}

type activityKey struct {
	id   string
	kind user.ActivityKind
}

// Keep reads and writes independent. A read must never suppress the first write.
// Bound the process-local cache. Losing it only causes an extra database update.
func (r *PostgresUserRepository) RecordActivity(ctx context.Context, id string, kind user.ActivityKind) error {
	k := activityKey{id, kind}
	now := time.Now()
	a := &r.activity
	if kind != user.LoginActivity {
		a.mu.Lock()
		if now.Sub(a.recent[k]) < time.Minute {
			a.mu.Unlock()
			return nil
		}
		if a.recent == nil || len(a.recent) >= 16384 {
			a.recent = make(map[activityKey]time.Time)
		}
		a.recent[k] = now
		a.mu.Unlock()
	}
	_, err := r.db.DB.ExecContext(ctx, `
  INSERT INTO user_activity AS a(user_id,last_activity_at,last_login_at,last_storage_write_at)
  VALUES ($1,NOW(),CASE WHEN $2 THEN NOW() END,CASE WHEN $3 THEN NOW() END)
  ON CONFLICT(user_id) DO UPDATE SET
   last_activity_at=GREATEST(a.last_activity_at,excluded.last_activity_at),
   last_login_at=GREATEST(a.last_login_at,excluded.last_login_at),
   last_storage_write_at=GREATEST(a.last_storage_write_at,excluded.last_storage_write_at)
  WHERE a.status='active'`, id, kind == user.LoginActivity, kind == user.StorageWrite)
	if err != nil && kind != user.LoginActivity {
		a.mu.Lock()
		if a.recent[k] == now {
			delete(a.recent, k)
		}
		a.mu.Unlock()
	}
	return err
}

// Lock the identity while checking administrator protection and the expected
// status. A concurrent activity update only touches the timestamp columns.
func (r *PostgresUserRepository) SetAccountStatus(ctx context.Context, id, expected, next string, protected []string) error {
	tx, err := r.db.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var wallet string
	err = tx.QueryRowContext(ctx, "SELECT COALESCE(wallet_address,'') FROM users WHERE id=$1 FOR UPDATE", id).Scan(&wallet)
	if errors.Is(err, sql.ErrNoRows) {
		return user.ErrUserNotFound
	}
	if err != nil {
		return err
	}
	for _, address := range protected {
		if wallet != "" && strings.EqualFold(strings.TrimSpace(wallet), strings.TrimSpace(address)) {
			return user.ErrProtectedAccount
		}
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO user_activity(user_id) VALUES($1) ON CONFLICT DO NOTHING", id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE user_activity SET status=$3,
  disabled_at=CASE WHEN $3='active' THEN NULL ELSE COALESCE(disabled_at,NOW()) END
  WHERE user_id=$1 AND status=$2`, id, expected, next)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return user.ErrStatusConflict
	}
	return tx.Commit()
}
