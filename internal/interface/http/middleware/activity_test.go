package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yeying-community/warehouse/internal/domain/auth"
	"github.com/yeying-community/warehouse/internal/domain/user"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type activitySpy struct {
	user.Repository
	events []user.ActivityKind
	status string
}

func (s *activitySpy) RecordActivity(_ context.Context, _ string, kind user.ActivityKind) error {
	s.events = append(s.events, kind)
	return nil
}
func (s *activitySpy) Name() string       { return "activity-test" }
func (s *activitySpy) CanHandle(any) bool { return true }
func (s *activitySpy) Authenticate(context.Context, any) (*user.User, error) {
	return &user.User{ID: "test", AccountStatus: s.status}, nil
}

func TestAuthenticatedActivity(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		status       int
		tool, s3     bool
		want         []user.ActivityKind
	}{
		{"GET", "/dav/personal/doc", 200, false, false, []user.ActivityKind{user.BusinessActivity}},
		{"PUT", "/dav/personal/notifications/stream", 201, false, false, []user.ActivityKind{user.StorageWrite}},
		{"PUT", "/dav/personal/doc", 403, false, false, nil},
		{"MKCOL", "/dav/personal/doc", 201, false, false, []user.ActivityKind{user.StorageWrite}},
		{"GET", "/api/v1/public/notifications/unread-count", 200, false, false, nil},
		{"GET", "/api/v1/public/notifications/stream", 200, false, false, nil},
		{"POST", "/api/v1/public/tools/warehouse/call", 200, true, false, []user.ActivityKind{user.StorageWrite}},
		{"POST", "/api/v1/public/share/user/folder", 200, false, false, []user.ActivityKind{user.StorageWrite}},
		{"GET", "/api/v1/public/share/resource/download", 206, false, false, []user.ActivityKind{user.BusinessActivity}},
		{"GET", "/personal/object", 200, false, true, []user.ActivityKind{user.BusinessActivity}},
		{"POST", "/personal/a?uploadId=123", 200, false, true, []user.ActivityKind{user.StorageWrite}},
		{"PUT", "/personal/a?uploadId=123&partNumber=1", 200, false, true, []user.ActivityKind{user.BusinessActivity}},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			spy := &activitySpy{}
			TrackActivity(httptest.NewRecorder(), httptest.NewRequest(tc.method, tc.path, nil), spy, "test", zap.NewNop(), tc.s3, func(w http.ResponseWriter, r *http.Request) {
				if tc.tool {
					MarkStorageWrite(r.Context())
				}
				w.WriteHeader(tc.status)
			})
			if len(spy.events) != len(tc.want) || len(tc.want) > 0 && spy.events[0] != tc.want[0] {
				t.Fatalf("got %v want %v", spy.events, tc.want)
			}
		})
	}
}

func TestDisableRejectsExistingAuthorization(t *testing.T) {
	for _, status := range []string{user.AccountDisabled, user.AccountPendingDeletion} {
		spy := &activitySpy{status: status}
		m := NewAuthMiddleware([]auth.Authenticator{spy}, true, "/dav", zap.NewNop())
		m.ActivityRepository = spy
		req := httptest.NewRequest("GET", "/dav/personal/file", nil)
		req.Header.Set("Authorization", "Bearer test-token")
		w := httptest.NewRecorder()
		m.Handle(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("disabled account reached handler") })).ServeHTTP(w, req)
		if w.Code != 403 || len(spy.events) != 0 {
			t.Fatalf("got %d events %v", w.Code, spy.events)
		}
	}
}

func TestShareDeriveAuthenticationFailureIsAudited(t *testing.T) {
	core, observed := observer.New(zap.InfoLevel)
	m := NewAuthMiddleware(nil, true, "/dav", zap.New(core))
	m.APIErrorResponses = true
	request := httptest.NewRequest(http.MethodPost, PublicShareFromResourcePath, nil)
	request.Header.Set("X-Request-ID", "public-share-auth-audit")
	response := httptest.NewRecorder()
	RequestIDMiddleware(m.Handle(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("unauthenticated request reached handler") }))).ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized || !strings.Contains(response.Body.String(), `"code":"UNAUTHORIZED"`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	for _, entry := range observed.All() {
		fields := entry.ContextMap()
		if fields["event"] == "public_share.links.derive" && fields["outcome"] == "unauthorized" && fields["status"] == int64(http.StatusUnauthorized) && fields["request_id"] == "public-share-auth-audit" {
			return
		}
	}
	t.Fatal("unauthenticated link derivation attempt was not audited")
}

func TestRecoveryUsesCommunityAPIErrorContractForShareDerive(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, PublicShareFromResourcePath, nil)
	request.Header.Set("X-Request-ID", "public-share-panic")
	response := httptest.NewRecorder()
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("sensitive internal detail") })
	RequestIDMiddleware(NewRecoveryMiddleware(zap.NewNop()).Handle(next)).ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var body struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("error response is not JSON: %v", err)
	}
	if body.Code != "INTERNAL_ERROR" || body.Message != "internal server error" || body.RequestID != "public-share-panic" || strings.Contains(response.Body.String(), "sensitive internal detail") {
		t.Fatalf("unexpected recovery response: %+v body=%s", body, response.Body.String())
	}
}
