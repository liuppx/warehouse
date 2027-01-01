package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yeying-community/warehouse/internal/application/service"
	"github.com/yeying-community/warehouse/internal/domain/share"
	"github.com/yeying-community/warehouse/internal/domain/sharegrant"
	"github.com/yeying-community/warehouse/internal/domain/user"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
	"github.com/yeying-community/warehouse/internal/interface/http/middleware"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestHandleDirectoryAccessListsAndDownloadsWithoutAuthentication(t *testing.T) {
	handler, root, item := newPublicDirectoryHandler(t)

	listRequest := httptest.NewRequest("GET", "/api/v1/public/share/directory/token/entries", nil)
	listResponse := httptest.NewRecorder()
	handler.HandleDirectoryAccess(listResponse, listRequest)
	if listResponse.Code != 200 {
		t.Fatalf("directory listing status = %d, body=%s", listResponse.Code, listResponse.Body.String())
	}
	if listResponse.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected no-store cache policy, got %q", listResponse.Header().Get("Cache-Control"))
	}
	if !strings.Contains(listResponse.Body.String(), `"name":"nested"`) {
		t.Fatalf("directory listing omitted nested folder: %s", listResponse.Body.String())
	}
	if !strings.Contains(listResponse.Body.String(), `"mode":"download"`) {
		t.Fatalf("directory listing omitted share mode: %s", listResponse.Body.String())
	}

	downloadRequest := httptest.NewRequest("GET", "/api/v1/public/share/directory/token/download?path=nested%2Freadme.txt", nil)
	downloadResponse := httptest.NewRecorder()
	handler.HandleDirectoryAccess(downloadResponse, downloadRequest)
	if downloadResponse.Code != 200 || downloadResponse.Body.String() != "public contents" {
		t.Fatalf("directory download status=%d body=%q", downloadResponse.Code, downloadResponse.Body.String())
	}
	if !strings.Contains(downloadResponse.Header().Get("Content-Disposition"), "readme.txt") {
		t.Fatalf("download filename missing: %q", downloadResponse.Header().Get("Content-Disposition"))
	}

	item.Mode = share.ModePreview
	previewList := httptest.NewRecorder()
	handler.HandleDirectoryAccess(previewList, listRequest)
	if !strings.Contains(previewList.Body.String(), `"mode":"preview"`) {
		t.Fatalf("directory listing omitted preview mode: %s", previewList.Body.String())
	}
	previewRequest := httptest.NewRequest("GET", "/api/v1/public/share/directory/token/download?path=nested%2Freadme.txt", nil)
	previewResponse := httptest.NewRecorder()
	handler.HandleDirectoryAccess(previewResponse, previewRequest)
	if !strings.HasPrefix(previewResponse.Header().Get("Content-Disposition"), "inline") {
		t.Fatalf("preview mode should open supported files inline, got %q", previewResponse.Header().Get("Content-Disposition"))
	}
	if !item.IsDir || root == "" {
		t.Fatal("invalid test fixture")
	}
}

func TestHandleDirectoryAccessRejectsTraversalAndUnsupportedMethods(t *testing.T) {
	handler, _, _ := newPublicDirectoryHandler(t)
	request := httptest.NewRequest("GET", "/api/v1/public/share/directory/token/download?path=nested%2F..%2F..%2Fsecret.txt", nil)
	response := httptest.NewRecorder()
	handler.HandleDirectoryAccess(response, request)
	if response.Code != 404 {
		t.Fatalf("path traversal status = %d, want 404", response.Code)
	}

	request = httptest.NewRequest("POST", "/api/v1/public/share/directory/token/entries", nil)
	response = httptest.NewRecorder()
	handler.HandleDirectoryAccess(response, request)
	if response.Code != 405 {
		t.Fatalf("unsupported method status = %d, want 405", response.Code)
	}
}

func TestHandleAccessRedirectsDirectoryShareToGuestPage(t *testing.T) {
	handler, _, _ := newPublicDirectoryHandler(t)
	request := httptest.NewRequest("GET", "/api/v1/public/share/token", nil)
	response := httptest.NewRecorder()
	handler.HandleAccess(response, request)
	if response.Code != 302 || response.Header().Get("Location") != "/share/token" {
		t.Fatalf("directory share redirect status=%d location=%q", response.Code, response.Header().Get("Location"))
	}
}

func TestDirectoryLinkPreservesRelativePath(t *testing.T) {
	handler, root, _ := newPublicDirectoryHandler(t)
	dir := "nested/文档 + #&%"
	if err := os.Mkdir(filepath.Join(root, "shared", dir), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "shared", dir, "notes.txt"), []byte("notes"), 0644); err != nil {
		t.Fatal(err)
	}
	query := url.Values{"path": {dir}}.Encode()
	redirect := httptest.NewRecorder()
	handler.HandleAccess(redirect, httptest.NewRequest("GET", "/api/v1/public/share/token?"+query+"&ignored=1", nil))
	if redirect.Code != 302 || redirect.Header().Get("Location") != "/share/token?"+query {
		t.Fatalf("unexpected directory redirect %d %q", redirect.Code, redirect.Header().Get("Location"))
	}
	response := httptest.NewRecorder()
	handler.HandleDirectoryAccess(response, httptest.NewRequest("GET", "/api/v1/public/share/directory/token/entries?"+query, nil))
	var result struct {
		Path    string                     `json:"path"`
		Entries []service.PublicShareEntry `json:"entries"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if response.Code != 200 || result.Path != dir || len(result.Entries) != 1 || result.Entries[0].Path != dir+"/notes.txt" {
		t.Fatalf("unexpected nested listing %d %+v", response.Code, result)
	}
}

func TestShareListDistinguishesReceivedFilesFromOwnedAssets(t *testing.T) {
	handler, _, item := newPublicDirectoryHandler(t)
	list := func(creator string) map[string]any {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/v1/public/share/list", nil)
		req = req.WithContext(context.WithValue(req.Context(), middleware.UserContextKey, &user.User{ID: creator}))
		response := httptest.NewRecorder()
		handler.HandleList(response, req)
		var result struct{ Items []map[string]any }
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != 200 || len(result.Items) != 1 {
			t.Fatalf("unexpected share list %d %v", response.Code, err)
		}
		return result.Items[0]
	}
	if _, found := list("owner")["receivedSource"]; found {
		t.Fatal("owned directory was marked as received")
	}
	item.IsDir, item.CreatorUserID, item.SourceResourceID = false, "recipient", "source-id"
	if src, ok := list("recipient")["receivedSource"].(map[string]any); !ok || src["resourceId"] != "source-id" {
		t.Fatalf("missing received resource reference: %v", src)
	}
	item.SourceResourceID, item.SourceShareID = "", "old-share"
	if src, ok := list("recipient")["receivedSource"].(map[string]any); !ok || len(src) != 0 {
		t.Fatalf("legacy link must remain distinguishable without a resource ID: %v", src)
	}
}

func newPublicDirectoryHandler(t *testing.T) (*ShareHandler, string, *share.ShareItem) {
	t.Helper()
	root := t.TempDir()
	sharedRoot := filepath.Join(root, "shared")
	if err := os.MkdirAll(filepath.Join(sharedRoot, "nested"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedRoot, "nested", "readme.txt"), []byte("public contents"), 0644); err != nil {
		t.Fatal(err)
	}
	item := &share.ShareItem{Token: "token", UserID: "owner", CreatorUserID: "owner", Name: "shared", Path: "/shared", IsDir: true, Mode: share.ModeDownload}
	repo := &publicDirectoryHandlerShareRepo{item: item}
	users := &publicDirectoryHandlerUserRepo{u: &user.User{ID: "owner", Username: "owner", Directory: root}}
	svc := service.NewShareService(repo, users, config.DefaultConfig(), zap.NewNop())
	return NewShareHandler(svc, zap.NewNop()), root, item
}

type publicDirectoryHandlerShareRepo struct{ item *share.ShareItem }

func (r *publicDirectoryHandlerShareRepo) Create(context.Context, *share.ShareItem) error { return nil }
func (r *publicDirectoryHandlerShareRepo) GetByToken(context.Context, string) (*share.ShareItem, error) {
	return r.item, nil
}
func (r *publicDirectoryHandlerShareRepo) GetByUserID(context.Context, string) ([]*share.ShareItem, error) {
	return []*share.ShareItem{r.item}, nil
}
func (r *publicDirectoryHandlerShareRepo) DeleteByToken(context.Context, string) error { return nil }
func (r *publicDirectoryHandlerShareRepo) IncrementView(context.Context, string) error { return nil }
func (r *publicDirectoryHandlerShareRepo) IncrementDownload(context.Context, string) error {
	return nil
}

type publicDirectoryHandlerUserRepo struct{ u *user.User }

func (r *publicDirectoryHandlerUserRepo) FindByUsername(context.Context, string) (*user.User, error) {
	return r.u, nil
}
func (r *publicDirectoryHandlerUserRepo) FindByWalletAddress(context.Context, string) (*user.User, error) {
	return r.u, nil
}
func (r *publicDirectoryHandlerUserRepo) FindByEmail(context.Context, string) (*user.User, error) {
	return r.u, nil
}
func (r *publicDirectoryHandlerUserRepo) FindByID(context.Context, string) (*user.User, error) {
	return r.u, nil
}
func (r *publicDirectoryHandlerUserRepo) Save(context.Context, *user.User) error { return nil }
func (r *publicDirectoryHandlerUserRepo) Delete(context.Context, string) error   { return nil }
func (r *publicDirectoryHandlerUserRepo) List(context.Context) ([]*user.User, error) {
	return []*user.User{r.u}, nil
}
func (r *publicDirectoryHandlerUserRepo) UpdateUsedSpace(context.Context, string, int64) error {
	return nil
}
func (r *publicDirectoryHandlerUserRepo) UpdateUsedSpaceDelta(context.Context, string, int64) (int64, error) {
	return 0, nil
}
func (r *publicDirectoryHandlerUserRepo) UpdateQuota(context.Context, string, int64) error {
	return nil
}

func TestShareLinksUseForwardedBrowserOrigin(t *testing.T) {
	h := NewShareHandler(nil, zap.NewNop())
	req := httptest.NewRequest("GET", "http://private.example/", nil)
	req.Header.Set("X-Forwarded-Host", "assets.example")
	req.Header.Set("X-Forwarded-Proto", "https")
	if got := h.buildShareURL(req, "token", "a b", false); got != "https://assets.example/api/v1/public/share/token/a%20b" {
		t.Fatalf("unexpected file URL %s", got)
	}
	if got := h.buildShareURL(req, "token", "", true); got != "https://assets.example/share/token" {
		t.Fatalf("unexpected directory URL %s", got)
	}
	req.Header.Set("X-Forwarded-Host", "other.example")
	if got := h.buildShareURL(req, "token", "", true); got != "https://other.example/share/token" {
		t.Fatalf("unexpected unconfigured URL %s", got)
	}
}

func TestDecodeForwardableJSONRestoresBodyForOwnerForwarding(t *testing.T) {
	body := `{"resourceId":"resource-1","relativePath":"folder/file.txt","mode":"download"}`
	req := httptest.NewRequest("POST", PublicShareFromResourcePath, strings.NewReader(body))
	var decoded struct {
		ResourceID string `json:"resourceId"`
	}
	if err := decodeForwardableJSON(httptest.NewRecorder(), req, &decoded); err != nil {
		t.Fatalf("decodeForwardableJSON() error = %v", err)
	}
	forwarded, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read restored request body: %v", err)
	}
	if decoded.ResourceID != "resource-1" || string(forwarded) != body {
		t.Fatalf("decoded resource=%q forwarded body=%q", decoded.ResourceID, forwarded)
	}
}

func TestCreateFromReceivedResourceUsesCommunityAPIErrorContract(t *testing.T) {
	h := NewShareHandler(nil, zap.NewNop())
	body := `{"resourceId":""}`
	request := httptest.NewRequest(http.MethodPost, PublicShareFromResourcePath, strings.NewReader(body))
	request = request.WithContext(context.WithValue(request.Context(), middleware.UserContextKey, &user.User{ID: "recipient-1"}))
	request.Header.Set("X-Request-ID", "received-share-test")
	response := httptest.NewRecorder()
	middleware.RequestIDMiddleware(http.HandlerFunc(h.HandleCreateFromReceivedResource)).ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body=%q", response.Code, response.Body.String())
	}
	var bodyJSON struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &bodyJSON); err != nil {
		t.Fatalf("error response is not JSON: %v", err)
	}
	if bodyJSON.Code != "INVALID_ARGUMENT" || bodyJSON.Message == "" || bodyJSON.RequestID != "received-share-test" {
		t.Fatalf("unexpected API error response: %+v", bodyJSON)
	}
}

func TestCreateFromReceivedResourceRateLimitFailsClosedWithStandardErrorAndAudit(t *testing.T) {
	core, observed := observer.New(zap.InfoLevel)
	h := NewShareHandler(nil, zap.New(core))
	limiter := &receivedShareRateLimitStub{err: errors.New("redis down")}
	h.SetPublicShareRateLimiter(limiter)
	request := receivedShareRequest("resource-1")
	response := httptest.NewRecorder()
	h.HandleCreateFromReceivedResource(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}
	assertReceivedShareAPIError(t, response, "SERVICE_UNAVAILABLE")
	if limiter.calls != 1 || limiter.userID != "recipient-1" || limiter.limit != publicShareDeriveRateLimit || limiter.window != time.Minute {
		t.Fatalf("unexpected limiter call: %+v", limiter)
	}
	assertReceivedShareAudit(t, observed.All(), "rate_limit_unavailable", "resource-1", "recipient-1", http.StatusServiceUnavailable)
}

func TestCreateFromReceivedResourceRateLimitReturnsRetryAfterAndAudit(t *testing.T) {
	core, observed := observer.New(zap.InfoLevel)
	h := NewShareHandler(nil, zap.New(core))
	h.SetPublicShareRateLimiter(&receivedShareRateLimitStub{retryAfter: 4 * time.Second})
	response := httptest.NewRecorder()
	h.HandleCreateFromReceivedResource(response, receivedShareRequest("resource-2"))
	if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") != "4" {
		t.Fatalf("status=%d retry-after=%q body=%s", response.Code, response.Header().Get("Retry-After"), response.Body.String())
	}
	assertReceivedShareAPIError(t, response, "TOO_MANY_REQUESTS")
	assertReceivedShareAudit(t, observed.All(), "rate_limited", "resource-2", "recipient-1", http.StatusTooManyRequests)
}

func TestCreateFromReceivedResourceDenialAndRepositoryFailureAreAuditedSeparately(t *testing.T) {
	t.Run("revoked grant", func(t *testing.T) {
		core, observed := observer.New(zap.InfoLevel)
		shareService := service.NewShareService(nil, nil, config.DefaultConfig(), zap.NewNop())
		shareService.SetSharedResourceAccess(service.NewSharedResourceAccessService(receivedShareAuditGrants{
			resource: &sharegrant.Resource{ID: "resource-4", OwnerUserID: "owner-1"},
			grants:   []sharegrant.Grant{{Permissions: "R", Status: "revoked"}},
		}))
		h := NewShareHandler(shareService, zap.New(core))
		h.SetPublicShareRateLimiter(&receivedShareRateLimitStub{allowed: true})
		response := httptest.NewRecorder()
		h.HandleCreateFromReceivedResource(response, receivedShareRequest("resource-4"))
		if response.Code != http.StatusForbidden {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
		assertReceivedShareAPIError(t, response, "FORBIDDEN")
		assertReceivedShareAudit(t, observed.All(), "forbidden", "resource-4", "recipient-1", http.StatusForbidden)
	})

	t.Run("grant database unavailable", func(t *testing.T) {
		core, observed := observer.New(zap.InfoLevel)
		shareService := service.NewShareService(nil, nil, config.DefaultConfig(), zap.NewNop())
		shareService.SetSharedResourceAccess(service.NewSharedResourceAccessService(receivedShareAuditGrants{err: errors.New("database unavailable")}))
		h := NewShareHandler(shareService, zap.New(core))
		h.SetPublicShareRateLimiter(&receivedShareRateLimitStub{allowed: true})
		response := httptest.NewRecorder()
		h.HandleCreateFromReceivedResource(response, receivedShareRequest("resource-5"))
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
		assertReceivedShareAPIError(t, response, "INTERNAL_ERROR")
		assertReceivedShareAudit(t, observed.All(), "internal_error", "resource-5", "recipient-1", http.StatusInternalServerError)
	})
}

func TestCreateFromReceivedResourceLogsSuccessAuditWithoutSensitiveData(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "shared"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "shared", "report.txt"), []byte("private file contents"), 0600); err != nil {
		t.Fatal(err)
	}
	owner := &user.User{ID: "owner-1", Username: "owner", Directory: root}
	shareRepo := &receivedShareAuditRepo{}
	shareService := service.NewShareService(shareRepo, &receivedShareAuditUsers{users: map[string]*user.User{"owner-1": owner}}, config.DefaultConfig(), zap.NewNop())
	shareService.SetSharedResourceAccess(service.NewSharedResourceAccessService(receivedShareAuditGrants{
		resource: &sharegrant.Resource{ID: "resource-3", OwnerUserID: "owner-1", NormalizedPath: "/shared"},
		grants:   []sharegrant.Grant{{ID: "grant-1", Permissions: "R", Status: sharegrant.StatusActive}},
	}))
	core, observed := observer.New(zap.InfoLevel)
	h := NewShareHandler(shareService, zap.New(core))
	h.SetPublicShareRateLimiter(&receivedShareRateLimitStub{allowed: true})
	request := receivedShareRequest("resource-3", "report.txt")
	request.Header.Set("Authorization", "Bearer do-not-log")
	response := httptest.NewRecorder()
	h.HandleCreateFromReceivedResource(response, request)
	if response.Code != http.StatusCreated || shareRepo.item == nil {
		t.Fatalf("status=%d body=%s created=%v", response.Code, response.Body.String(), shareRepo.item != nil)
	}
	assertReceivedShareAudit(t, observed.All(), "created", "resource-3", "recipient-1", http.StatusCreated)
	if strings.Contains(fmt.Sprint(observed.All()[0].ContextMap()), "do-not-log") || strings.Contains(fmt.Sprint(observed.All()[0].ContextMap()), "private file contents") {
		t.Fatal("audit log contains credential or file content")
	}
}

func TestCreateFromReceivedResourceRejectsInvalidRelativePath(t *testing.T) {
	root := t.TempDir()
	owner := &user.User{ID: "owner-1", Username: "owner", Directory: root}
	shareService := service.NewShareService(&receivedShareAuditRepo{}, &receivedShareAuditUsers{users: map[string]*user.User{"owner-1": owner}}, config.DefaultConfig(), zap.NewNop())
	shareService.SetSharedResourceAccess(service.NewSharedResourceAccessService(receivedShareAuditGrants{
		resource: &sharegrant.Resource{ID: "resource-path", OwnerUserID: "owner-1", NormalizedPath: "/shared"},
		grants:   []sharegrant.Grant{{Permissions: "R", Status: sharegrant.StatusActive}},
	}))
	core, observed := observer.New(zap.InfoLevel)
	h := NewShareHandler(shareService, zap.New(core))
	h.SetPublicShareRateLimiter(&receivedShareRateLimitStub{allowed: true})
	response := httptest.NewRecorder()
	h.HandleCreateFromReceivedResource(response, receivedShareRequest("resource-path", "/"))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	assertReceivedShareAPIError(t, response, "INVALID_ARGUMENT")
	assertReceivedShareAudit(t, observed.All(), "invalid_argument", "resource-path", "recipient-1", http.StatusBadRequest)
}

func TestCreateFromReceivedResourceHandlesMissingOwnerWithoutPanic(t *testing.T) {
	shareService := service.NewShareService(&receivedShareAuditRepo{}, &receivedShareAuditUsers{users: map[string]*user.User{}}, config.DefaultConfig(), zap.NewNop())
	shareService.SetSharedResourceAccess(service.NewSharedResourceAccessService(receivedShareAuditGrants{
		resource: &sharegrant.Resource{ID: "resource-owner-missing", OwnerUserID: "owner-1", NormalizedPath: "/shared/file.txt"},
		grants:   []sharegrant.Grant{{Permissions: "R", Status: sharegrant.StatusActive}},
	}))
	core, observed := observer.New(zap.InfoLevel)
	h := NewShareHandler(shareService, zap.New(core))
	h.SetPublicShareRateLimiter(&receivedShareRateLimitStub{allowed: true})
	response := httptest.NewRecorder()
	h.HandleCreateFromReceivedResource(response, receivedShareRequest("resource-owner-missing"))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	assertReceivedShareAPIError(t, response, "SERVICE_UNAVAILABLE")
	assertReceivedShareAudit(t, observed.All(), "service_unavailable", "resource-owner-missing", "recipient-1", http.StatusServiceUnavailable)
}

func TestCreateFromReceivedResourceReturnsServiceUnavailableWhenGrantServiceMissing(t *testing.T) {
	shareService := service.NewShareService(&receivedShareAuditRepo{}, nil, config.DefaultConfig(), zap.NewNop())
	core, observed := observer.New(zap.InfoLevel)
	h := NewShareHandler(shareService, zap.New(core))
	h.SetPublicShareRateLimiter(&receivedShareRateLimitStub{allowed: true})
	response := httptest.NewRecorder()
	h.HandleCreateFromReceivedResource(response, receivedShareRequest("resource-service-down"))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	assertReceivedShareAPIError(t, response, "SERVICE_UNAVAILABLE")
	assertReceivedShareAudit(t, observed.All(), "service_unavailable", "resource-service-down", "recipient-1", http.StatusServiceUnavailable)
}

func receivedShareRequest(resourceID string, relativePath ...string) *http.Request {
	payload := map[string]string{"resourceId": resourceID}
	if len(relativePath) > 0 {
		payload["relativePath"] = relativePath[0]
	}
	encoded, _ := json.Marshal(payload)
	request := httptest.NewRequest(http.MethodPost, PublicShareFromResourcePath, bytes.NewReader(encoded))
	request = middleware.WithAPIErrorResponses(request)
	request = request.WithContext(context.WithValue(request.Context(), middleware.UserContextKey, &user.User{ID: "recipient-1", Username: "recipient"}))
	return request
}

func assertReceivedShareAPIError(t *testing.T, response *httptest.ResponseRecorder, wantCode string) {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body.Code != wantCode {
		t.Fatalf("error response=%q decoded=%+v err=%v", response.Body.String(), body, err)
	}
}

func assertReceivedShareAudit(t *testing.T, entries []observer.LoggedEntry, outcome, resourceID, actorID string, status int) {
	t.Helper()
	for _, entry := range entries {
		fields := entry.ContextMap()
		if fields["event"] != "public_share.links.derive" {
			continue
		}
		if fields["outcome"] != outcome || fields["resource_id"] != resourceID || fields["actor_user_id"] != actorID || int(fields["status"].(int64)) != status || fields["request_id"] == nil {
			t.Fatalf("unexpected audit fields: %#v", fields)
		}
		return
	}
	t.Fatalf("audit event for outcome %q was not recorded", outcome)
}

type receivedShareRateLimitStub struct {
	allowed    bool
	retryAfter time.Duration
	err        error
	calls      int
	userID     string
	limit      int64
	window     time.Duration
}

func (s *receivedShareRateLimitStub) Allow(_ context.Context, _ string, id string, limit int64, window time.Duration) (bool, time.Duration, error) {
	s.calls++
	s.userID, s.limit, s.window = id, limit, window
	return s.allowed, s.retryAfter, s.err
}

type receivedShareAuditGrants struct {
	resource *sharegrant.Resource
	grants   []sharegrant.Grant
	err      error
}

func (r receivedShareAuditGrants) GetAccessibleGrants(context.Context, string, string) (*sharegrant.Resource, []sharegrant.Grant, error) {
	return r.resource, r.grants, r.err
}
func (r receivedShareAuditGrants) GetResourceIDByLegacyShareID(context.Context, string) (string, error) {
	return "", nil
}
func (r receivedShareAuditGrants) ListReceivedResources(context.Context, string, time.Time) ([]sharegrant.ReceivedResource, error) {
	return nil, nil
}
func (r receivedShareAuditGrants) MoveOwnerPaths(context.Context, string, string, string) error {
	return nil
}
func (r receivedShareAuditGrants) DeleteOwnerPaths(context.Context, string, string) error { return nil }

type receivedShareAuditRepo struct{ item *share.ShareItem }

func (r *receivedShareAuditRepo) Create(_ context.Context, item *share.ShareItem) error {
	r.item = item
	return nil
}
func (r *receivedShareAuditRepo) GetByToken(context.Context, string) (*share.ShareItem, error) {
	return r.item, nil
}
func (r *receivedShareAuditRepo) GetByUserID(context.Context, string) ([]*share.ShareItem, error) {
	return nil, nil
}
func (r *receivedShareAuditRepo) DeleteByToken(context.Context, string) error     { return nil }
func (r *receivedShareAuditRepo) IncrementView(context.Context, string) error     { return nil }
func (r *receivedShareAuditRepo) IncrementDownload(context.Context, string) error { return nil }

type receivedShareAuditUsers struct{ users map[string]*user.User }

func (r *receivedShareAuditUsers) FindByUsername(context.Context, string) (*user.User, error) {
	return nil, nil
}
func (r *receivedShareAuditUsers) FindByWalletAddress(context.Context, string) (*user.User, error) {
	return nil, nil
}
func (r *receivedShareAuditUsers) FindByEmail(context.Context, string) (*user.User, error) {
	return nil, nil
}
func (r *receivedShareAuditUsers) FindByID(_ context.Context, id string) (*user.User, error) {
	return r.users[id], nil
}
func (r *receivedShareAuditUsers) Save(context.Context, *user.User) error               { return nil }
func (r *receivedShareAuditUsers) Delete(context.Context, string) error                 { return nil }
func (r *receivedShareAuditUsers) List(context.Context) ([]*user.User, error)           { return nil, nil }
func (r *receivedShareAuditUsers) UpdateUsedSpace(context.Context, string, int64) error { return nil }
func (r *receivedShareAuditUsers) UpdateUsedSpaceDelta(context.Context, string, int64) (int64, error) {
	return 0, nil
}
func (r *receivedShareAuditUsers) UpdateQuota(context.Context, string, int64) error { return nil }

var _ repository.SharedResourceGrantRepository = receivedShareAuditGrants{}
