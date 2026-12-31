package service

import (
	"errors"
	"testing"
	"time"

	"github.com/yeying-community/warehouse/internal/domain/user"
	"github.com/yeying-community/warehouse/internal/infrastructure/database"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
)

func TestUserActivityPostgres(t *testing.T) {
	db := notificationTestDB(t)
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := db.Exec("INSERT INTO users(id,username,directory,wallet_address,email) VALUES('u','alice','alice','Addr','test@example.invalid')")
	must(err)
	pg := &database.PostgresDB{DB: db}
	a, err := repository.NewPostgresUserRepository(pg)
	must(err)
	b, err := repository.NewPostgresUserRepository(pg)
	must(err)
	read := func() *user.User {
		t.Helper()
		u, err := b.FindByID(ctx, "u")
		must(err)
		return u
	}
	old := read()
	if !old.Enabled() || old.LastActivityAt != nil || old.LastLoginAt != nil {
		t.Fatal("legacy activity was invented")
	}
	must(a.RecordActivity(ctx, "u", user.BusinessActivity))
	if u := read(); u.LastActivityAt == nil || u.LastLoginAt != nil || u.LastStorageWriteAt != nil {
		t.Fatal("incorrect read")
	}
	must(a.RecordActivity(ctx, "u", user.StorageWrite))
	written := read()
	if written.LastStorageWriteAt == nil {
		t.Fatal("read suppressed first write")
	}
	must(a.RecordActivity(ctx, "u", user.LoginActivity))
	must(b.RecordActivity(ctx, "u", user.BusinessActivity))
	u := read()
	if !u.Enabled() || !old.UpdatedAt.Equal(u.UpdatedAt) || u.LastLoginAt == nil || u.LastActivityAt.Before(*u.LastLoginAt) || !u.LastStorageWriteAt.Equal(*written.LastStorageWriteAt) {
		t.Fatal("timestamps were lost or profile was touched")
	}
	if err := a.SetAccountStatus(ctx, "u", "active", "disabled", []string{"addr"}); !errors.Is(err, user.ErrProtectedAccount) {
		t.Fatalf("admin protection: %v", err)
	}
	must(a.SetAccountStatus(ctx, "u", "active", "disabled", nil))
	d := read()
	if d.Enabled() || d.DisabledAt == nil {
		t.Fatal("not disabled")
	}
	if err := b.SetAccountStatus(ctx, "u", "active", "disabled", nil); !errors.Is(err, user.ErrStatusConflict) {
		t.Fatalf("stale operation: %v", err)
	}
	must(b.SetAccountStatus(ctx, "u", "disabled", "pending_deletion", nil))
	must(a.RecordActivity(ctx, "u", user.LoginActivity))
	for key, find := range map[string]func() (*user.User, error){
		"wallet":   func() (*user.User, error) { return a.FindByWalletAddress(ctx, "ADDR") },
		"username": func() (*user.User, error) { return a.FindByUsername(ctx, "alice") },
		"email":    func() (*user.User, error) { return a.FindByEmail(ctx, "TEST@example.invalid") },
	} {
		x, err := find()
		must(err)
		if x.Enabled() || x.AccountStatus != "pending_deletion" || !d.DisabledAt.Equal(*x.DisabledAt) || !x.LastLoginAt.Equal(*u.LastLoginAt) {
			t.Fatalf("wrong status on %s", key)
		}
	}
	must(a.SetAccountStatus(ctx, "u", "pending_deletion", "active", nil))
	list, err := b.List(ctx)
	must(err)
	if len(list) != 1 || !list[0].Enabled() || list[0].DisabledAt != nil || list[0].LastLoginAt == nil {
		t.Fatal("list after reactivation")
	}
	_, err = db.Exec("UPDATE user_activity SET last_activity_at=now()+interval '1 hour'")
	must(err)
	must(b.RecordActivity(ctx, "u", user.LoginActivity))
	if !read().LastActivityAt.After(time.Now()) {
		t.Fatal("older event regressed timestamp")
	}
	must(a.Delete(ctx, "alice"))
	var n int
	must(db.QueryRow("SELECT count(*) FROM user_activity").Scan(&n))
	if n != 0 {
		t.Fatal("orphan activity")
	}
}
