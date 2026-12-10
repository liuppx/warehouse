package http

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/interface/http/handler"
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
