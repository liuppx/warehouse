package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yeying-community/warehouse/internal/domain/notification"
	"github.com/yeying-community/warehouse/internal/domain/user"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
)

func TestNotificationServiceEnsuresPendingGroupInviteForCurrentUser(t *testing.T) {
	ctx := context.Background()
	groupRepo := newFakeGroupRepository()
	notificationRepo := newFakeNotificationRepository()
	userRepo := newTestUserRepo()
	svc := NewNotificationService(notificationRepo, userRepo, nil)
	svc.SetGroupRepository(groupRepo)
	groupSvc := NewGroupService(groupRepo, userRepo)
	groupSvc.SetNotificationService(svc)

	owner := &user.User{ID: "owner-user", Username: "owner", WalletAddress: "0x1111111111111111111111111111111111111111"}
	invited := &user.User{ID: "invited-user", Username: "invited", WalletAddress: "0x9AdD99615252CaF379030d8966965BD9e5D80157"}
	if err := userRepo.Save(ctx, owner); err != nil {
		t.Fatalf("Save(owner) error = %v", err)
	}
	if err := userRepo.Save(ctx, invited); err != nil {
		t.Fatalf("Save(invited) error = %v", err)
	}

	grp, err := groupSvc.CreateGroup(ctx, owner, "test_01")
	if err != nil {
		t.Fatalf("CreateGroup() error = %v", err)
	}
	member, err := groupSvc.CreateMember(ctx, owner, CreateMemberInput{
		Target:  strings.ToLower(invited.WalletAddress),
		GroupID: grp.ID,
	})
	if err != nil {
		t.Fatalf("CreateMember() error = %v", err)
	}

	count, err := svc.UnreadCountForCurrentUser(ctx, invited, false)
	if err != nil {
		t.Fatalf("UnreadCountForCurrentUser() error = %v", err)
	}
	if count != 1 {
		t.Fatalf("UnreadCountForCurrentUser() = %d, want 1", count)
	}

	items, err := svc.ListForCurrentUser(ctx, invited, false, 20)
	if err != nil {
		t.Fatalf("ListForCurrentUser() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("ListForCurrentUser() returned %d items, want 1", len(items))
	}
	item := items[0]
	if item.Type != notification.TypeGroupInvite {
		t.Fatalf("notification type = %q, want %q", item.Type, notification.TypeGroupInvite)
	}
	if item.ActionURL != "#group-invite:"+member.ID {
		t.Fatalf("notification action URL = %q, want invite member action", item.ActionURL)
	}
	if !strings.Contains(item.Content, "test_01") {
		t.Fatalf("notification content = %q, want group name", item.Content)
	}
	if !strings.Contains(item.Content, owner.Username) {
		t.Fatalf("notification content = %q, want inviter username", item.Content)
	}
}

func TestNotificationServiceDismissesInviteAfterApproveAndReject(t *testing.T) {
	ctx := context.Background()
	for _, accepted := range []bool{true, false} {
		t.Run(map[bool]string{true: "approve", false: "reject"}[accepted], func(t *testing.T) {
			groupRepo := newFakeGroupRepository()
			notificationRepo := newFakeNotificationRepository()
			userRepo := newTestUserRepo()
			svc := NewNotificationService(notificationRepo, userRepo, nil)
			svc.SetGroupRepository(groupRepo)
			groupSvc := NewGroupService(groupRepo, userRepo)
			groupSvc.SetNotificationService(svc)

			owner := &user.User{ID: "owner-user", Username: "owner", WalletAddress: "0x1111111111111111111111111111111111111111"}
			invited := &user.User{ID: "invited-user", Username: "invited", WalletAddress: "0x2222222222222222222222222222222222222222"}
			_ = userRepo.Save(ctx, owner)
			_ = userRepo.Save(ctx, invited)
			grp, _ := groupSvc.CreateGroup(ctx, owner, "team")
			member, err := groupSvc.CreateMember(ctx, owner, CreateMemberInput{Target: invited.WalletAddress, GroupID: grp.ID})
			if err != nil {
				t.Fatalf("CreateMember() error = %v", err)
			}
			if _, err := svc.UnreadCountForUser(ctx, invited); err != nil {
				t.Fatalf("UnreadCountForUser() error = %v", err)
			}
			if accepted {
				err = groupSvc.ApproveMember(ctx, invited, member.ID, invited.Username)
			} else {
				err = groupSvc.RejectMember(ctx, invited, member.ID)
			}
			if err != nil {
				t.Fatalf("respond invite error = %v", err)
			}
			items, err := svc.ListForUser(ctx, invited, 20)
			if err != nil {
				t.Fatalf("ListForUser() error = %v", err)
			}
			if len(items) != 0 {
				t.Fatalf("ListForUser() returned %d active notifications, want 0", len(items))
			}
		})
	}
}

func TestNotificationServicePublishesQuotaEmailToNode(t *testing.T) {
	ctx := context.Background()
	notificationRepo := newFakeNotificationRepository()
	userRepo := newTestUserRepo()
	svc := NewNotificationService(notificationRepo, userRepo, nil)
	svc.SetQuotaEmailEnabled(true)

	u := &user.User{
		ID:            "1001",
		Username:      "alice",
		IdentityDID:   "did:yeying:wid_1234567890123456789012",
		WalletAddress: "0x1111111111111111111111111111111111111111",
		Quota:         10 * 1024 * 1024 * 1024,
		UsedSpace:     11 * 1024 * 1024 * 1024,
	}
	if err := notificationRepo.check(ctx, svc, u, u.Quota, u.UsedSpace); err != nil {
		t.Fatalf("EnsureUserQuotaNotification() error = %v", err)
	}
	if len(notificationRepo.events) != 1 {
		t.Fatalf("published events = %d, want 1", len(notificationRepo.events))
	}
	event := notificationRepo.events[0]
	if event.Type != "warehouse.storage.quota.warning" {
		t.Fatalf("event type = %q", event.Type)
	}
	if !strings.HasPrefix(event.EventID, "warehouse-storage-quota-1001-error-") {
		t.Fatalf("event id = %q", event.EventID)
	}
	if len(event.Recipients) != 1 || event.Recipients[0] != strings.ToLower(u.IdentityDID) {
		t.Fatalf("recipients = %#v", event.Recipients)
	}
	if event.Payload["emailTemplateId"] != "warehouse-storage-quota-warning" {
		t.Fatalf("template id = %#v", event.Payload["emailTemplateId"])
	}
	if event.Payload["usedStorage"] != "11.00" || event.Payload["storageQuota"] != "10.00" || event.Payload["remainingStorage"] != "0.00" || event.Payload["overageStorage"] != "1.00" || event.Payload["usagePercent"] != "110.00" {
		t.Fatalf("unexpected balance payload: %#v", event.Payload)
	}
	if event.Payload["accountId"] != strings.ToLower(u.IdentityDID) {
		t.Fatalf("accountId = %#v", event.Payload["accountId"])
	}
}

func TestNotificationServiceQuotaThresholdIsConfigurable(t *testing.T) {
	ctx := context.Background()
	notificationRepo := newFakeNotificationRepository()
	userRepo := newTestUserRepo()
	svc := NewNotificationService(notificationRepo, userRepo, nil)
	svc.SetQuotaNotificationThresholdPercent(80)

	u := &user.User{ID: "1002", Username: "kobofare", WalletAddress: "0x2222222222222222222222222222222222222222"}
	if err := notificationRepo.check(ctx, svc, u, 300*1024*1024, 237*1024*1024); err != nil {
		t.Fatalf("EnsureUserQuotaNotification(79%%) error = %v", err)
	}
	if len(notificationRepo.items) != 0 {
		t.Fatalf("79%% usage created %d notifications, want 0", len(notificationRepo.items))
	}
	if err := notificationRepo.check(ctx, svc, u, 300*1024*1024, 240*1024*1024); err != nil {
		t.Fatalf("EnsureUserQuotaNotification(80%%) error = %v", err)
	}
	if len(notificationRepo.items) != 1 {
		t.Fatalf("80%% usage created %d notifications, want 1", len(notificationRepo.items))
	}
}

func TestNotificationServiceStartsNewQuotaEpisodeAfterUsageRecovers(t *testing.T) {
	ctx := context.Background()
	notificationRepo := newFakeNotificationRepository()
	userRepo := newTestUserRepo()
	svc := NewNotificationService(notificationRepo, userRepo, nil)
	svc.SetQuotaEmailEnabled(true)
	svc.SetQuotaNotificationThresholdPercent(80)

	u := &user.User{ID: "1003", Username: "alice", IdentityDID: "did:yeying:wid_1234567890123456789012", Quota: 1000}
	if err := notificationRepo.check(ctx, svc, u, u.Quota, 850); err != nil {
		t.Fatalf("first warning error = %v", err)
	}
	if err := notificationRepo.check(ctx, svc, u, u.Quota, 900); err != nil {
		t.Fatalf("sustained warning error = %v", err)
	}
	if len(notificationRepo.events) != 1 {
		t.Fatalf("sustained warning published %d events, want 1", len(notificationRepo.events))
	}
	firstEventID := notificationRepo.events[0].EventID

	if err := notificationRepo.check(ctx, svc, u, u.Quota, 790); err != nil {
		t.Fatalf("recovered usage error = %v", err)
	}
	if count, err := svc.UnreadCountForUser(ctx, u); err != nil || count != 0 {
		t.Fatalf("recovered active unread = %d, err = %v; want 0", count, err)
	}
	if err := notificationRepo.check(ctx, svc, u, u.Quota, 810); err != nil {
		t.Fatalf("second warning error = %v", err)
	}
	if len(notificationRepo.events) != 2 {
		t.Fatalf("second warning published %d events, want 2", len(notificationRepo.events))
	}
	if notificationRepo.events[1].EventID == firstEventID {
		t.Fatalf("second warning reused event id %q", firstEventID)
	}
}

func TestNotificationServicePublishesSmallQuotaEmailInMiB(t *testing.T) {
	ctx := context.Background()
	notificationRepo := newFakeNotificationRepository()
	userRepo := newTestUserRepo()
	svc := NewNotificationService(notificationRepo, userRepo, nil)
	svc.SetQuotaEmailEnabled(true)

	u := &user.User{
		ID:            "1002",
		Username:      "kobofare",
		IdentityDID:   "did:yeying:wid_oqprg0sjy7ja8fvd7dtvbg",
		WalletAddress: "0x5c7bf91c493126314bb821c123dee889ffca3932",
		Quota:         314572800,
		UsedSpace:     287961639,
	}
	if err := notificationRepo.check(ctx, svc, u, u.Quota, u.UsedSpace); err != nil {
		t.Fatalf("EnsureUserQuotaNotification() error = %v", err)
	}
	if len(notificationRepo.events) != 1 {
		t.Fatalf("published events = %d, want 1", len(notificationRepo.events))
	}
	payload := notificationRepo.events[0].Payload
	if payload["unit"] != "MiB" || payload["usedStorage"] != "274.62" || payload["storageQuota"] != "300.00" || payload["remainingStorage"] != "25.38" || payload["overageStorage"] != "0.00" || payload["usagePercent"] != "91.54" {
		t.Fatalf("unexpected quota payload: %#v", payload)
	}
}

type fakeNotificationRepository struct {
	items  []*notification.Notification
	events []NotificationEmailEvent
	state  repository.QuotaState
}

func (r *fakeNotificationRepository) check(ctx context.Context, svc *NotificationService, u *user.User, limit, used int64) error {
	snapshot := *u
	snapshot.Quota = limit
	snapshot.UsedSpace = used
	r.state.User = &snapshot
	r.state.InboxEnabled = true
	return svc.EnsureUserQuotaNotification(ctx, u.ID)
}

func (r *fakeNotificationRepository) SyncQuota(ctx context.Context, id string, build func(repository.QuotaState) repository.QuotaPlan) error {
	plan := build(r.state)
	if plan.Key != r.state.Key {
		r.DismissByActionURLForUser(ctx, id, "#quota")
		r.state.Key = plan.Key
	}
	if plan.Email != nil {
		r.events = append(r.events, *plan.Email)
	}
	if plan.Admin != nil {
		r.state.Severity = plan.Admin.Severity
	}
	return r.UpsertByDedupeKey(ctx, plan.Inbox)
}

func newFakeNotificationRepository() *fakeNotificationRepository {
	return &fakeNotificationRepository{items: make([]*notification.Notification, 0)}
}

func (r *fakeNotificationRepository) Create(_ context.Context, item *notification.Notification) error {
	r.items = append(r.items, cloneNotification(item))
	return nil
}

func (r *fakeNotificationRepository) UpsertByDedupeKey(_ context.Context, item *notification.Notification) error {
	if item == nil {
		return nil
	}
	if strings.TrimSpace(item.DedupeKey) != "" {
		for i, current := range r.items {
			if current.DedupeKey == item.DedupeKey {
				createdAt := current.CreatedAt
				r.items[i] = cloneNotification(item)
				r.items[i].ID = current.ID
				r.items[i].CreatedAt = createdAt
				return nil
			}
		}
	}
	return r.Create(context.Background(), item)
}

func (r *fakeNotificationRepository) ListForUser(_ context.Context, userID string, limit int) ([]*notification.Notification, error) {
	result := make([]*notification.Notification, 0, len(r.items))
	for _, item := range r.items {
		if item == nil || item.ExpiresAt != nil {
			continue
		}
		if item.RecipientUserID == userID || item.RecipientRole == notification.RecipientRoleAll {
			result = append(result, cloneNotification(item))
		}
	}
	if limit > 0 && len(result) > limit {
		return result[:limit], nil
	}
	return result, nil
}

func (r *fakeNotificationRepository) ListForRole(_ context.Context, role string, limit int) ([]*notification.Notification, error) {
	result := make([]*notification.Notification, 0, len(r.items))
	for _, item := range r.items {
		if item == nil || item.ExpiresAt != nil || item.RecipientRole != role {
			continue
		}
		result = append(result, cloneNotification(item))
	}
	if limit > 0 && len(result) > limit {
		return result[:limit], nil
	}
	return result, nil
}

func (r *fakeNotificationRepository) UnreadCountForUser(_ context.Context, userID string) (int, error) {
	count := 0
	for _, item := range r.items {
		if item == nil || item.ReadAt != nil || item.ExpiresAt != nil {
			continue
		}
		if item.RecipientUserID == userID || item.RecipientRole == notification.RecipientRoleAll {
			count++
		}
	}
	return count, nil
}

func (r *fakeNotificationRepository) UnreadCountForRole(_ context.Context, role string) (int, error) {
	count := 0
	for _, item := range r.items {
		if item != nil && item.ReadAt == nil && item.ExpiresAt == nil && item.RecipientRole == role {
			count++
		}
	}
	return count, nil
}

func (r *fakeNotificationRepository) MarkReadForUser(_ context.Context, userID string, ids []string) error {
	idSet := notificationIDSet(ids)
	now := time.Now()
	for _, item := range r.items {
		if item != nil && idSet[item.ID] && item.RecipientUserID == userID {
			item.ReadAt = &now
		}
	}
	return nil
}

func (r *fakeNotificationRepository) MarkAllReadForUser(_ context.Context, userID string) error {
	now := time.Now()
	for _, item := range r.items {
		if item != nil && item.RecipientUserID == userID {
			item.ReadAt = &now
		}
	}
	return nil
}

func (r *fakeNotificationRepository) DismissByActionURLForUser(_ context.Context, userID, actionURL string) error {
	now := time.Now()
	for _, item := range r.items {
		if item != nil && item.RecipientUserID == userID && item.ActionURL == actionURL {
			item.ReadAt = &now
			item.ExpiresAt = &now
		}
	}
	return nil
}

func (r *fakeNotificationRepository) MarkReadForRole(_ context.Context, role string, ids []string) error {
	idSet := notificationIDSet(ids)
	now := time.Now()
	for _, item := range r.items {
		if item != nil && idSet[item.ID] && item.RecipientRole == role {
			item.ReadAt = &now
		}
	}
	return nil
}

func (r *fakeNotificationRepository) MarkAllReadForRole(_ context.Context, role string) error {
	now := time.Now()
	for _, item := range r.items {
		if item != nil && item.RecipientRole == role {
			item.ReadAt = &now
		}
	}
	return nil
}

func (r *fakeNotificationRepository) GetPreferences(context.Context, string) ([]notification.Preference, error) {
	return nil, nil
}

func (r *fakeNotificationRepository) SetPreference(context.Context, string, string, bool) error {
	return nil
}

func cloneNotification(item *notification.Notification) *notification.Notification {
	if item == nil {
		return nil
	}
	copied := *item
	return &copied
}

func notificationIDSet(ids []string) map[string]bool {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

func TestQuotaPlanSeparatesInboxAndEmail(t *testing.T) {
	svc := NewNotificationService(newFakeNotificationRepository(), nil, nil)
	svc.SetQuotaEmailEnabled(true)
	state := repository.QuotaState{User: &user.User{ID: "u", WalletAddress: "wallet", Quota: 100, UsedSpace: 80}}
	first := svc.planQuota(state)
	if first.Inbox != nil || first.Email == nil || first.Admin == nil || first.Key == "" {
		t.Fatal("inbox preference affected independent email or admin alert")
	}
	state.Key, state.Severity = first.Key, first.Admin.Severity
	for _, enabled := range []bool{false, true, false} {
		state.InboxEnabled = enabled
		next := svc.planQuota(state)
		if (next.Inbox != nil) != enabled || next.Email != nil || next.Key != first.Key {
			t.Fatal("inbox preference change restarted an existing episode")
		}
	}
	state.User.UsedSpace = 100
	over := svc.planQuota(state)
	if over.Key == first.Key || over.Email == nil || over.Admin.Severity != "error" {
		t.Fatal("missing escalation")
	}
	svc.SetQuotaEmailEnabled(false)
	if svc.planQuota(state).Email != nil {
		t.Fatal("queued event despite disabled Node delivery")
	}
	state.User.Quota = 0
	if p := svc.planQuota(state); p.Key != "" || p.Admin != nil || p.Email != nil {
		t.Fatal("unlimited quota kept an alert")
	}
}
