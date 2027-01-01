package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yeying-community/warehouse/internal/domain/sharegrant"
	"github.com/yeying-community/warehouse/internal/domain/user"
)

type fakeSharedResourceGrantRepository struct {
	resource *sharegrant.Resource
	grants   []sharegrant.Grant
	err      error
}

func (r fakeSharedResourceGrantRepository) GetAccessibleGrants(context.Context, string, string) (*sharegrant.Resource, []sharegrant.Grant, error) {
	return r.resource, r.grants, r.err
}

func (r fakeSharedResourceGrantRepository) GetResourceIDByLegacyShareID(context.Context, string) (string, error) {
	if r.resource == nil {
		return "", r.err
	}
	return r.resource.ID, r.err
}

func (r fakeSharedResourceGrantRepository) ListReceivedResources(context.Context, string, time.Time) ([]sharegrant.ReceivedResource, error) {
	return nil, r.err
}

func (r fakeSharedResourceGrantRepository) MoveOwnerPaths(context.Context, string, string, string) error {
	return r.err
}

func (r fakeSharedResourceGrantRepository) DeleteOwnerPaths(context.Context, string, string) error {
	return r.err
}

func TestSharedResourceAccessServiceAuthorizesOnlyAnEffectiveAction(t *testing.T) {
	now := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	expired := now.Add(-time.Second)
	service := NewSharedResourceAccessService(fakeSharedResourceGrantRepository{
		resource: &sharegrant.Resource{ID: "resource-1"},
		grants:   []sharegrant.Grant{{Permissions: "R", Status: sharegrant.StatusActive}, {Permissions: "U", Status: sharegrant.StatusActive, ExpiresAt: &expired}},
	})
	if _, err := service.Authorize(context.Background(), "resource-1", "user-1", "read", now); err != nil {
		t.Fatalf("read authorization: %v", err)
	}
	if _, err := service.Authorize(context.Background(), "resource-1", "user-1", "update", now); err == nil {
		t.Fatal("expired update grant must be denied")
	}
}

func TestSharedResourceAccessServiceReturnsDisplayUnionSeparately(t *testing.T) {
	now := time.Now()
	service := NewSharedResourceAccessService(fakeSharedResourceGrantRepository{resource: &sharegrant.Resource{ID: "resource-1"}, grants: []sharegrant.Grant{{Permissions: "CR", Status: sharegrant.StatusActive}}})
	_, permissions, err := service.EffectivePermissions(context.Background(), "resource-1", "user-1", now)
	if err != nil || permissions != "CR" {
		t.Fatalf("EffectivePermissions() = %q, %v", permissions, err)
	}
}

func TestShareServiceResolvesReceivedResourceOwnerOnlyWithActiveReadGrant(t *testing.T) {
	creator := &user.User{ID: "recipient-1"}
	service := &ShareService{sharedResourceAccess: NewSharedResourceAccessService(fakeSharedResourceGrantRepository{
		resource: &sharegrant.Resource{ID: "resource-1", OwnerUserID: "owner-1"},
		grants:   []sharegrant.Grant{{Permissions: "R", Status: sharegrant.StatusActive}},
	})}

	ownerID, err := service.ReceivedResourceOwner(context.Background(), creator, "resource-1")
	if err != nil || ownerID != "owner-1" {
		t.Fatalf("ReceivedResourceOwner() = %q, %v", ownerID, err)
	}

	service.sharedResourceAccess = NewSharedResourceAccessService(fakeSharedResourceGrantRepository{
		resource: &sharegrant.Resource{ID: "resource-1", OwnerUserID: "owner-1"},
		grants:   []sharegrant.Grant{{Permissions: "R", Status: "revoked"}},
	})
	if ownerID, err := service.ReceivedResourceOwner(context.Background(), creator, "resource-1"); err == nil || ownerID != "" {
		t.Fatalf("revoked grant resolved an owner: %q, %v", ownerID, err)
	}
}

func TestShareServiceDoesNotConvertGrantRepositoryFailureIntoPermissionDenial(t *testing.T) {
	repositoryErr := errors.New("database unavailable")
	service := &ShareService{sharedResourceAccess: NewSharedResourceAccessService(fakeSharedResourceGrantRepository{err: repositoryErr})}
	_, err := service.ReceivedResourceOwner(context.Background(), &user.User{ID: "recipient-1"}, "resource-1")
	if !errors.Is(err, repositoryErr) || errors.Is(err, ErrReceivedResourceForbidden) {
		t.Fatalf("repository failure was misclassified: %v", err)
	}
}
