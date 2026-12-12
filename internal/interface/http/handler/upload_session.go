package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/yeying-community/warehouse/internal/application/service"
	"github.com/yeying-community/warehouse/internal/domain/auth"
	"github.com/yeying-community/warehouse/internal/domain/shareuser"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
	"github.com/yeying-community/warehouse/internal/interface/http/middleware"
	"go.uber.org/zap"
)

type UploadSessionHandler struct {
	service *service.UploadSessionService
	logger  *zap.Logger
}

type uploadSessionResponse struct {
	ID           string                      `json:"id"`
	Scope        string                      `json:"scope"`
	Path         string                      `json:"path"`
	ShareID      string                      `json:"shareId,omitempty"`
	ResourceID   string                      `json:"resourceId,omitempty"`
	Size         int64                       `json:"size"`
	ChunkSize    int64                       `json:"chunkSize"`
	FileName     string                      `json:"fileName"`
	ContentType  string                      `json:"contentType,omitempty"`
	LastModified int64                       `json:"lastModified,omitempty"`
	Status       string                      `json:"status"`
	CreatedAt    string                      `json:"createdAt"`
	UpdatedAt    string                      `json:"updatedAt"`
	ExpiresAt    string                      `json:"expiresAt"`
	Parts        []service.UploadSessionPart `json:"parts"`
}

func NewUploadSessionHandler(uploadService *service.UploadSessionService, logger *zap.Logger) *UploadSessionHandler {
	return &UploadSessionHandler{service: uploadService, logger: logger}
}

// Routing may inspect a small JSON command at ingress and forward the original
// bytes. File data and upload parts are streamed without buffering.
func decodeForwardableJSON(w http.ResponseWriter, r *http.Request, out any) error {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		return err
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	return json.Unmarshal(data, out)
}

func (h *UploadSessionHandler) HandleCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		WriteErrorResponse(w, r, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
		return
	}
	u, ok := middleware.GetUserFromContext(r.Context())
	if !ok {
		WriteErrorResponse(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}
	var req service.UploadSessionCreateInput
	if middleware.HasStorageOwnerRouting(r.Context()) {
		if err := decodeForwardableJSON(w, r, &req); err != nil {
			WriteErrorResponse(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid request body")
			return
		}
		owner, err := h.service.RoutingOwner(r.Context(), u, req)
		if err != nil {
			h.writeError(w, r, err)
			return
		}
		release, local := middleware.ServeStorageOwner(w, r, owner)
		if !local {
			return
		}
		defer release()
	} else if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteErrorResponse(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid request body")
		return
	}
	session, err := h.service.Create(r.Context(), u, req)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusCreated, buildUploadSessionResponse(session))
}

func (h *UploadSessionHandler) HandleItem(w http.ResponseWriter, r *http.Request) {
	const prefix = "/api/v1/public/uploads/sessions/"
	rest := strings.TrimPrefix(r.URL.Path, prefix)
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		WriteErrorResponse(w, r, http.StatusBadRequest, "INVALID_REQUEST", "session id is required")
		return
	}
	id := parts[0]
	var guard func() (func(), bool)
	if middleware.HasStorageOwnerRouting(r.Context()) {
		u, ok := middleware.GetUserFromContext(r.Context())
		if !ok {
			h.writeError(w, r, service.ErrUploadSessionForbidden)
			return
		}
		owner, err := h.service.SessionRoutingOwner(u.ID, id)
		if err != nil {
			h.writeError(w, r, err)
			return
		}
		var local bool
		guard, local = middleware.RouteStorageOwner(w, r, owner)
		if !local {
			return
		}
	}
	switch {
	case len(parts) == 1 && r.Method == http.MethodGet:
		h.handleGet(w, r, id)
	case len(parts) == 1 && r.Method == http.MethodDelete:
		h.handleAbort(w, r, id)
	case len(parts) == 2 && parts[1] == "complete" && r.Method == http.MethodPost:
		h.handleComplete(w, r, id, guard)
	case len(parts) == 3 && parts[1] == "parts" && r.Method == http.MethodPut:
		partNumber, err := strconv.Atoi(parts[2])
		if err != nil || partNumber < 1 {
			WriteErrorResponse(w, r, http.StatusBadRequest, "INVALID_PART", "invalid part number")
			return
		}
		h.handleUploadPart(w, r, id, partNumber)
	default:
		WriteErrorResponse(w, r, http.StatusNotFound, "NOT_FOUND", "not found")
	}
}

func (h *UploadSessionHandler) handleGet(w http.ResponseWriter, r *http.Request, id string) {
	u, ok := middleware.GetUserFromContext(r.Context())
	if !ok {
		WriteErrorResponse(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}
	session, err := h.service.Get(r.Context(), u, id)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, buildUploadSessionResponse(session))
}

func (h *UploadSessionHandler) handleUploadPart(w http.ResponseWriter, r *http.Request, id string, partNumber int) {
	service.ClearUploadDeadlines(w, h.logger)
	u, ok := middleware.GetUserFromContext(r.Context())
	if !ok {
		WriteErrorResponse(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}
	checksum := uploadSessionPartChecksum(r)
	if checksum == "" {
		WriteErrorResponse(w, r, http.StatusBadRequest, "CHECKSUM_REQUIRED", "checksum is required")
		return
	}
	session, part, err := h.service.UploadPart(r.Context(), u, id, partNumber, checksum, r.Body)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"session": buildUploadSessionResponse(session),
		"part":    part,
	})
}

func (h *UploadSessionHandler) handleComplete(w http.ResponseWriter, r *http.Request, id string, guard func() (func(), bool)) {
	u, ok := middleware.GetUserFromContext(r.Context())
	if !ok {
		WriteErrorResponse(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}
	var pin func() (func(), error)
	if guard != nil {
		pin = func() (func(), error) {
			release, ok := guard()
			if !ok {
				return nil, repository.ErrStorageOwnerUnavailable
			}
			return release, nil
		}
	}
	session, err := h.service.CompleteWithGuard(r.Context(), u, id, pin)
	if errors.Is(err, repository.ErrStorageOwnerUnavailable) {
		return // The owner router has sent the retryable response.
	}
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, buildUploadSessionResponse(session))
}

func (h *UploadSessionHandler) handleAbort(w http.ResponseWriter, r *http.Request, id string) {
	u, ok := middleware.GetUserFromContext(r.Context())
	if !ok {
		WriteErrorResponse(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}
	if err := h.service.Abort(r.Context(), u, id); err != nil {
		h.writeError(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]bool{"aborted": true})
}

func buildUploadSessionResponse(session *service.UploadSession) uploadSessionResponse {
	if session == nil {
		return uploadSessionResponse{Parts: []service.UploadSessionPart{}}
	}
	return uploadSessionResponse{
		ID:           session.ID,
		Scope:        session.Scope,
		Path:         session.TargetPath,
		ShareID:      session.ShareID,
		ResourceID:   session.ResourceID,
		Size:         session.Size,
		ChunkSize:    session.ChunkSize,
		FileName:     session.FileName,
		ContentType:  session.ContentType,
		LastModified: session.LastModified,
		Status:       session.Status,
		CreatedAt:    session.CreatedAt.Format(timeLayout),
		UpdatedAt:    session.UpdatedAt.Format(timeLayout),
		ExpiresAt:    session.ExpiresAt.Format(timeLayout),
		Parts:        service.UploadSessionParts(session),
	}
}

func (h *UploadSessionHandler) writeJSON(w http.ResponseWriter, code int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(data); err != nil && h.logger != nil {
		h.logger.Error("failed to write upload session response", zap.Error(err))
	}
}

func uploadSessionPartChecksum(r *http.Request) string {
	if r == nil {
		return ""
	}
	if value := strings.TrimSpace(r.Header.Get("X-Warehouse-Checksum-SHA256")); value != "" {
		return value
	}
	return strings.TrimSpace(r.Header.Get("x-amz-checksum-sha256"))
}

func (h *UploadSessionHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, service.ErrUploadSessionNotFound):
		WriteErrorResponse(w, r, http.StatusNotFound, "NOT_FOUND", "not found")
	case errors.Is(err, service.ErrUploadSessionForbidden), errors.Is(err, auth.ErrAppScopeDenied), errors.Is(err, auth.ErrAppScopeRequired):
		WriteErrorResponse(w, r, http.StatusForbidden, "FORBIDDEN", "forbidden")
	case errors.Is(err, service.ErrUploadSessionTooLarge):
		WriteErrorResponse(w, r, http.StatusRequestEntityTooLarge, "QUOTA_EXCEEDED", err.Error())
	case errors.Is(err, service.ErrUploadSessionChecksum):
		WriteErrorResponse(w, r, http.StatusBadRequest, "INVALID_CHECKSUM", err.Error())
	case errors.Is(err, service.ErrUploadSessionInvalid):
		WriteErrorResponse(w, r, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
	case errors.Is(err, shareuser.ErrShareNotFound):
		WriteErrorResponse(w, r, http.StatusNotFound, "NOT_FOUND", "not found")
	case errors.Is(err, shareuser.ErrShareExpired):
		WriteErrorResponse(w, r, http.StatusGone, "SHARE_EXPIRED", "share expired")
	default:
		if h.logger != nil {
			h.logger.Error("upload session error", zap.Error(err))
		}
		WriteErrorResponse(w, r, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
	}
}
