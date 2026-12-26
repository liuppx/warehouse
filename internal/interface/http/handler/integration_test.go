package handler

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/yeying-community/warehouse/internal/application/service"
	"github.com/yeying-community/warehouse/internal/domain/user"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/interface/http/middleware"
)

func TestNormalizeAssetPrefixes(t *testing.T) {
	got, valid := normalizeAssetPrefixes([]string{"/services/reporting/", "/apps/demo/", "/personal/archive"})
	if !valid {
		t.Fatal("expected valid asset directories")
	}
	want := []string{"/apps/demo", "/personal/archive", "/services/reporting"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalizeAssetPrefixes() = %#v, want %#v", got, want)
	}

	for _, paths := range [][]string{
		{"/personal/research", "/personal/research/child"},
		{"/personal/research/../private"},
		{"/personal"},
		{"/apps"},
		{"/unknown/research"},
		{"/services"},
		{"/personal//research"},
		{"/apps/example/./docs"},
		{"/services/report", "/services/report/"},
		{"/apps/demo/child", "/apps/demo"},
		{"apps/demo"}, {"//services/demo"}, {"/services/demo\\docs"},
	} {
		if _, valid := normalizeAssetPrefixes(paths); valid {
			t.Errorf("normalizeAssetPrefixes(%#v) unexpectedly succeeded", paths)
		}
	}
}

func TestValidateUserPathsSupportsEveryAssetSpace(t *testing.T) {
	objects := service.NewObjectService(t.TempDir())
	owner := user.NewUser("alice", "alice")
	owner.Permissions = user.FullPermissions()
	fixtures := []struct{ bucket, key, prefix string }{
		{"personal", "research/source.md", "/personal/research"},
		{"apps", "demo/source.md", "/apps/demo"},
		{"services", "reporting/source.md", "/services/reporting"},
	}
	for _, fixture := range fixtures {
		if _, err := objects.PutForUser(context.Background(), owner, fixture.bucket, fixture.key, strings.NewReader("fixture")); err != nil {
			t.Fatalf("seed %s asset: %v", fixture.bucket, err)
		}
	}
	handler := &IntegrationHandler{config: config.DefaultConfig(), objects: objects}
	for _, fixture := range fixtures {
		t.Run(fixture.bucket, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/approve", nil)
			rec := httptest.NewRecorder()
			if !handler.validateUserPaths(rec, req, owner, []string{fixture.prefix}, []string{"asset:read", "asset:write"}) {
				t.Fatalf("expected user-owned %s path to be authorized, response=%d %s", fixture.bucket, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestValidateUserPathsEnforcesAppScopePerGrantedScope(t *testing.T) {
	objects := service.NewObjectService(t.TempDir())
	owner := user.NewUser("alice", "alice")
	owner.Permissions = user.FullPermissions()
	if _, err := objects.PutForUser(context.Background(), owner, "apps", "demo/source.md", strings.NewReader("fixture")); err != nil {
		t.Fatalf("seed app asset: %v", err)
	}
	cfg := config.DefaultConfig()
	cfg.Web3.UCAN.RequiredResource = "app:*"
	cfg.Web3.UCAN.RequiredAction = "read,write"
	cfg.Web3.UCAN.AppScope.PathPrefix = "/apps"
	handler := &IntegrationHandler{config: cfg, objects: objects}
	ctx := middleware.WithUcanContext(context.Background(), &middleware.UcanContext{
		HasAppCaps: true,
		AppCaps:    map[string][]string{"demo": {"read"}},
	})
	req := httptest.NewRequest(http.MethodPost, "/approve", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	if handler.validateUserPaths(rec, req, owner, []string{"/apps/demo"}, []string{"asset:read", "asset:write"}) {
		t.Fatal("expected app UCAN read-only capability to reject an asset:write grant")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d body=%s, want 403", rec.Code, rec.Body.String())
	}

	for _, prefix := range []string{"/apps/other", "/personal/research", "/services/reporting"} {
		rec = httptest.NewRecorder()
		if handler.validateUserPaths(rec, req, owner, []string{prefix}, []string{"asset:read"}) || rec.Code != http.StatusForbidden {
			t.Fatalf("expected app scope to reject %s with 403, got %d", prefix, rec.Code)
		}
	}
	rec = httptest.NewRecorder()
	if !handler.validateUserPaths(rec, req, owner, []string{"/apps/demo"}, []string{"asset:read"}) {
		t.Fatalf("expected app UCAN read capability to allow asset:read, response=%d %s", rec.Code, rec.Body.String())
	}
}

func TestCallbackURLKeepsCodeAndStateOutOfRequestURL(t *testing.T) {
	redirect := callbackURL("https://knowledge.example/warehouse/authorize/callback", "opaque-state", "access_denied")
	parsed, err := url.Parse(redirect)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.RawQuery != "" {
		t.Fatalf("callback URL query must be empty, got %q", parsed.RawQuery)
	}
	fragment, err := url.ParseQuery(parsed.Fragment)
	if err != nil {
		t.Fatal(err)
	}
	if fragment.Get("state") != "opaque-state" || fragment.Get("error") != "access_denied" {
		t.Fatalf("callback URL fragment = %q", parsed.Fragment)
	}
}

func TestIntegrationCreateRequiresIdempotencyKey(t *testing.T) {
	handler := &IntegrationHandler{config: &config.Config{}}
	request := httptest.NewRequest(http.MethodPost, "/api/v2/public/integrations/authorizations", nil)
	response := httptest.NewRecorder()
	handler.HandleCreate(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusBadRequest)
	}
}

func TestAuthorizationViewSurvivesRemovedClientRegistration(t *testing.T) {
	handler := &IntegrationHandler{config: &config.Config{}}
	view := handler.authorizationView(&integrationAuthorization{ID: "war_test", ClientID: "knowledge", Status: "revoked"})
	if view["clientName"] != "knowledge" {
		t.Fatalf("clientName = %#v, want client ID fallback", view["clientName"])
	}
}

func TestIntegrationExchangeReplayRequiresActiveUnexpiredAuthorization(t *testing.T) {
	now := time.Now()
	item := &integrationAuthorization{
		Status:                     "active",
		AccessExpiresAt:            sql.NullTime{Time: now.Add(time.Hour), Valid: true},
		ExchangeIdempotencyHash:    sql.NullString{String: "key-hash", Valid: true},
		ExchangeRequestHash:        sql.NullString{String: "request-hash", Valid: true},
		ExchangeResponseCiphertext: sql.NullString{String: "ciphertext", Valid: true},
		ExchangeResponseExpiresAt:  sql.NullTime{Time: now.Add(time.Minute), Valid: true},
	}
	if !integrationExchangeReplayAllowed(item, "key-hash", "request-hash", now) {
		t.Fatal("expected active authorization replay to be available")
	}
	item.Status = "revoked"
	if integrationExchangeReplayAllowed(item, "key-hash", "request-hash", now) {
		t.Fatal("revoked authorization must not replay a credential secret")
	}
	item.Status = "active"
	item.AccessExpiresAt.Time = now
	if integrationExchangeReplayAllowed(item, "key-hash", "request-hash", now) {
		t.Fatal("expired authorization must not replay a credential secret")
	}
}

func TestRegistrationRequiresPublishedAppAndExactCallback(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Integrations.ExchangeMasterKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	h, err := NewIntegrationHandler(cfg, &sql.DB{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	const registration = `{"code":0,"data":{"appId":"demo","appName":"Demo","clientType":"web","redirectUri":"https://demo.example/callback","isOnline":true}}`
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"valid", registration, 200},
		{"unpublished", strings.Replace(registration, "true", "false", 1), 403},
		{"old node", strings.Replace(registration, `,"isOnline":true`, "", 1), 503},
		{"callback changed", strings.Replace(registration, "/callback", "/other", 1), 403},
		{"wrong application", strings.Replace(registration, `"demo"`, `"wrong"`, 1), 403},
		{"registry failure", "{}", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(tc.body)) }))
			defer server.Close()
			cfg.Identity.NodeURL = server.URL
			rec := httptest.NewRecorder()
			_, ok := h.registeredApp(rec, httptest.NewRequest("POST", "/", nil), "demo", "https://demo.example/callback")
			if rec.Code != tc.want || ok != (tc.want == 200) {
				t.Fatalf("got %d, want %d", rec.Code, tc.want)
			}
		})
	}
}
