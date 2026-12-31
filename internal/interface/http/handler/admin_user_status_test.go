package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yeying-community/warehouse/internal/domain/user"
	"github.com/yeying-community/warehouse/internal/interface/http/middleware"
	"go.uber.org/zap"
)

type statusStore struct {
	user.Repository
	calls int
}

func (s *statusStore) SetAccountStatus(ctx context.Context, id, expected, next string, protected []string) error {
	s.calls++
	if len(protected) != 1 || protected[0] != "admin-wallet" {
		return user.ErrUserNotFound
	}
	switch id {
	case "admin":
		return user.ErrProtectedAccount
	case "changed":
		return user.ErrStatusConflict
	}
	return nil
}

func TestAdminUserStatus(t *testing.T) {
	for _, tc := range []struct {
		id, expected, next string
		code, calls        int
	}{
		{"self", "active", "disabled", 403, 0},
		{"admin", "active", "disabled", 403, 1},
		{"alice", "active", "pending_deletion", 400, 0},
		{"alice", "", "disabled", 400, 0},
		{"alice", "disabled", "deleted", 400, 0},
		{"changed", "active", "disabled", 409, 1},
		{"alice", "active", "disabled", 200, 1},
		{"alice", "disabled", "pending_deletion", 200, 1},
		{"alice", "pending_deletion", "active", 200, 1},
	} {
		repo := &statusStore{}
		h := NewAdminUserHandler(zap.NewNop(), repo, nil, "admin-wallet")
		body := `{"id":"` + tc.id + `","expected_status":"` + tc.expected + `","status":"` + tc.next + `"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users/status", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), middleware.UserContextKey, &user.User{ID: "self"}))
		w := httptest.NewRecorder()
		h.HandleStatus(w, req)
		if w.Code != tc.code || repo.calls != tc.calls {
			t.Errorf("%s: code %d calls %d, want %d/%d", body, w.Code, repo.calls, tc.code, tc.calls)
		}
	}
}
