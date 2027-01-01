package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/interface/http/handler"
	"github.com/yeying-community/warehouse/internal/interface/http/middleware"
	"go.uber.org/zap"
)

func TestClusterCredentialRoutesRequireAuthentication(t *testing.T) {
	logger := zap.NewNop()
	router := &Router{
		config: &config.Config{
			WebDAV: config.WebDAVConfig{Prefix: "/dav"},
		},
		logger:                 logger,
		webdavAccessKeyHandler: handler.NewWebDAVAccessKeyHandler(nil, logger),
		toolCredentialHandler:  handler.NewToolCredentialHandler(nil, logger),
	}
	mux := http.NewServeMux()
	router.setupClusterCredentialRoutes(mux)

	paths := []string{
		"/api/v1/public/webdav/access-keys/list",
		"/api/v1/public/tools/credentials",
		"/api/v1/public/tools/audits",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("expected unauthorized response for unauthenticated request, got %d", recorder.Code)
			}
		})
	}
}

func TestClusterNotificationReadRoutesRequireAuthentication(t *testing.T) {
	logger := zap.NewNop()
	router := &Router{
		config:              &config.Config{WebDAV: config.WebDAVConfig{Prefix: "/dav"}},
		logger:              logger,
		notificationHandler: handler.NewNotificationHandler(nil, nil, logger),
	}
	mux := http.NewServeMux()
	router.setupClusterNotificationRoutes(mux)

	for _, path := range []string{
		"/api/v1/public/notifications/read",
		"/api/v1/public/notifications/read-all",
	} {
		t.Run(path, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, path, nil))
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("expected unauthorized response for unauthenticated request, got %d", recorder.Code)
			}
		})
	}
}

func TestClusterAdminUserRoutesAreRegisteredAndRequireAuthentication(t *testing.T) {
	logger := zap.NewNop()
	router := &Router{
		config: &config.Config{
			WebDAV:   config.WebDAVConfig{Prefix: "/dav"},
			Security: config.SecurityConfig{AdminAddresses: []string{"0xadmin"}},
		},
		logger:           logger,
		adminUserHandler: handler.NewAdminUserHandler(logger, nil, nil),
	}
	mux := http.NewServeMux()
	router.setupClusterMetadataRoutes(mux)

	for _, path := range []string{
		"/api/v1/admin/users/list",
		"/api/v1/admin/users/status",
		"/api/v1/admin/users/create",
		"/api/v1/admin/users/update",
		"/api/v1/admin/users/delete",
		"/api/v1/admin/users/reset-password",
	} {
		t.Run(path, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("expected registered admin route to require authentication, got %d", recorder.Code)
			}
		})
	}
}

func TestClusterShareFromResourceV2RouteIsRegisteredAndUsesCommunityAPIErrors(t *testing.T) {
	logger := zap.NewNop()
	router := &Router{
		config: &config.Config{
			WebDAV: config.WebDAVConfig{Prefix: "/dav"},
		},
		logger:       logger,
		shareHandler: handler.NewShareHandler(nil, logger),
	}
	mux := http.NewServeMux()

	// Registering the cluster routes must not panic when the revoke endpoint is
	// also covered by the public-share fallback routes.
	router.setupClusterStorage(mux)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, handler.PublicShareFromResourcePath, nil)
	request.Header.Set("X-Request-ID", "share-route-test")
	middleware.RequestIDMiddleware(mux).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("expected registered route to require authentication, got %d", recorder.Code)
	}
	var body struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("canonical API error is not JSON: %v", err)
	}
	if body.Code != "UNAUTHORIZED" || body.RequestID != "share-route-test" || body.Message == "" {
		t.Fatalf("unexpected canonical API error: %+v", body)
	}

	removed := httptest.NewRecorder()
	mux.ServeHTTP(removed, httptest.NewRequest(http.MethodPost, "/api/v1/public/share/create-from-resource", nil))
	if removed.Code != http.StatusMethodNotAllowed {
		t.Fatalf("removed v1 API route fallback status = %d, want 405", removed.Code)
	}
}

func TestSingleNodeShareFromResourceV2RouteIsRegisteredAndRequiresAuthentication(t *testing.T) {
	logger := zap.NewNop()
	router := &Router{
		config:       config.DefaultConfig(),
		logger:       logger,
		shareHandler: handler.NewShareHandler(nil, logger),
	}
	mux := http.NewServeMux()
	router.setupReceivedShareLinkRoute(mux)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodPost, handler.PublicShareFromResourcePath, nil))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("single-node v2 route status = %d, want 401", response.Code)
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body.Code != "UNAUTHORIZED" {
		t.Fatalf("single-node route error=%q decoded=%+v err=%v", response.Body.String(), body, err)
	}

	removed := httptest.NewRecorder()
	mux.ServeHTTP(removed, httptest.NewRequest(http.MethodPost, "/api/v1/public/share/create-from-resource", nil))
	if removed.Code != http.StatusNotFound {
		t.Fatalf("removed single-node v1 API route fallback status = %d, want 404", removed.Code)
	}
}

func TestClusterLoginRoutesRequireSharedStateOrConfiguredLoginNode(t *testing.T) {
	tests := []struct {
		name       string
		redisURL   string
		nodeID     string
		loginNode  string
		wantRoutes bool
	}{
		{name: "other node without Redis", nodeID: "node-b", loginNode: "node-a"},
		{name: "configured login node", nodeID: "node-a", loginNode: "node-a", wantRoutes: true},
		{name: "any node with shared Redis", redisURL: "redis://redis:6379/0", nodeID: "node-b", loginNode: "", wantRoutes: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			router := &Router{
				config: &config.Config{
					Redis: config.RedisConfig{URL: test.redisURL},
					Node:  config.NodeConfig{ID: test.nodeID, LoginNodeID: test.loginNode},
				},
				storageOwners: &middleware.StorageOwnerRouter{},
			}
			if got := router.shouldSetupLoginRoutes(); got != test.wantRoutes {
				t.Fatalf("shouldSetupLoginRoutes() = %v, want %v", got, test.wantRoutes)
			}
		})
	}
}

func TestOnlyConfiguredProxySuppliesOriginHeaders(t *testing.T) {
	for _, trusted := range []bool{false, true} {
		cfg := config.DefaultConfig()
		cfg.Security.BehindProxy = trusted
		router := &Router{config: cfg, logger: zap.NewNop()}
		req := httptest.NewRequest("GET", "http://localhost/", nil)
		req.Header.Set("X-Forwarded-Host", "warehouse.example")
		req.Header.Set("X-Forwarded-Proto", "https")
		router.applyMiddlewares(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for _, name := range []string{"X-Forwarded-Host", "X-Forwarded-Proto"} {
				if (r.Header.Get(name) != "") != trusted {
					t.Errorf("unexpected %s with behind_proxy=%v", name, trusted)
				}
			}
		})).ServeHTTP(httptest.NewRecorder(), req)
	}
}
