package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/yeying-community/warehouse/internal/application/service"
	"github.com/yeying-community/warehouse/internal/domain/auth"
	"github.com/yeying-community/warehouse/internal/domain/share"
	"github.com/yeying-community/warehouse/internal/interface/http/middleware"
	"go.uber.org/zap"
)

const PublicShareFromResourcePath = middleware.PublicShareFromResourcePath

const (
	publicShareDeriveRateLimit       int64 = 30
	publicShareDeriveRateLimitScope        = "public-share-links:derive"
	publicShareDeriveRateLimitWindow       = time.Minute
)

type PublicShareRateLimitStore interface {
	Allow(context.Context, string, string, int64, time.Duration) (bool, time.Duration, error)
}

// ShareHandler 文件分享处理器
type ShareHandler struct {
	shareService *service.ShareService
	rateLimiter  PublicShareRateLimitStore
	logger       *zap.Logger
}

// NewShareHandler 创建分享处理器
func NewShareHandler(shareService *service.ShareService, logger *zap.Logger) *ShareHandler {
	return &ShareHandler{
		shareService: shareService,
		logger:       logger,
	}
}

func (h *ShareHandler) SetPublicShareRateLimiter(limiter PublicShareRateLimitStore) {
	h.rateLimiter = limiter
}

// HandleCreate 创建分享链接
func (h *ShareHandler) HandleCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	u, ok := middleware.GetUserFromContext(r.Context())
	if !ok {
		h.logger.Error("user not found in context")
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var req struct {
		Path         string `json:"path"`
		Mode         string `json:"mode"`
		ExpiresIn    int64  `json:"expiresIn"`
		ExpiresValue int64  `json:"expiresValue"`
		ExpiresUnit  string `json:"expiresUnit"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.logger.Warn("invalid request body", zap.Error(err))
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Path) == "" {
		http.Error(w, "path is required", http.StatusBadRequest)
		return
	}

	item, err := h.shareService.Create(r.Context(), u, req.Path, service.ShareCreateInput{
		Mode: req.Mode,
		Expiry: service.ShareExpiryInput{
			ExpiresIn:    req.ExpiresIn,
			ExpiresValue: req.ExpiresValue,
			ExpiresUnit:  req.ExpiresUnit,
		},
	})
	if err != nil {
		if errors.Is(err, auth.ErrAppScopeDenied) || errors.Is(err, auth.ErrAppScopeRequired) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		h.logger.Error("failed to create share",
			zap.String("username", u.Username),
			zap.String("path", req.Path),
			zap.Error(err))
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	h.writeShareCreateResponse(w, r, item)
}

func (h *ShareHandler) writeShareCreateResponse(w http.ResponseWriter, r *http.Request, item *share.ShareItem) {
	h.writeShareCreateResponseWithStatus(w, r, item, http.StatusOK)
}

func (h *ShareHandler) writeShareCreateResponseWithStatus(w http.ResponseWriter, r *http.Request, item *share.ShareItem, status int) {
	resp := map[string]any{
		"token":         item.Token,
		"name":          item.Name,
		"path":          item.Path,
		"isDir":         item.IsDir,
		"mode":          item.Mode,
		"url":           h.buildShareURL(r, item.Token, item.Name, item.IsDir),
		"viewCount":     item.ViewCount,
		"downloadCount": item.DownloadCount,
	}
	if item.ExpiresAt != nil {
		resp["expiresAt"] = item.ExpiresAt.Format(timeLayout)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		h.logger.Error("failed to encode response", zap.Error(err))
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *ShareHandler) HandleCreateFromReceivedResource(w http.ResponseWriter, r *http.Request) {
	u, ok := middleware.GetUserFromContext(r.Context())
	if r.Method != http.MethodPost {
		if ok {
			h.auditReceivedShareDerive(r, u.ID, "", "method_not_allowed", http.StatusMethodNotAllowed)
		}
		middleware.WriteAPIError(w, r, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
		return
	}
	if !ok {
		middleware.WriteAPIError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
		return
	}
	var req struct {
		ResourceID   string `json:"resourceId"`
		RelativePath string `json:"relativePath"`
		Mode         string `json:"mode"`
		ExpiresValue int64  `json:"expiresValue"`
		ExpiresUnit  string `json:"expiresUnit"`
	}
	var decodeErr error
	if middleware.HasStorageOwnerRouting(r.Context()) || r.URL.Path == PublicShareFromResourcePath {
		decodeErr = decodeForwardableJSON(w, r, &req)
	} else {
		decodeErr = json.NewDecoder(r.Body).Decode(&req)
	}
	if decodeErr != nil || strings.TrimSpace(req.ResourceID) == "" {
		h.auditReceivedShareDerive(r, u.ID, req.ResourceID, "invalid_argument", http.StatusBadRequest)
		middleware.WriteAPIError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "resourceId is required")
		return
	}
	if !middleware.IsStorageOwnerForwarded(r.Context()) {
		if h.rateLimiter == nil {
			h.auditReceivedShareDerive(r, u.ID, req.ResourceID, "rate_limit_unavailable", http.StatusServiceUnavailable)
			middleware.WriteAPIError(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "share creation is temporarily unavailable")
			return
		}
		allowed, retryAfter, err := h.rateLimiter.Allow(r.Context(), publicShareDeriveRateLimitScope, u.ID, publicShareDeriveRateLimit, publicShareDeriveRateLimitWindow)
		if err != nil {
			if h.logger != nil {
				h.logger.Warn("public share rate limit unavailable",
					zap.String("request_id", middleware.RequestID(r.Context())),
					zap.String("actor_user_id", u.ID),
					zap.String("resource_id", auditResourceID(req.ResourceID)),
					zap.Error(err))
			}
			h.auditReceivedShareDerive(r, u.ID, req.ResourceID, "rate_limit_unavailable", http.StatusServiceUnavailable)
			middleware.WriteAPIError(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "share creation is temporarily unavailable")
			return
		}
		if !allowed {
			seconds := int64((retryAfter + time.Second - 1) / time.Second)
			if seconds < 1 {
				seconds = 1
			}
			w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
			h.auditReceivedShareDerive(r, u.ID, req.ResourceID, "rate_limited", http.StatusTooManyRequests)
			middleware.WriteAPIError(w, r, http.StatusTooManyRequests, "TOO_MANY_REQUESTS", "share creation rate limit exceeded")
			return
		}
	}
	ownerID, err := h.shareService.ReceivedResourceOwner(r.Context(), u, req.ResourceID)
	if err != nil {
		if errors.Is(err, service.ErrReceivedResourceForbidden) {
			h.auditReceivedShareDerive(r, u.ID, req.ResourceID, "forbidden", http.StatusForbidden)
			middleware.WriteAPIError(w, r, http.StatusForbidden, "FORBIDDEN", "resource is not currently readable")
			return
		}
		if errors.Is(err, service.ErrReceivedResourceUnavailable) {
			h.auditReceivedShareDerive(r, u.ID, req.ResourceID, "service_unavailable", http.StatusServiceUnavailable)
			middleware.WriteAPIError(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "shared resource service is temporarily unavailable")
			return
		}
		if h.logger != nil {
			h.logger.Error("failed to resolve received share owner", zap.Error(err),
				zap.String("request_id", middleware.RequestID(r.Context())), zap.String("actor_user_id", u.ID))
		}
		h.auditReceivedShareDerive(r, u.ID, req.ResourceID, "internal_error", http.StatusInternalServerError)
		middleware.WriteAPIError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to resolve shared resource")
		return
	}
	release, local := middleware.ServeStorageOwner(w, r, ownerID)
	if !local {
		return
	}
	defer release()
	item, err := h.shareService.CreateFromReceivedResource(r.Context(), u, req.ResourceID, req.RelativePath, service.ShareCreateInput{Mode: req.Mode, Expiry: service.ShareExpiryInput{ExpiresValue: req.ExpiresValue, ExpiresUnit: req.ExpiresUnit}})
	if err != nil {
		switch {
		case errors.Is(err, service.ErrReceivedResourceForbidden):
			h.auditReceivedShareDerive(r, u.ID, req.ResourceID, "forbidden", http.StatusForbidden)
			middleware.WriteAPIError(w, r, http.StatusForbidden, "FORBIDDEN", "resource is not currently readable")
		case errors.Is(err, service.ErrReceivedResourceFileMissing):
			h.auditReceivedShareDerive(r, u.ID, req.ResourceID, "not_found", http.StatusNotFound)
			middleware.WriteAPIError(w, r, http.StatusNotFound, "NOT_FOUND", "shared file not found")
		case errors.Is(err, service.ErrReceivedResourceUnavailable):
			h.auditReceivedShareDerive(r, u.ID, req.ResourceID, "service_unavailable", http.StatusServiceUnavailable)
			middleware.WriteAPIError(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "shared resource service is temporarily unavailable")
		case errors.Is(err, service.ErrInvalidReceivedShareRequest), errors.Is(err, share.ErrInvalidShare):
			h.auditReceivedShareDerive(r, u.ID, req.ResourceID, "invalid_argument", http.StatusBadRequest)
			middleware.WriteAPIError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "share request is invalid")
		default:
			if h.logger != nil {
				h.logger.Error("failed to create public share from received resource", zap.Error(err))
			}
			h.auditReceivedShareDerive(r, u.ID, req.ResourceID, "internal_error", http.StatusInternalServerError)
			middleware.WriteAPIError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to create share")
		}
		return
	}
	h.auditReceivedShareDerive(r, u.ID, req.ResourceID, "created", http.StatusCreated)
	h.writeShareCreateResponseWithStatus(w, r, item, http.StatusCreated)
}

func (h *ShareHandler) auditReceivedShareDerive(r *http.Request, actorID, resourceID, outcome string, status int) {
	if h.logger == nil {
		return
	}
	h.logger.Info("public share link derivation audit",
		zap.String("event", "public_share.links.derive"),
		zap.String("action", "derive"),
		zap.String("outcome", outcome),
		zap.Int("status", status),
		zap.String("request_id", middleware.RequestID(r.Context())),
		zap.String("actor_user_id", actorID),
		zap.String("resource_id", auditResourceID(resourceID)),
		zap.Time("occurred_at", time.Now().UTC()),
	)
}

func auditResourceID(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 256 {
		return value[:256]
	}
	return value
}

// HandleList 获取分享列表
func (h *ShareHandler) HandleList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	u, ok := middleware.GetUserFromContext(r.Context())
	if !ok {
		h.logger.Error("user not found in context")
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	items, err := h.shareService.List(r.Context(), u)
	if err != nil {
		if errors.Is(err, auth.ErrAppScopeDenied) || errors.Is(err, auth.ErrAppScopeRequired) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		h.logger.Error("failed to list share items",
			zap.String("username", u.Username),
			zap.Error(err))
		http.Error(w, "Failed to list share items", http.StatusInternalServerError)
		return
	}

	// A re-shared file lives in the original owner's tree. Legacy links may
	// have no resource ID, but must still be distinguished from owned files.
	type receivedSource struct {
		ResourceID string `json:"resourceId,omitempty"`
	}
	type itemResp struct {
		Token          string          `json:"token"`
		Name           string          `json:"name"`
		Path           string          `json:"path"`
		Mode           string          `json:"mode"`
		URL            string          `json:"url"`
		ViewCount      int64           `json:"viewCount"`
		DownloadCount  int64           `json:"downloadCount"`
		ExpiresAt      string          `json:"expiresAt,omitempty"`
		CreatedAt      string          `json:"createdAt"`
		IsDir          bool            `json:"isDir"`
		ReceivedSource *receivedSource `json:"receivedSource,omitempty"`
	}

	resp := struct {
		Items []itemResp `json:"items"`
	}{
		Items: make([]itemResp, 0, len(items)),
	}

	for _, item := range items {
		rsp := itemResp{
			Token:         item.Token,
			Name:          item.Name,
			Path:          item.Path,
			IsDir:         item.IsDir,
			Mode:          item.Mode,
			URL:           h.buildShareURL(r, item.Token, item.Name, item.IsDir),
			ViewCount:     item.ViewCount,
			DownloadCount: item.DownloadCount,
			CreatedAt:     item.CreatedAt.Format(timeLayout),
		}
		if item.UserID != u.ID || item.SourceResourceID != "" || item.SourceShareID != "" {
			rsp.ReceivedSource = &receivedSource{ResourceID: item.SourceResourceID}
		}
		if item.ExpiresAt != nil {
			rsp.ExpiresAt = item.ExpiresAt.Format(timeLayout)
		}
		resp.Items = append(resp.Items, rsp)
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		h.logger.Error("failed to encode response", zap.Error(err))
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// HandleRevoke 取消分享
func (h *ShareHandler) HandleRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	u, ok := middleware.GetUserFromContext(r.Context())
	if !ok {
		h.logger.Error("user not found in context")
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.logger.Warn("invalid request body", zap.Error(err))
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Token) == "" {
		http.Error(w, "token is required", http.StatusBadRequest)
		return
	}

	if err := h.shareService.Revoke(r.Context(), u, req.Token); err != nil {
		if errors.Is(err, auth.ErrAppScopeDenied) || errors.Is(err, auth.ErrAppScopeRequired) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		h.logger.Error("failed to revoke share",
			zap.String("username", u.Username),
			zap.String("token", req.Token),
			zap.Error(err))
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte(`{"message":"revoked successfully"}`)); err != nil {
		h.logger.Error("failed to write response", zap.Error(err))
	}
}

// HandleAccess 访问分享链接（公开）
func (h *ShareHandler) HandleAccess(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	token, hasFilename := parseShareAccessPath(r.URL.Path)
	if token == "" {
		http.NotFound(w, r)
		return
	}

	metadata, err := h.shareService.ResolveMetadata(r.Context(), token)
	if err != nil {
		h.writePublicShareError(w, r, err)
		return
	}
	release, local := middleware.ServeStorageOwner(w, r, metadata.UserID)
	if !local {
		return
	}
	defer release()
	if metadata.IsDir {
		if hasFilename {
			http.NotFound(w, r)
			return
		}
		location := "/share/" + url.PathEscape(token)
		if paths := r.URL.Query()["path"]; len(paths) > 0 {
			location += "?" + url.Values{"path": paths}.Encode()
		}
		http.Redirect(w, r, location, http.StatusFound)
		return
	}
	item, file, info, err := h.shareService.Resolve(r.Context(), token)
	if err != nil {
		h.writePublicShareError(w, r, err)
		return
	}
	defer file.Close()

	if !hasFilename {
		location := h.buildShareURL(r, item.Token, item.Name, item.IsDir)
		if r.URL.RawQuery != "" {
			location += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, location, http.StatusFound)
		return
	}

	if shouldCountAccess(r) {
		_ = h.shareService.IncrementView(r.Context(), token)
		if r.Method == http.MethodGet && !item.IsPreviewMode() {
			_ = h.shareService.IncrementDownload(r.Context(), token)
		}
	}

	if item.IsPreviewMode() {
		setInlineContentDisposition(w, item.Name)
	} else {
		setAttachmentContentDisposition(w, item.Name)
	}

	http.ServeContent(w, r, item.Name, info.ModTime(), file)
}

func (h *ShareHandler) HandleDirectoryAccess(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	trimmed := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/public/share/directory/"), "/")
	parts := strings.SplitN(trimmed, "/", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
		http.NotFound(w, r)
		return
	}
	token, action := parts[0], parts[1]
	if middleware.HasStorageOwnerRouting(r.Context()) {
		item, err := h.shareService.ResolveMetadata(r.Context(), token)
		if err != nil {
			h.writePublicShareError(w, r, err)
			return
		}
		release, local := middleware.ServeStorageOwner(w, r, item.UserID)
		if !local {
			return
		}
		defer release()
	}
	w.Header().Set("Cache-Control", "no-store")
	switch action {
	case "entries":
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		item, entries, hasMore, err := h.shareService.ResolvePublicDirectory(r.Context(), token, r.URL.Query().Get("path"), offset, limit)
		if err != nil {
			h.writePublicShareError(w, r, err)
			return
		}
		if r.Method == http.MethodGet && r.URL.Query().Get("path") == "" && offset == 0 {
			_ = h.shareService.IncrementView(r.Context(), token)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			Name    string                     `json:"name"`
			Mode    string                     `json:"mode"`
			Path    string                     `json:"path"`
			Entries []service.PublicShareEntry `json:"entries"`
			Offset  int                        `json:"offset"`
			Limit   int                        `json:"limit"`
			HasMore bool                       `json:"hasMore"`
		}{Name: item.Name, Mode: item.Mode, Path: r.URL.Query().Get("path"), Entries: entries, Offset: max(0, offset), Limit: normalizedShareLimit(limit), HasMore: hasMore})
	case "download":
		relativePath := r.URL.Query().Get("path")
		if relativePath == "" {
			http.NotFound(w, r)
			return
		}
		item, file, info, err := h.shareService.ResolvePublicFile(r.Context(), token, relativePath)
		if err != nil {
			h.writePublicShareError(w, r, err)
			return
		}
		defer file.Close()
		if shouldCountAccess(r) && r.Method == http.MethodGet {
			_ = h.shareService.IncrementDownload(r.Context(), token)
		}
		if item.IsPreviewMode() {
			setInlineContentDisposition(w, filepath.Base(relativePath))
		} else {
			setAttachmentContentDisposition(w, filepath.Base(relativePath))
		}
		http.ServeContent(w, r, filepath.Base(relativePath), info.ModTime(), file)
	default:
		http.NotFound(w, r)
	}
}

func normalizedShareLimit(limit int) int {
	if limit <= 0 || limit > 200 {
		return 100
	}
	return limit
}

func (h *ShareHandler) writePublicShareError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, share.ErrShareNotFound) || errors.Is(err, share.ErrInvalidShare) || errors.Is(err, os.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if errors.Is(err, share.ErrShareExpired) {
		http.Error(w, "share expired", http.StatusGone)
		return
	}
	h.logger.Error("failed to resolve share", zap.Error(err))
	http.Error(w, "Internal server error", http.StatusInternalServerError)
}

func (h *ShareHandler) buildShareURL(r *http.Request, token, fileName string, isDir bool) string {
	origin := requestOrigin(r)
	if isDir {
		return origin + "/share/" + url.PathEscape(token)
	}
	if strings.TrimSpace(fileName) == "" {
		return origin + "/api/v1/public/share/" + token
	}
	return origin + "/api/v1/public/share/" + token + "/" + url.PathEscape(fileName)
}

const timeLayout = "2006-01-02 15:04:05"

func shouldCountAccess(r *http.Request) bool {
	rangeHeader := r.Header.Get("Range")
	if rangeHeader == "" {
		return true
	}
	// 只统计首段请求，避免 Range 分片导致计数膨胀
	return strings.HasPrefix(rangeHeader, "bytes=0-")
}

func parseShareAccessPath(requestPath string) (token string, hasFilename bool) {
	sharePath := strings.TrimPrefix(requestPath, "/api/v1/public/share/")
	sharePath = strings.Trim(sharePath, "/")
	if sharePath == "" {
		return "", false
	}
	parts := strings.Split(sharePath, "/")
	return parts[0], len(parts) > 1
}
