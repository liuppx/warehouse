package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yeying-community/warehouse/internal/application/service"
	domainauth "github.com/yeying-community/warehouse/internal/domain/auth"
	"github.com/yeying-community/warehouse/internal/domain/user"
	"github.com/yeying-community/warehouse/internal/infrastructure/auth"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/database"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
	"github.com/yeying-community/warehouse/internal/interface/http/middleware"
	"go.uber.org/zap/zaptest"
)

func integrationTestDatabase(t *testing.T) *database.PostgresDB {
	t.Helper()
	dsn := os.Getenv("WAREHOUSE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set WAREHOUSE_TEST_DATABASE_URL to an isolated PostgreSQL test database")
	}
	u, err := url.Parse(dsn)
	if err != nil || !strings.HasSuffix(u.Path, "_test") {
		t.Fatal("expected a PostgreSQL URL with a database name ending in _test")
	}
	schema := "integration_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	query := u.Query()
	query.Set("search_path", schema)
	query.Set("timezone", "Asia/Shanghai")
	u.RawQuery = query.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err = db.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Error(err)
		}
	})
	pg := &database.PostgresDB{DB: db}
	if err := pg.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return pg
}

// Run the real PostgreSQL migrations, authorization handlers and Tool authentication.
// The Node registry and the logged-in Warehouse browser identity are fixtures.
func TestCommunityAuthorizationPostgres(t *testing.T) {
	pg := integrationTestDatabase(t)
	users, err := repository.NewPostgresUserRepository(pg)
	if err != nil {
		t.Fatal(err)
	}
	owner := user.NewUser("alice", "alice")
	owner.Permissions = user.FullPermissions()
	if err := users.Save(t.Context(), owner); err != nil {
		t.Fatal(err)
	}
	secondOwner := user.NewUser("bob", "bob")
	secondOwner.Permissions = user.FullPermissions()
	if err := users.Save(t.Context(), secondOwner); err != nil {
		t.Fatal(err)
	}
	objects := service.NewObjectService(t.TempDir())
	if _, err := objects.PutForUser(t.Context(), secondOwner, "personal", "demo/docs/bob.md", strings.NewReader("bob")); err != nil {
		t.Fatal(err)
	}
	for _, bucket := range []string{"personal", "apps", "services"} {
		for _, key := range []string{"demo/docs/file.md", "demo/docs2/private.md"} {
			if _, err := objects.PutForUser(t.Context(), owner, bucket, key, strings.NewReader("test")); err != nil {
				t.Fatal(err)
			}
		}
	}
	cfg := config.DefaultConfig()
	cfg.Security.BehindProxy = true
	cfg.Integrations.ExchangeMasterKey = base64.StdEncoding.EncodeToString(make([]byte, 32))
	type app struct {
		ID, Name, Callback string
		Scopes             []string
	}
	clients := []app{
		{"knowledge", "Knowledge", "https://knowledge.example/callback", []string{"asset:read", "asset:write"}},
		{"chat-example", "Chat", "https://chat.example/callback", []string{"asset:read"}},
	}
	var offline atomic.Bool
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ AppID, RedirectURI, ClientType string }
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/public/identity/authorize/validate" || json.NewDecoder(r.Body).Decode(&request) != nil || request.ClientType != "web" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected registry request")
			w.WriteHeader(400)
			return
		}
		for _, client := range clients {
			if request.AppID == client.ID && request.RedirectURI == client.Callback {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
					"appId": client.ID, "appName": client.Name, "clientType": "web", "redirectUri": client.Callback, "isOnline": !offline.Load(),
				}})
				return
			}
		}
		w.WriteHeader(401)
	}))
	defer node.Close()
	cfg.Identity.NodeURL = node.URL
	logger := zaptest.NewLogger(t)
	h, err := NewIntegrationHandler(cfg, pg.DB, objects, logger)
	if err != nil {
		t.Fatal(err)
	}
	tools := NewAssetToolHandler(cfg, nil, objects, logger)
	credentialsRepo := repository.NewPostgresToolCredentialRepository(pg.DB)
	authenticator := auth.NewToolCredentialAuthenticator(users, credentialsRepo, logger)
	const base = "/api/v2/public/integrations/"
	type payload = map[string]any
	browserUser := owner
	send := func(fn http.HandlerFunc, path, client, key string, body []byte) *httptest.ResponseRecorder {
		method := http.MethodPost
		if strings.HasPrefix(path, "requests/") || (strings.HasPrefix(path, "authorizations") && path != "authorizations" && !strings.Contains(path, ":")) {
			method = http.MethodGet
		}
		req := httptest.NewRequest(method, base+path, bytes.NewReader(body))
		req.Header.Set("Idempotency-Key", key)
		if strings.HasPrefix(path, "clients/") {
			req.Header.Set("Authorization", "Bearer "+client)
		} else if client != "" {
			var fields payload
			_ = json.Unmarshal(body, &fields)
			fields["appId"] = client
			body, _ = json.Marshal(fields)
			req = httptest.NewRequest(method, base+path, bytes.NewReader(body))
			req.Header.Set("Idempotency-Key", key)
		} else {
			req = req.WithContext(context.WithValue(req.Context(), middleware.UserContextKey, browserUser))
		}
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", "warehouse.example")
		rec := httptest.NewRecorder()
		middleware.RequestIDMiddleware(fn).ServeHTTP(rec, req)
		return rec
	}
	check := func(path string, rec *httptest.ResponseRecorder, want int) payload {
		t.Helper()
		var result payload
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if rec.Code != want {
			t.Fatalf("%s status %d, code %v, want %d", path, rec.Code, result["code"], want)
		}
		if want >= 400 && (result["code"] == nil || result["request_id"] == nil || result["request_id"] == "") {
			t.Fatal("missing error metadata")
		}
		return result
	}
	call := func(fn http.HandlerFunc, path, client, key string, data payload, want int) payload {
		t.Helper()
		body, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		return check(path, send(fn, path, client, key, body), want)
	}
	for i, client := range clients {
		other := clients[1-i]
		verifier := strings.Repeat("v", 48)
		digest := sha256.Sum256([]byte(verifier))
		create := payload{"redirectUri": client.Callback, "state": strings.Repeat("s", 32),
			"codeChallenge": base64.RawURLEncoding.EncodeToString(digest[:]), "codeChallengeMethod": "S256",
			"scopes": client.Scopes, "expiresIn": 86400}
		call(h.HandleCreate, "authorizations", other.ID, "other-uri", create, 403)
		if i == 1 {
			create["scopes"] = []string{"asset:delete"}
			call(h.HandleCreate, "authorizations", client.ID, "bad-scope", create, 400)
			create["scopes"] = client.Scopes
		}
		// Both applications can reuse the same idempotency key independently.
		requested := call(h.HandleCreate, "authorizations", client.ID, "same-create-key", create, 201)
		if requested["authorizationUrl"] != "https://warehouse.example/authorize?requestid="+requested["requestId"].(string) {
			t.Fatal("authorization URL must use the forwarded browser origin")
		}
		if _, err := time.Parse(time.RFC3339, requested["maxExpiresAt"].(string)); err != nil {
			t.Fatal(err)
		}
		if repeated := call(h.HandleCreate, "authorizations", client.ID, "same-create-key", create, 201); repeated["requestId"] != requested["requestId"] || repeated["maxExpiresAt"] != requested["maxExpiresAt"] {
			t.Fatal("creation retry changed the request or expiry")
		}
		summary := call(h.HandleRequest, "requests/"+requested["requestId"].(string), "", "", nil, 200)
		if summary["clientName"] != client.Name || summary["clientId"] != client.ID || summary["state"] != nil {
			t.Fatal("wrong approval summary")
		}
		path := "authorizations/" + requested["id"].(string)
		approve := payload{"scopes": []string{"asset:read"}, "pathPrefixes": []string{"/personal/demo/docs", "/apps/demo/docs", "/services/demo/docs"}, "expiresAt": time.Now().UTC().Add(time.Hour)}
		decision := call(h.HandleApprove, path+":approve", "", "approve-key", approve, 200)
		browserUser = secondOwner
		call(h.HandleRequest, "requests/"+requested["requestId"].(string), "", "", nil, 404)
		call(h.HandleDetail, path, "", "", nil, 404)
		call(h.HandleRevokeUser, path+":revoke", "", "", nil, 404)
		browserUser = owner
		offline.Store(true)
		call(h.HandleApprove, path+":approve", "", "approve-key", approve, 403)
		offline.Store(false)
		redirect, err := url.Parse(decision["redirectUrl"].(string))
		if err != nil {
			t.Fatal("invalid callback")
		}
		fragment, err := url.ParseQuery(redirect.Fragment)
		redirect.Fragment = ""
		if err != nil || redirect.String() != client.Callback || fragment.Get("state") != create["state"] || fragment.Get("code") == "" {
			t.Fatal("wrong callback")
		}
		exchange := payload{"code": fragment.Get("code"), "codeVerifier": verifier, "redirectUri": other.Callback}
		call(h.HandleExchange, "codes:exchange", other.ID, "exchange-key", exchange, 401)
		exchange["redirectUri"] = client.Callback
		exchange["codeVerifier"] = strings.Repeat("x", 48)
		call(h.HandleExchange, "codes:exchange", client.ID, "exchange-key", exchange, 401)
		exchange["codeVerifier"] = verifier
		body, err := json.Marshal(exchange)
		if err != nil {
			t.Fatal(err)
		}
		responses := make(chan *httptest.ResponseRecorder, 2)
		for range 2 {
			go func() {
				responses <- send(h.HandleExchange, "codes:exchange", client.ID, "exchange-key", body)
			}()
		}
		first, second := <-responses, <-responses
		result := check("exchange", first, 200)
		retry := check("concurrent exchange", second, 200)
		if result["secret"] != retry["secret"] || result["credentialId"] != retry["credentialId"] {
			t.Fatal("non-idempotent exchange")
		}
		var audit string
		if err := pg.DB.QueryRow(`SELECT json_agg(a)::text FROM warehouse_integration_audits a WHERE authorization_id=$1`, requested["id"]).Scan(&audit); err != nil {
			t.Fatal(err)
		}
		if strings.Count(audit, "code.exchange") != 1 || !strings.Contains(audit, "request.approve") {
			t.Fatal("expected one audited exchange per approval")
		}
		for _, sensitive := range []string{"fixture-" + client.ID, result["secret"].(string), verifier, fragment.Get("code"), fragment.Get("state")} {
			if strings.Contains(audit, sensitive) {
				t.Fatal("authorization audit contains sensitive data")
			}
		}
		call(h.HandleExchange, "codes:exchange", client.ID, "another-key", exchange, 409)
		// The same Node application and path can be approved independently by two users.
		browserUser = secondOwner
		secondVerifier := strings.Repeat("b", 48)
		secondDigest := sha256.Sum256([]byte(secondVerifier))
		secondRequest := call(h.HandleCreate, "authorizations", client.ID, "second-user-key", payload{
			"redirectUri": client.Callback, "state": strings.Repeat("b", 32), "scopes": []string{"asset:read"},
			"codeChallenge": base64.RawURLEncoding.EncodeToString(secondDigest[:]), "codeChallengeMethod": "S256",
		}, 201)
		if secondRequest["id"] == requested["id"] {
			t.Fatal("different users shared an authorization")
		}
		secondPath := "authorizations/" + secondRequest["id"].(string)
		// Pending requests grant no access, even for a previously approved app.
		if len(call(h.HandleList, "authorizations?clientId="+client.ID, "", "", nil, 200)["items"].([]any)) != 0 {
			t.Fatal("user inherited another user's authorization or a pending request")
		}
		approved := call(h.HandleApprove, secondPath+":approve", "", "approve-key", payload{
			"scopes": []string{"asset:read"}, "pathPrefixes": []string{"/personal/demo/docs"}, "expiresAt": time.Now().UTC().Add(time.Hour),
		}, 200)
		secondRedirect, err := url.Parse(approved["redirectUrl"].(string))
		if err != nil {
			t.Fatal(err)
		}
		secondFragment, err := url.ParseQuery(secondRedirect.Fragment)
		if err != nil {
			t.Fatal(err)
		}
		secondResult := call(h.HandleExchange, "codes:exchange", client.ID, "second-exchange-key", payload{
			"code": secondFragment.Get("code"), "redirectUri": client.Callback, "codeVerifier": secondVerifier,
		}, 200)
		secondCredentials := &domainauth.BearerCredentials{Token: secondResult["secret"].(string)}
		call(h.HandleRevokeClient, "clients/"+path+":revoke", secondCredentials.Token, "", nil, 404)
		browserUser = owner
		call(h.HandleDetail, secondPath, "", "", nil, 404)
		call(h.HandleRevokeUser, secondPath+":revoke", "", "", nil, 404)

		credentials := &domainauth.BearerCredentials{Token: result["secret"].(string)}
		current, err := authenticator.Authenticate(t.Context(), credentials)
		if err != nil || current.ID != owner.ID {
			t.Fatal("credential did not authenticate its owner")
		}
		enrich := func(ctx context.Context) context.Context { return authenticator.EnrichContext(ctx, credentials) }
		for _, prefix := range approve["pathPrefixes"].([]string) {
			rec := executeAssetToolWithContext(t, tools, current, payload{"name": assetToolObjectList, "arguments": payload{"prefix": prefix, "delimiter": "/"}}, enrich)
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), prefix+"/file.md") || strings.Contains(rec.Body.String(), "docs2") || strings.Contains(rec.Body.String(), "bob.md") {
				t.Fatalf("list %s must return only the approved directory's children: %d %s", prefix, rec.Code, rec.Body.String())
			}
		}
		listed := call(h.HandleList, "authorizations?clientId="+client.ID, "", "", nil, 200)
		items := listed["items"].([]any)
		if len(items) != 1 || items[0].(payload)["clientId"] != client.ID || items[0].(payload)["secret"] != nil {
			t.Fatal("incorrect filtered authorization list")
		}
		manual, err := credentialsRepo.ListByOwner(t.Context(), owner.ID)
		if err != nil || len(manual) != 0 {
			t.Fatal("application grant appeared as a manual credential")
		}
		if err := credentialsRepo.RotateByID(t.Context(), owner.ID, result["credentialId"].(string), "test", time.Now().Add(time.Hour)); err != sql.ErrNoRows {
			t.Fatal("application credential must not be rotated manually")
		}
		if i == 0 {
			disabled, err := NewIntegrationHandler(config.DefaultConfig(), pg.DB, objects, logger)
			if err != nil {
				t.Fatal(err)
			}
			call(disabled.HandleRevokeUser, path+":revoke", "", "", nil, 200)
		} else {
			for range 2 {
				call(h.HandleRevokeClient, "clients/"+path+":revoke", result["secret"].(string), "", nil, 200)
			}
		}
		if _, err = authenticator.Authenticate(t.Context(), credentials); err == nil {
			t.Fatal("revoked Tool credential still works")
		}
		secondCurrent, err := authenticator.Authenticate(t.Context(), secondCredentials)
		if err != nil || secondCurrent.ID != secondOwner.ID {
			t.Fatal("revocation affected another user's grant")
		}
		secondList := executeAssetToolWithContext(t, tools, secondCurrent, payload{"name": assetToolObjectList, "arguments": payload{"prefix": "/personal/demo/docs/", "delimiter": "/"}}, func(ctx context.Context) context.Context { return authenticator.EnrichContext(ctx, secondCredentials) })
		if secondList.Code != 200 || !strings.Contains(secondList.Body.String(), "/personal/demo/docs/bob.md") || strings.Contains(secondList.Body.String(), "/file.md") {
			t.Fatal("second user did not retain isolated access to their own directory")
		}
		browserUser = secondOwner
		call(h.HandleRevokeUser, secondPath+":revoke", "", "", nil, 200)
		browserUser = owner
		expiring := call(h.HandleCreate, "authorizations", client.ID, "expire-create", create, 201)
		approval := call(h.HandleApprove, "authorizations/"+expiring["id"].(string)+":approve", "", "expire-approve", approve, 200)
		callback, err := url.Parse(approval["redirectUrl"].(string))
		if err != nil {
			t.Fatal(err)
		}
		expiredFragment, err := url.ParseQuery(callback.Fragment)
		if err != nil {
			t.Fatal(err)
		}
		exchange["code"] = expiredFragment.Get("code")
		if _, err := pg.DB.Exec(`UPDATE warehouse_integration_authorizations SET code_expires_at=$1 WHERE id=$2`, time.Now().UTC().Add(-time.Minute), expiring["id"]); err != nil {
			t.Fatal(err)
		}
		call(h.HandleExchange, "codes:exchange", client.ID, "expiry-key", exchange, 410)
		expired := call(h.HandleList, "authorizations?status=expired&clientId="+client.ID, "", "", nil, 200)["items"].([]any)
		if len(expired) != 1 || expired[0].(payload)["id"] != expiring["id"] || expired[0].(payload)["status"] != "expired" {
			t.Fatal("expired approval missing from filtered list")
		}
		denied := call(h.HandleCreate, "authorizations", client.ID, "deny-create", create, 201)
		refusal := call(h.HandleDeny, "authorizations/"+denied["id"].(string)+":deny", "", "deny-key", nil, 200)
		if !strings.HasPrefix(refusal["redirectUrl"].(string), client.Callback+"#error=access_denied") {
			t.Fatal("wrong denial callback")
		}
	}
}
