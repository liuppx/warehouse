package service

import (
	"context"

	"github.com/yeying-community/warehouse/internal/domain/permission"
	"github.com/yeying-community/warehouse/internal/domain/recycle"
	"github.com/yeying-community/warehouse/internal/domain/user"
	"time"
)

type allowPermissionChecker struct{}

func (allowPermissionChecker) Check(context.Context, *user.User, string, permission.Operation) error {
	return nil
}

type testUserRepo struct {
	byID       map[string]*user.User
	byUsername map[string]*user.User
}

func newTestUserRepo() *testUserRepo {
	return &testUserRepo{byID: make(map[string]*user.User), byUsername: make(map[string]*user.User)}
}

func (r *testUserRepo) FindByUsername(_ context.Context, username string) (*user.User, error) {
	if value, ok := r.byUsername[username]; ok {
		copy := *value
		return &copy, nil
	}
	return nil, user.ErrUserNotFound
}
func (*testUserRepo) FindByWalletAddress(context.Context, string) (*user.User, error) {
	return nil, user.ErrUserNotFound
}
func (*testUserRepo) FindByEmail(context.Context, string) (*user.User, error) {
	return nil, user.ErrUserNotFound
}
func (r *testUserRepo) FindByID(_ context.Context, id string) (*user.User, error) {
	if value, ok := r.byID[id]; ok {
		copy := *value
		return &copy, nil
	}
	return nil, user.ErrUserNotFound
}
func (r *testUserRepo) Save(_ context.Context, value *user.User) error {
	copy := *value
	r.byID[copy.ID] = &copy
	r.byUsername[copy.Username] = &copy
	return nil
}
func (*testUserRepo) Delete(context.Context, string) error { return nil }
func (r *testUserRepo) List(context.Context) ([]*user.User, error) {
	users := make([]*user.User, 0, len(r.byID))
	for _, value := range r.byID {
		copy := *value
		users = append(users, &copy)
	}
	return users, nil
}
func (r *testUserRepo) UpdateUsedSpace(_ context.Context, username string, usedSpace int64) error {
	if value, ok := r.byUsername[username]; ok {
		return value.UpdateUsedSpace(usedSpace)
	}
	return user.ErrUserNotFound
}
func (r *testUserRepo) UpdateUsedSpaceDelta(_ context.Context, username string, delta int64) (int64, error) {
	if value, ok := r.byUsername[username]; ok {
		if err := value.UpdateUsedSpace(value.UsedSpace + delta); err != nil {
			return 0, err
		}
		return value.UsedSpace, nil
	}
	return 0, user.ErrUserNotFound
}
func (*testUserRepo) UpdateQuota(context.Context, string, int64) error { return nil }

type testRecycleRepo struct{ createCalls int }

func (r *testRecycleRepo) Create(context.Context, *recycle.RecycleItem) error {
	r.createCalls++
	return nil
}
func (*testRecycleRepo) GetByHash(context.Context, string) (*recycle.RecycleItem, error) {
	return nil, recycle.ErrRecycleItemNotFound
}
func (*testRecycleRepo) GetByUserID(context.Context, string) ([]*recycle.RecycleItem, error) {
	return nil, nil
}
func (*testRecycleRepo) GetByUserIDPaged(context.Context, string, int, int, string) ([]*recycle.RecycleItem, int, error) {
	return nil, 0, nil
}
func (*testRecycleRepo) DeleteByHash(context.Context, string) error   { return nil }
func (*testRecycleRepo) DeleteByUserID(context.Context, string) error { return nil }
func (*testRecycleRepo) DeleteExpiredItems(context.Context, time.Duration) (int64, error) {
	return 0, nil
}
