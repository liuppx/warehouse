package service

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yeying-community/warehouse/internal/domain/notification"
	"github.com/yeying-community/warehouse/internal/domain/shareuser"
	"github.com/yeying-community/warehouse/internal/domain/user"
	"github.com/yeying-community/warehouse/internal/infrastructure/database"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
	"go.uber.org/zap"
)

// Use a disposable local Postgres instance. Never open the server config.
func notificationTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("WAREHOUSE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set WAREHOUSE_TEST_POSTGRES_DSN to a local PostgreSQL keyword DSN with CREATEDB")
	}
	open := func(s string) *sql.DB {
		db, err := sql.Open("postgres", s)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	admin := open(dsn)
	name := "notification_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE " + name); err != nil {
			t.Error(err)
		}
	})
	db := open(dsn + " dbname=" + name)
	var opened string
	if err := db.QueryRow("SELECT current_database()").Scan(&opened); err != nil || opened != name {
		t.Fatal("expected fresh notification test database")
	}
	pg := &database.PostgresDB{DB: db}
	for range 2 {
		if err := pg.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

type testNode struct {
	seen   []string
	reject bool
}

func (n *testNode) PublishNotification(_ context.Context, e NotificationEmailEvent) error {
	n.seen = append(n.seen, e.EventID)
	if n.reject {
		return errors.New("offline")
	}
	return nil
}

func TestNotificationPostgres(t *testing.T) {
	db := notificationTestDB(t)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	assertCount := func(want int, q string) {
		t.Helper()
		var got int
		if err := db.QueryRow("SELECT count(*) FROM " + q).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want != got {
			t.Fatalf("%s: got %d want %d", q, got, want)
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO users(id,username,directory,quota,used_space,identity_did) VALUES
 ('u','u','u',1000,800,'did:yeying:local'),('v','v','v',0,123,NULL)`)
	node := &testNode{reject: true}
	newWorker := func() *NotificationWorker {
		repo := repository.NewPostgresNotificationRepository(db)
		svc := NewNotificationService(repo, nil, zap.NewNop())
		svc.SetQuotaEmailEnabled(true)
		return NewNotificationWorker(repo, svc, node, time.Minute, time.Second, zap.NewNop())
	}
	a, b := newWorker(), newWorker()
	repo := a.repo
	syncUser := func() { must(a.svc.EnsureUserQuotaNotification(ctx, "u")) }
	// An outbox write failure must roll back both inbox rows and the episode.
	exec("ALTER TABLE notification_outbox ADD CONSTRAINT simulate_failure CHECK (false)")
	if err := a.svc.EnsureUserQuotaNotification(ctx, "u"); err == nil {
		t.Fatal("expected rollback")
	}
	assertCount(0, "quota_notification_episodes")
	assertCount(0, "notifications")
	exec("ALTER TABLE notification_outbox DROP CONSTRAINT simulate_failure")
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() { defer wg.Done(); ([]*NotificationWorker{a, b})[i%2].check(ctx) }()
	}
	wg.Wait()
	assertCount(1, "quota_notification_episodes")
	assertCount(2, "notifications")
	assertCount(1, "notification_outbox")
	must(repo.MarkAllReadForUser(ctx, "u"))
	exec("UPDATE users SET used_space=810 WHERE id='u'")
	syncUser()
	assertCount(1, "notifications WHERE recipient_user_id='u' AND read_at IS NOT NULL AND content LIKE '%81.00%'")
	deliver := func(w *NotificationWorker, want bool) {
		t.Helper()
		got, err := w.deliverOne(ctx)
		must(err)
		if got != want {
			t.Fatalf("deliverOne()=%v want %v", got, want)
		}
	}
	deliver(a, true)
	deliver(b, false)
	assertCount(1, "notification_outbox WHERE status='pending' AND attempts=1 AND available_at>now()")
	exec("UPDATE notification_outbox SET available_at=now()")
	stale, err := repo.ClaimNotification(ctx, time.Minute)
	must(err)
	if stale == nil {
		t.Fatal("missing claim")
	}
	deliver(b, false)
	exec("UPDATE notification_outbox SET available_at=now()")
	node.reject = false
	deliver(b, true)
	must(repo.FinishNotification(ctx, stale, "late_failure"))
	if len(node.seen) != 2 || node.seen[0] != node.seen[1] {
		t.Fatalf("event IDs changed: %v", node.seen)
	}
	assertCount(1, "notification_outbox WHERE status='published' AND payload IS NULL")
	exec("UPDATE users SET used_space=1000 WHERE id='u'")
	syncUser()
	assertCount(2, "notifications WHERE severity='error' AND expires_at IS NULL AND read_at IS NULL")
	exec("UPDATE notification_outbox SET attempts=7 WHERE status='pending'")
	node.reject = true
	deliver(a, true)
	n, err := repo.RetryFailedNotifications(ctx, false)
	must(err)
	if n != 1 {
		t.Fatalf("retry preview=%d", n)
	}
	assertCount(1, "notification_outbox WHERE status='failed'")
	n, err = repo.RetryFailedNotifications(ctx, true)
	must(err)
	if n != 1 {
		t.Fatal("expected one retry")
	}
	exec("UPDATE users SET quota=0 WHERE id='u'")
	priorCalls := len(node.seen)
	deliver(b, true)
	if len(node.seen) != priorCalls {
		t.Fatal("sent stale email after recovery")
	}
	b.check(ctx, "u")
	assertCount(0, "quota_notification_episodes")
	assertCount(0, "notifications WHERE expires_at IS NULL")
	assertCount(1, "notification_outbox WHERE status='cancelled' AND payload IS NULL")
	// No inbox row to dedupe against. Restart and repeated reads must still enqueue once.
	must(repo.SetPreference(ctx, "u", "quota", false))
	exec("UPDATE users SET quota=1000, used_space=840 WHERE id='u'")
	b.check(ctx, "v")
	assertCount(0, "quota_notification_episodes")
	b.check(ctx, "u", "u")
	assertCount(1, "quota_notification_episodes")
	newWorker().check(ctx)
	syncUser()
	assertCount(1, "notification_outbox WHERE status='pending'")
	assertCount(0, "notifications WHERE recipient_user_id='u' AND expires_at IS NULL")
	must(repo.SetPreference(ctx, "u", "quota", true))
	syncUser()
	assertCount(1, "notifications WHERE recipient_user_id='u' AND expires_at IS NULL")
	assertCount(1, "notification_outbox WHERE status='pending'")
	// Simulate upgrading an older database with a live, read warning.
	exec("DELETE FROM quota_notification_episodes")
	exec("DELETE FROM notification_outbox")
	must(repo.MarkAllReadForUser(ctx, "u"))
	syncUser()
	assertCount(0, "notification_outbox")
	assertCount(1, "notifications WHERE recipient_user_id='u' AND expires_at IS NULL AND read_at IS NOT NULL")
}

func TestNotificationPostgresShare(t *testing.T) {
	db := notificationTestDB(t)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO users(id,username,directory,wallet_address) VALUES ('sender','sender','s','w1'),('u','u','u','w2'),('v','v','v','w3')`)
	exec(`INSERT INTO address_groups(id,user_id,name) VALUES ('g','sender','g')`)
	exec(`INSERT INTO group_members(id,user_id,group_id,name,wallet_address) VALUES ('m','sender','g','member','W2')`)
	repo := repository.NewPostgresNotificationRepository(db)
	shares := repository.NewPostgresUserShareRepository(db)
	svc := NewNotificationService(repo, nil, zap.NewNop())
	create := func(audience repository.UserShareAudience) string {
		item := shareuser.NewInternalShareItem("sender", "sender", "/dir", "dir", true, "R", nil)
		if err := shares.CreateWithAudiences(ctx, item, []repository.UserShareAudience{audience}); err != nil {
			t.Fatal(err)
		}
		svc.NotifyShareCreated(ctx, &user.User{ID: "sender"}, item.ID, "dir", "/dir", []repository.UserShareAudience{{TargetUserID: "u"}}, false)
		return item.ID
	}
	assertVisible := func(want int) {
		t.Helper()
		n, err := repo.UnreadCountForUser(ctx, "u")
		if err != nil || n != want {
			t.Fatalf("unread=%d want=%d err=%v", n, want, err)
		}
		rows, err := repo.ListForUser(ctx, "u", 20)
		if err != nil || len(rows) != want {
			t.Fatalf("visible=%d want=%d err=%v", len(rows), want, err)
		}
	}
	if err := repo.Create(ctx, notification.New(notification.CreateInput{RecipientRole: "user", RecipientUserID: "u", Type: "system"})); err != nil {
		t.Fatal(err)
	}
	direct := repository.UserShareAudience{AudienceType: "user", TargetUserID: "u"}
	id := create(direct)
	create(repository.UserShareAudience{AudienceType: "group", SourceGroupID: "g"})
	all := create(repository.UserShareAudience{AudienceType: "all_users"})
	assertVisible(4)
	exec("DELETE FROM group_members WHERE id='m'")
	assertVisible(3)
	exec("UPDATE internal_share_grants SET expires_at=now() WHERE id=$1", all)
	assertVisible(2)
	if err := shares.DeleteByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	assertVisible(1)
	create(direct)
	assertVisible(2)
	for _, tc := range []struct {
		apply bool
		want  int64
	}{{false, 3}, {true, 3}, {true, 0}} {
		n, err := repo.ExpireStaleShares(ctx, tc.apply)
		if err != nil || n != tc.want {
			t.Fatalf("cleanup(%v)=%d want=%d err=%v", tc.apply, n, tc.want, err)
		}
	}
	assertVisible(2)
	if err := shares.DeletePathsForOwner(ctx, "sender", "/dir"); err != nil {
		t.Fatal(err)
	}
	assertVisible(1)
	// Do not hide or expire a legacy message with no link to a grant.
	if err := repo.Create(ctx, notification.New(notification.CreateInput{RecipientRole: "user", RecipientUserID: "u", Type: "share"})); err != nil {
		t.Fatal(err)
	}
	assertVisible(2)
	if n, err := repo.ExpireStaleShares(ctx, true); err != nil || n != 1 {
		t.Fatalf("cleanup after directory deletion=%d want=1 err=%v", n, err)
	}
	assertVisible(2)
}
