package handler

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/yeying-community/warehouse/internal/infrastructure/config"
)

func TestNormalizePersonalPrefixes(t *testing.T) {
	got, valid := normalizePersonalPrefixes([]string{"/personal/research/", "/personal/archive"})
	if !valid {
		t.Fatal("expected valid personal directories")
	}
	want := []string{"/personal/archive", "/personal/research"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalizePersonalPrefixes() = %#v, want %#v", got, want)
	}

	for _, paths := range [][]string{
		{"/personal/research", "/personal/research/child"},
		{"/personal/research/../private"},
		{"/apps/knowledge"},
		{"/personal//research"},
	} {
		if _, valid := normalizePersonalPrefixes(paths); valid {
			t.Errorf("normalizePersonalPrefixes(%#v) unexpectedly succeeded", paths)
		}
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

func TestIntegrationCreateRequiresClientAuthentication(t *testing.T) {
	handler := &IntegrationHandler{config: &config.Config{}}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/public/integrations/authorizations", nil)
	response := httptest.NewRecorder()
	handler.HandleCreate(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusUnauthorized)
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
