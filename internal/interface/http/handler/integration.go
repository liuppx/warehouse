package handler

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/yeying-community/warehouse/internal/application/service"
	"github.com/yeying-community/warehouse/internal/domain/toolcredential"
	"github.com/yeying-community/warehouse/internal/domain/user"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/crypto"
	"github.com/yeying-community/warehouse/internal/interface/http/middleware"
	"go.uber.org/zap"
)

const integrationRequestTTL = 10 * time.Minute
const integrationCodeTTL = time.Minute
const integrationReplayTTL = 10 * time.Minute

type IntegrationHandler struct {
	config      *config.Config
	db          *sql.DB
	objects     *service.ObjectService
	secretBox   *crypto.SecretBox
	tokenHasher *crypto.TokenHasher
	logger      *zap.Logger
}

type integrationAuthorization struct {
	ID                         string
	RequestID                  string
	ClientID                   string
	ClientName                 string
	OwnerUserID                sql.NullString
	RedirectURI                string
	State                      string
	CodeChallenge              string
	RequestedScopes            pq.StringArray
	ApprovedScopes             pq.StringArray
	PathPrefixes               pq.StringArray
	Status                     string
	RequestExpiresAt           time.Time
	RequestedAccessExpiresAt   time.Time
	AccessExpiresAt            sql.NullTime
	CreatedAt                  time.Time
	CodeHash                   sql.NullString
	CodeExpiresAt              sql.NullTime
	CodeConsumedAt             sql.NullTime
	CreateRequestHash          sql.NullString
	ApprovalIdempotencyHash    sql.NullString
	ApprovalRequestHash        sql.NullString
	ApprovalResponseCiphertext sql.NullString
	ExchangeIdempotencyHash    sql.NullString
	ExchangeRequestHash        sql.NullString
	ExchangeResponseCiphertext sql.NullString
	ExchangeResponseExpiresAt  sql.NullTime
	CredentialID               sql.NullString
}

const integrationIdentityColumns = `id, request_id, client_id, client_name, owner_user_id, redirect_uri, state,
	code_challenge, requested_scopes, approved_scopes, path_prefixes, `
const integrationLifetimeColumns = `, request_expires_at, requested_access_expires_at, access_expires_at, created_at,
	code_hash, code_expires_at, code_consumed_at, create_request_hash,
	approval_idempotency_hash, approval_request_hash, approval_response_ciphertext,
	exchange_idempotency_hash, exchange_request_hash, exchange_response_ciphertext, exchange_response_expires_at, credential_id`

const integrationAuthorizationColumns = integrationIdentityColumns + "status" + integrationLifetimeColumns

// Reads and pagination filters must agree even without a background expiry job.
// Mutations still use the stored status and check their own deadlines.
const integrationDisplayStatus = `CASE
    WHEN status='pending' AND request_expires_at <= (NOW() AT TIME ZONE 'UTC') THEN 'expired'
    WHEN status='approved' AND code_expires_at <= (NOW() AT TIME ZONE 'UTC') THEN 'expired'
    WHEN status IN ('approved','active') AND access_expires_at <= (NOW() AT TIME ZONE 'UTC') THEN 'expired'
    ELSE status END`
const integrationViewColumns = integrationIdentityColumns + integrationDisplayStatus + integrationLifetimeColumns

func NewIntegrationHandler(cfg *config.Config, db *sql.DB, objects *service.ObjectService, logger *zap.Logger) (*IntegrationHandler, error) {
	if cfg == nil || db == nil {
		return nil, nil
	}
	// Viewing and revoking grants do not depend on Node or the exchange key.
	if cfg.Integrations.ExchangeMasterKey == "" {
		return &IntegrationHandler{config: cfg, db: db, objects: objects, tokenHasher: crypto.NewTokenHasher(), logger: logger}, nil
	}
	secretBox, err := crypto.NewSecretBoxBase64(cfg.Integrations.ExchangeMasterKey)
	if err != nil {
		return nil, fmt.Errorf("initialize integration exchange encryption: %w", err)
	}
	return &IntegrationHandler{config: cfg, db: db, objects: objects, secretBox: secretBox, tokenHasher: crypto.NewTokenHasher(), logger: logger}, nil
}

func (h *IntegrationHandler) HandleCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		h.writeError(w, r, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "method not allowed")
		return
	}
	key, ok := h.idempotencyKey(w, r)
	if !ok {
		return
	}
	var request struct {
		AppID               string   `json:"appId"`
		RedirectURI         string   `json:"redirectUri"`
		State               string   `json:"state"`
		CodeChallenge       string   `json:"codeChallenge"`
		CodeChallengeMethod string   `json:"codeChallengeMethod"`
		Scopes              []string `json:"scopes"`
		ExpiresIn           int      `json:"expiresIn"`
	}
	if !h.decodeJSON(w, r, &request) {
		return
	}
	if !h.allowRate(w, r, "public", "authorization.create", 60) {
		return
	}

	if len(request.State) < 22 || len(request.State) > 256 || strings.TrimSpace(request.State) != request.State {
		h.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "redirectUri or state is invalid")
		return
	}
	challenge, err := base64.RawURLEncoding.DecodeString(request.CodeChallenge)
	if request.CodeChallengeMethod != "S256" || err != nil || len(challenge) != sha256.Size || base64.RawURLEncoding.EncodeToString(challenge) != request.CodeChallenge {
		h.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "codeChallenge must be a base64url SHA-256 challenge")
		return
	}
	scopes, valid := normalizeIntegrationScopes(request.Scopes)
	if !valid {
		h.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "scopes must contain asset:read or asset:write")
		return
	}
	if request.ExpiresIn == 0 {
		request.ExpiresIn = 2592000
	}
	if request.ExpiresIn != 86400 && request.ExpiresIn != 604800 && request.ExpiresIn != 2592000 {
		h.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "expiresIn must be 86400, 604800, or 2592000 seconds")
		return
	}
	origin := requestOrigin(r)
	if !config.ValidIntegrationOrigin(origin) {
		h.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid public Warehouse origin")
		return
	}
	client, ok := h.registeredApp(w, r, request.AppID, request.RedirectURI)
	if !ok {
		return
	}
	canonicalRequest, _ := json.Marshal(struct {
		RedirectURI string   `json:"redirectUri"`
		State       string   `json:"state"`
		Challenge   string   `json:"codeChallenge"`
		Scopes      []string `json:"scopes"`
		ExpiresIn   int      `json:"expiresIn"`
	}{request.RedirectURI, request.State, request.CodeChallenge, scopes, request.ExpiresIn})
	requestHash := integrationSHA256Hex(canonicalRequest)
	keyHash := integrationSHA256Hex([]byte(key))
	requestID, err := randomOpaque("wri_", 32)
	if err != nil {
		h.writeError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "could not create authorization request")
		return
	}
	authorizationID := "war_" + uuid.NewString()
	now := time.Now().UTC()
	expiresAt := now.Add(integrationRequestTTL)
	accessExpiresAt := now.Add(time.Duration(request.ExpiresIn) * time.Second)
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		h.internalError(w, r, "begin integration authorization", err)
		return
	}
	result, err := tx.ExecContext(r.Context(), `INSERT INTO warehouse_integration_authorizations
		(id, request_id, client_id, redirect_uri, state, code_challenge, requested_scopes,
		 requested_access_expires_at, request_expires_at, create_idempotency_hash, create_request_hash, created_at, updated_at, client_name)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$12,$13)
		ON CONFLICT (client_id, create_idempotency_hash) DO NOTHING`, authorizationID, requestID, client.ID, request.RedirectURI,
		request.State, request.CodeChallenge, pq.Array(scopes), accessExpiresAt, expiresAt, keyHash, requestHash, now, client.Name)
	if err != nil {
		_ = tx.Rollback()
		h.internalError(w, r, "create integration authorization", err)
		return
	}
	inserted, _ := result.RowsAffected()
	if inserted == 0 {
		item, findErr := scanIntegrationAuthorization(tx.QueryRowContext(r.Context(), `SELECT `+integrationAuthorizationColumns+`
			FROM warehouse_integration_authorizations WHERE client_id=$1 AND create_idempotency_hash=$2`, client.ID, keyHash))
		if findErr != nil {
			_ = tx.Rollback()
			h.internalError(w, r, "find integration authorization retry", findErr)
			return
		}
		if !item.CreateRequestHash.Valid || item.CreateRequestHash.String != requestHash {
			_ = tx.Rollback()
			h.writeError(w, r, http.StatusConflict, "CONFLICT", "idempotency key was already used with a different request")
			return
		}
		authorizationID, requestID, expiresAt, accessExpiresAt = item.ID, item.RequestID, item.RequestExpiresAt, item.RequestedAccessExpiresAt
	} else if err := h.insertAudit(r.Context(), tx, authorizationID, client.ID, "request.create", "", scopes, nil, "success", middleware.RequestID(r.Context())); err != nil {
		_ = tx.Rollback()
		h.internalError(w, r, "audit integration authorization", err)
		return
	}
	if err := tx.Commit(); err != nil {
		h.internalError(w, r, "commit integration authorization", err)
		return
	}
	authorizationURL := origin + "/authorize?requestid=" + url.QueryEscape(requestID)
	h.writeJSON(w, r, http.StatusCreated, map[string]any{"id": authorizationID, "requestId": requestID, "authorizationUrl": authorizationURL,
		"expiresAt": expiresAt.UTC().Format(time.RFC3339), "maxExpiresAt": accessExpiresAt.UTC().Format(time.RFC3339)})
}

func (h *IntegrationHandler) HandleMethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	h.writeError(w, r, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "method not allowed")
}

func (h *IntegrationHandler) HandleRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.writeError(w, r, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "method not allowed")
		return
	}
	currentUser, ok := h.currentUser(w, r)
	if !ok {
		return
	}
	if !h.allowRate(w, r, currentUser.ID, "authorization.request.read", 60) {
		return
	}
	requestID := strings.TrimPrefix(r.URL.Path, "/api/v2/public/integrations/requests/")
	if requestID == "" || strings.Contains(requestID, "/") {
		h.writeError(w, r, http.StatusNotFound, "NOT_FOUND", "authorization request was not found")
		return
	}
	item, err := scanIntegrationAuthorization(h.db.QueryRowContext(r.Context(), `SELECT `+integrationViewColumns+`
		FROM warehouse_integration_authorizations WHERE request_id=$1`, requestID))
	if errors.Is(err, sql.ErrNoRows) {
		h.writeError(w, r, http.StatusNotFound, "NOT_FOUND", "authorization request was not found")
		return
	}
	if err != nil {
		h.internalError(w, r, "read integration authorization request", err)
		return
	}
	if item.OwnerUserID.Valid && item.OwnerUserID.String != currentUser.ID {
		h.writeError(w, r, http.StatusNotFound, "NOT_FOUND", "authorization request was not found")
		return
	}
	client, ok := h.requestClient(w, r, item)
	if !ok {
		return
	}
	callback, _ := url.Parse(item.RedirectURI)
	h.writeJSON(w, r, http.StatusOK, map[string]any{"id": item.ID, "clientId": item.ClientID, "clientName": client.Name, "callbackOrigin": callback.Scheme + "://" + callback.Host,
		"scopes": []string(item.RequestedScopes), "expiresAt": item.RequestExpiresAt.UTC().Format(time.RFC3339),
		"maxExpiresAt": item.RequestedAccessExpiresAt.UTC().Format(time.RFC3339), "status": item.Status})
}

func (h *IntegrationHandler) HandleList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.writeError(w, r, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "method not allowed")
		return
	}
	currentUser, ok := h.currentUser(w, r)
	if !ok {
		return
	}
	if !h.allowRate(w, r, currentUser.ID, "authorization.list", 60) {
		return
	}
	pageSize := 50
	if raw := r.URL.Query().Get("pageSize"); raw != "" {
		if _, err := fmt.Sscanf(raw, "%d", &pageSize); err != nil || pageSize < 1 || pageSize > 100 {
			h.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "pageSize must be between 1 and 100")
			return
		}
	}
	offset := 0
	if token := r.URL.Query().Get("pageToken"); token != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil || len(decoded) > 16 {
			h.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "pageToken is invalid")
			return
		}
		if _, err := fmt.Sscanf(string(decoded), "%d", &offset); err != nil || offset < 0 {
			h.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "pageToken is invalid")
			return
		}
	}
	clientID := strings.TrimSpace(r.URL.Query().Get("clientId"))
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	query := `SELECT ` + integrationViewColumns + ` FROM warehouse_integration_authorizations WHERE owner_user_id=$1`
	args := []any{currentUser.ID}
	if clientID != "" {
		query += fmt.Sprintf(" AND client_id=$%d", len(args)+1)
		args = append(args, clientID)
	}
	if status != "" {
		query += fmt.Sprintf(" AND "+integrationDisplayStatus+"=$%d", len(args)+1)
		args = append(args, status)
	}
	query += fmt.Sprintf(" ORDER BY created_at DESC, id DESC LIMIT $%d OFFSET $%d", len(args)+1, len(args)+2)
	args = append(args, pageSize+1, offset)
	rows, err := h.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		h.internalError(w, r, "list integration authorizations", err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0, pageSize+1)
	for rows.Next() {
		item, scanErr := scanIntegrationAuthorization(rows)
		if scanErr != nil {
			h.internalError(w, r, "scan integration authorization", scanErr)
			return
		}
		items = append(items, h.authorizationView(item))
	}
	if err := rows.Err(); err != nil {
		h.internalError(w, r, "iterate integration authorizations", err)
		return
	}
	var nextPageToken any
	if len(items) > pageSize {
		items = items[:pageSize]
		nextPageToken = base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprint(offset + pageSize)))
	}
	h.writeJSON(w, r, http.StatusOK, map[string]any{"items": items, "nextPageToken": nextPageToken})
}

func (h *IntegrationHandler) HandleDetail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.writeError(w, r, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "method not allowed")
		return
	}
	currentUser, ok := h.currentUser(w, r)
	if !ok {
		return
	}
	if !h.allowRate(w, r, currentUser.ID, "authorization.read", 60) {
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/v2/public/integrations/authorizations/")
	if id == "" || strings.Contains(id, "/") || strings.Contains(id, ":") {
		h.writeError(w, r, http.StatusNotFound, "NOT_FOUND", "authorization was not found")
		return
	}
	item, err := scanIntegrationAuthorization(h.db.QueryRowContext(r.Context(), `SELECT `+integrationViewColumns+`
		FROM warehouse_integration_authorizations WHERE id=$1 AND owner_user_id=$2`, id, currentUser.ID))
	if errors.Is(err, sql.ErrNoRows) {
		h.writeError(w, r, http.StatusNotFound, "NOT_FOUND", "authorization was not found")
		return
	}
	if err != nil {
		h.internalError(w, r, "read integration authorization", err)
		return
	}
	h.writeJSON(w, r, http.StatusOK, h.authorizationView(item))
}

func (h *IntegrationHandler) HandleApprove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		h.writeError(w, r, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "method not allowed")
		return
	}
	currentUser, ok := h.currentUser(w, r)
	if !ok {
		return
	}
	if !h.allowRate(w, r, currentUser.ID, "authorization.approve", 20) {
		return
	}
	key, ok := h.idempotencyKey(w, r)
	if !ok {
		return
	}
	id := pathIDFromSuffix(r.URL.Path, "/api/v2/public/integrations/authorizations/", ":approve")
	if id == "" {
		h.writeError(w, r, http.StatusNotFound, "NOT_FOUND", "authorization request was not found")
		return
	}
	var request struct {
		Scopes       []string  `json:"scopes"`
		PathPrefixes []string  `json:"pathPrefixes"`
		ExpiresAt    time.Time `json:"expiresAt"`
	}
	if !h.decodeJSON(w, r, &request) {
		return
	}
	approvalRequestBytes, _ := json.Marshal(request)
	approvalRequestHash := integrationSHA256Hex(approvalRequestBytes)
	if request.ExpiresAt.IsZero() || !request.ExpiresAt.After(time.Now()) {
		h.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "expiresAt must be in the future")
		return
	}
	item, err := scanIntegrationAuthorization(h.db.QueryRowContext(r.Context(), `SELECT `+integrationAuthorizationColumns+`
		FROM warehouse_integration_authorizations WHERE id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		h.writeError(w, r, http.StatusNotFound, "NOT_FOUND", "authorization request was not found")
		return
	}
	if err != nil {
		h.internalError(w, r, "read integration authorization", err)
		return
	}
	if _, ok := h.requestClient(w, r, item); !ok {
		return
	}
	if item.Status == "approved" && item.OwnerUserID.Valid && item.OwnerUserID.String == currentUser.ID {
		keyHash := integrationSHA256Hex([]byte(key))
		if item.ApprovalIdempotencyHash.Valid && item.ApprovalIdempotencyHash.String == keyHash && item.ApprovalRequestHash.Valid && item.ApprovalRequestHash.String == approvalRequestHash && item.ApprovalResponseCiphertext.Valid && item.CodeExpiresAt.Valid && !item.CodeConsumedAt.Valid && time.Now().Before(item.CodeExpiresAt.Time) {
			plain, openErr := h.secretBox.Open(item.ApprovalResponseCiphertext.String)
			if openErr == nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(plain))
				return
			}
			h.internalError(w, r, "restore approval response", openErr)
			return
		}
		h.writeError(w, r, http.StatusConflict, "CONFLICT", "authorization request was already approved")
		return
	}
	if item.Status != "pending" || item.OwnerUserID.Valid {
		h.writeError(w, r, http.StatusConflict, "CONFLICT", "authorization request cannot be approved in its current state")
		return
	}
	if !time.Now().Before(item.RequestExpiresAt) {
		h.writeError(w, r, http.StatusGone, "GONE", "authorization request has expired")
		return
	}
	scopes, valid := normalizeIntegrationScopes(request.Scopes)
	if !valid || !isSubset(scopes, item.RequestedScopes) {
		h.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "approved scopes must be a non-empty subset of requested scopes")
		return
	}
	paths, valid := normalizeAssetPrefixes(request.PathPrefixes)
	if !valid || len(paths) == 0 {
		h.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "pathPrefixes must contain accessible directories under /personal, /apps, or /services")
		return
	}
	if request.ExpiresAt.IsZero() || !request.ExpiresAt.After(time.Now()) || request.ExpiresAt.After(item.RequestedAccessExpiresAt) {
		h.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "expiresAt must be in the future and within the requested duration")
		return
	}
	if !h.validateUserPaths(w, r, currentUser, paths, scopes) {
		return
	}
	code, err := randomOpaque("wac_", 32)
	if err != nil {
		h.writeError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "could not issue authorization code")
		return
	}
	redirect, _ := url.Parse(item.RedirectURI)
	redirect.Fragment = url.Values{"code": []string{code}, "state": []string{item.State}}.Encode()
	response := map[string]any{"id": item.ID, "status": "approved", "redirectUrl": redirect.String()}
	responseBytes, _ := json.Marshal(response)
	ciphertext, err := h.secretBox.Seal(string(responseBytes))
	if err != nil {
		h.internalError(w, r, "encrypt approval response", err)
		return
	}
	codeHash := integrationSHA256Hex([]byte(code))
	keyHash := integrationSHA256Hex([]byte(key))
	requestHash := approvalRequestHash
	now := time.Now().UTC()
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		h.internalError(w, r, "begin authorization approval", err)
		return
	}
	result, err := tx.ExecContext(r.Context(), `UPDATE warehouse_integration_authorizations SET
		owner_user_id=$1, status='approved', approved_scopes=$2, path_prefixes=$3,
		access_expires_at=$4, code_hash=$5, code_expires_at=$6,
		approval_idempotency_hash=$7, approval_request_hash=$8, approval_response_ciphertext=$9, updated_at=$10
		WHERE id=$11 AND status='pending' AND owner_user_id IS NULL AND request_expires_at>$10`, currentUser.ID,
		pq.Array(scopes), pq.Array(paths), request.ExpiresAt.UTC(), codeHash, now.Add(integrationCodeTTL), keyHash, requestHash, ciphertext, now, item.ID)
	if err != nil {
		_ = tx.Rollback()
		h.internalError(w, r, "approve integration authorization", err)
		return
	}
	updated, _ := result.RowsAffected()
	if updated == 0 {
		_ = tx.Rollback()
		h.writeError(w, r, http.StatusConflict, "CONFLICT", "authorization request changed before approval")
		return
	}
	if err := h.insertAudit(r.Context(), tx, item.ID, item.ClientID, "request.approve", currentUser.ID, scopes, paths, "success", middleware.RequestID(r.Context())); err != nil {
		_ = tx.Rollback()
		h.internalError(w, r, "audit authorization approval", err)
		return
	}
	if err := tx.Commit(); err != nil {
		h.internalError(w, r, "commit authorization approval", err)
		return
	}
	h.writeJSON(w, r, http.StatusOK, response)
}

func (h *IntegrationHandler) HandleDeny(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		h.writeError(w, r, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "method not allowed")
		return
	}
	currentUser, ok := h.currentUser(w, r)
	if !ok {
		return
	}
	if !h.allowRate(w, r, currentUser.ID, "authorization.deny", 20) {
		return
	}
	id := pathIDFromSuffix(r.URL.Path, "/api/v2/public/integrations/authorizations/", ":deny")
	if id == "" {
		h.writeError(w, r, http.StatusNotFound, "NOT_FOUND", "authorization request was not found")
		return
	}
	item, err := scanIntegrationAuthorization(h.db.QueryRowContext(r.Context(), `SELECT `+integrationAuthorizationColumns+`
		FROM warehouse_integration_authorizations WHERE id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		h.writeError(w, r, http.StatusNotFound, "NOT_FOUND", "authorization request was not found")
		return
	}
	if err != nil {
		h.internalError(w, r, "read integration authorization", err)
		return
	}
	key, ok := h.idempotencyKey(w, r)
	if !ok {
		return
	}
	if _, ok := h.requestClient(w, r, item); !ok {
		return
	}
	if item.Status == "denied" && item.OwnerUserID.Valid && item.OwnerUserID.String == currentUser.ID {
		if item.ApprovalIdempotencyHash.Valid && item.ApprovalIdempotencyHash.String == integrationSHA256Hex([]byte(key)) && item.ApprovalResponseCiphertext.Valid {
			plain, openErr := h.secretBox.Open(item.ApprovalResponseCiphertext.String)
			if openErr == nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(plain))
				return
			}
			h.internalError(w, r, "restore denial response", openErr)
			return
		}
		h.writeError(w, r, http.StatusConflict, "CONFLICT", "authorization request was already denied")
		return
	}
	if item.Status != "pending" || item.OwnerUserID.Valid {
		h.writeError(w, r, http.StatusConflict, "CONFLICT", "authorization request cannot be denied in its current state")
		return
	}
	if !time.Now().Before(item.RequestExpiresAt) {
		h.writeError(w, r, http.StatusGone, "GONE", "authorization request has expired")
		return
	}
	response := map[string]any{"id": item.ID, "status": "denied", "redirectUrl": callbackURL(item.RedirectURI, item.State, "access_denied")}
	responseBytes, _ := json.Marshal(response)
	ciphertext, err := h.secretBox.Seal(string(responseBytes))
	if err != nil {
		h.internalError(w, r, "encrypt denial response", err)
		return
	}
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		h.internalError(w, r, "begin authorization denial", err)
		return
	}
	result, err := tx.ExecContext(r.Context(), `UPDATE warehouse_integration_authorizations SET owner_user_id=$1, status='denied',
		approval_idempotency_hash=$2, approval_response_ciphertext=$3, updated_at=(NOW() AT TIME ZONE 'UTC')
		WHERE id=$4 AND status='pending' AND owner_user_id IS NULL AND request_expires_at>(NOW() AT TIME ZONE 'UTC')`, currentUser.ID, integrationSHA256Hex([]byte(key)), ciphertext, item.ID)
	if err != nil {
		_ = tx.Rollback()
		h.internalError(w, r, "deny integration authorization", err)
		return
	}
	updated, _ := result.RowsAffected()
	if updated == 0 {
		_ = tx.Rollback()
		h.writeError(w, r, http.StatusConflict, "CONFLICT", "authorization request changed before denial")
		return
	}
	if err := h.insertAudit(r.Context(), tx, item.ID, item.ClientID, "request.deny", currentUser.ID, item.RequestedScopes, nil, "success", middleware.RequestID(r.Context())); err != nil {
		_ = tx.Rollback()
		h.internalError(w, r, "audit authorization denial", err)
		return
	}
	if _, err := tx.ExecContext(r.Context(), `UPDATE warehouse_integration_authorizations SET state='' WHERE id=$1`, item.ID); err != nil {
		_ = tx.Rollback()
		h.internalError(w, r, "clear denied integration state", err)
		return
	}
	if err := tx.Commit(); err != nil {
		h.internalError(w, r, "commit authorization denial", err)
		return
	}
	h.writeJSON(w, r, http.StatusOK, response)
}

func (h *IntegrationHandler) HandleExchange(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		h.writeError(w, r, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "method not allowed")
		return
	}
	key, ok := h.idempotencyKey(w, r)
	if !ok {
		return
	}
	var request struct {
		AppID        string `json:"appId"`
		Code         string `json:"code"`
		RedirectURI  string `json:"redirectUri"`
		CodeVerifier string `json:"codeVerifier"`
	}
	if !h.decodeJSON(w, r, &request) {
		return
	}
	if !h.allowRate(w, r, "public", "authorization.exchange", 60) {
		return
	}

	if len(request.Code) < 40 || len(request.CodeVerifier) < 43 || len(request.CodeVerifier) > 128 || strings.ContainsAny(request.CodeVerifier, " \t\r\n") {
		h.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "redirectUri or codeVerifier is invalid")
		return
	}
	client, ok := h.registeredApp(w, r, request.AppID, request.RedirectURI)
	if !ok {
		return
	}
	requestBytes, _ := json.Marshal(struct {
		CodeHash     string `json:"codeHash"`
		RedirectURI  string `json:"redirectUri"`
		VerifierHash string `json:"verifierHash"`
	}{integrationSHA256Hex([]byte(request.Code)), request.RedirectURI, integrationSHA256Hex([]byte(request.CodeVerifier))})
	requestHash := integrationSHA256Hex(requestBytes)
	codeHash := integrationSHA256Hex([]byte(request.Code))
	keyHash := integrationSHA256Hex([]byte(key))
	tx, err := h.db.BeginTx(r.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		h.internalError(w, r, "begin authorization code exchange", err)
		return
	}
	item, err := scanIntegrationAuthorization(tx.QueryRowContext(r.Context(), `SELECT `+integrationAuthorizationColumns+`
		FROM warehouse_integration_authorizations WHERE code_hash=$1 FOR UPDATE`, codeHash))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		h.writeError(w, r, http.StatusNotFound, "NOT_FOUND", "authorization code was not found")
		return
	}
	if err != nil {
		_ = tx.Rollback()
		h.internalError(w, r, "read authorization code", err)
		return
	}
	if item.ClientID != client.ID || item.RedirectURI != request.RedirectURI || item.ClientName != client.Name {
		_ = tx.Rollback()
		h.writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "authorization code does not belong to this client")
		return
	}
	if item.CodeConsumedAt.Valid {
		if integrationExchangeReplayAllowed(item, keyHash, requestHash, time.Now()) {
			plain, openErr := h.secretBox.Open(item.ExchangeResponseCiphertext.String)
			_ = tx.Rollback()
			if openErr != nil {
				h.internalError(w, r, "restore authorization exchange", openErr)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(plain))
			return
		}
		_ = tx.Rollback()
		h.writeError(w, r, http.StatusConflict, "CONFLICT", "authorization code was already exchanged")
		return
	}
	if item.Status != "approved" || !item.CodeExpiresAt.Valid || !time.Now().Before(item.CodeExpiresAt.Time) {
		_ = tx.Rollback()
		h.writeError(w, r, http.StatusGone, "GONE", "authorization code has expired")
		return
	}
	challengeDigest := sha256.Sum256([]byte(request.CodeVerifier))
	if base64.RawURLEncoding.EncodeToString(challengeDigest[:]) != item.CodeChallenge {
		_ = tx.Rollback()
		h.writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "codeVerifier is invalid")
		return
	}
	if !item.OwnerUserID.Valid || !item.AccessExpiresAt.Valid || !item.AccessExpiresAt.Time.After(time.Now()) {
		_ = tx.Rollback()
		h.writeError(w, r, http.StatusGone, "GONE", "authorization is no longer active")
		return
	}
	credentialID := "wt_" + uuid.NewString()
	secret, err := newIntegrationToolSecret(credentialID)
	if err != nil {
		_ = tx.Rollback()
		h.internalError(w, r, "generate integration credential", err)
		return
	}
	secretHash := h.tokenHasher.Hash(secret)
	credentialName := client.ID + " " + strings.TrimPrefix(item.ID, "war_")[:8]
	_, err = tx.ExecContext(r.Context(), `INSERT INTO warehouse_tool_credentials
		(id, owner_user_id, name, secret_hash, scopes, path_prefixes, status, expires_at, integration_authorization_id, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,'active',$7,$8,(NOW() AT TIME ZONE 'UTC'),(NOW() AT TIME ZONE 'UTC'))`, credentialID, item.OwnerUserID.String, credentialName, secretHash,
		pq.Array([]string(item.ApprovedScopes)), pq.Array([]string(item.PathPrefixes)), item.AccessExpiresAt.Time, item.ID)
	if err != nil {
		_ = tx.Rollback()
		h.internalError(w, r, "create integration tool credential", err)
		return
	}
	response := map[string]any{"authorizationId": item.ID, "credentialId": credentialID, "secret": secret,
		"scopes": []string(item.ApprovedScopes), "pathPrefixes": []string(item.PathPrefixes), "expiresAt": item.AccessExpiresAt.Time.UTC().Format(time.RFC3339)}
	responseBytes, _ := json.Marshal(response)
	ciphertext, err := h.secretBox.Seal(string(responseBytes))
	if err != nil {
		_ = tx.Rollback()
		h.internalError(w, r, "encrypt integration credential response", err)
		return
	}
	now := time.Now().UTC()
	_, err = tx.ExecContext(r.Context(), `UPDATE warehouse_integration_authorizations SET
		status='active', code_consumed_at=$1, exchange_idempotency_hash=$2,
		exchange_request_hash=$3, exchange_response_ciphertext=$4, exchange_response_expires_at=$5,
		credential_id=$6, state='', updated_at=$1
		WHERE id=$7 AND status='approved' AND code_consumed_at IS NULL`, now, keyHash, requestHash, ciphertext, now.Add(integrationReplayTTL), credentialID, item.ID)
	if err != nil {
		_ = tx.Rollback()
		h.internalError(w, r, "consume integration authorization code", err)
		return
	}
	if err := h.insertAudit(r.Context(), tx, item.ID, client.ID, "code.exchange", item.OwnerUserID.String, item.ApprovedScopes, item.PathPrefixes, "success", middleware.RequestID(r.Context())); err != nil {
		_ = tx.Rollback()
		h.internalError(w, r, "audit authorization exchange", err)
		return
	}
	if err := tx.Commit(); err != nil {
		h.internalError(w, r, "commit authorization exchange", err)
		return
	}
	h.writeJSON(w, r, http.StatusOK, response)
}

func (h *IntegrationHandler) HandleRevokeUser(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		h.writeError(w, r, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "method not allowed")
		return
	}
	currentUser, ok := h.currentUser(w, r)
	if !ok {
		return
	}
	if !h.allowRate(w, r, currentUser.ID, "authorization.revoke", 20) {
		return
	}
	id := pathIDFromSuffix(r.URL.Path, "/api/v2/public/integrations/authorizations/", ":revoke")
	if id == "" {
		h.writeError(w, r, http.StatusNotFound, "NOT_FOUND", "authorization was not found")
		return
	}
	h.revoke(w, r, id, currentUser.ID, "", "authorization.revoke.user")
}

func (h *IntegrationHandler) HandleRevokeClient(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		h.writeError(w, r, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "method not allowed")
		return
	}
	scheme, token, found := strings.Cut(r.Header.Get("Authorization"), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") || !strings.HasPrefix(token, "wts_") {
		h.writeError(w, r, 401, "UNAUTHORIZED", "the granted Tool credential is required")
		return
	}
	if !h.allowRate(w, r, "public", "authorization.revoke.client", 60) {
		return
	}
	id := pathIDFromSuffix(r.URL.Path, "/api/v2/public/integrations/clients/authorizations/", ":revoke")
	if id == "" {
		h.writeError(w, r, http.StatusNotFound, "NOT_FOUND", "authorization was not found")
		return
	}
	h.revoke(w, r, id, "", token, "authorization.revoke.client")
}

func (h *IntegrationHandler) revoke(w http.ResponseWriter, r *http.Request, id, ownerID, grantToken, action string) {
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		h.internalError(w, r, "begin integration authorization revocation", err)
		return
	}
	query := `SELECT ` + integrationAuthorizationColumns + ` FROM warehouse_integration_authorizations WHERE id=$1`
	args := []any{id}
	if ownerID != "" {
		query += ` AND owner_user_id=$2`
		args = append(args, ownerID)
	}
	item, err := scanIntegrationAuthorization(tx.QueryRowContext(r.Context(), query+` FOR UPDATE`, args...))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		h.writeError(w, r, http.StatusNotFound, "NOT_FOUND", "authorization was not found")
		return
	}
	if err != nil {
		_ = tx.Rollback()
		h.internalError(w, r, "read authorization for revocation", err)
		return
	}
	if ownerID == "" {
		// Revocation retries remain idempotent after the token stops working for asset calls.
		var hash string
		err := tx.QueryRowContext(r.Context(), `SELECT secret_hash FROM warehouse_tool_credentials WHERE integration_authorization_id=$1 AND id=$2`, item.ID, item.CredentialID).Scan(&hash)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			_ = tx.Rollback()
			h.internalError(w, r, "check grant revocation credential", err)
			return
		}
		if err != nil || h.tokenHasher.Verify(hash, grantToken) != nil {
			_ = tx.Rollback()
			h.writeError(w, r, 404, "NOT_FOUND", "authorization was not found")
			return
		}
	}
	if item.Status != "revoked" {
		if _, err := tx.ExecContext(r.Context(), `UPDATE warehouse_integration_authorizations SET status='revoked', state='', code_hash=NULL,
			approval_response_ciphertext=NULL, exchange_response_ciphertext=NULL, exchange_response_expires_at=NULL, updated_at=(NOW() AT TIME ZONE 'UTC') WHERE id=$1`, item.ID); err != nil {
			_ = tx.Rollback()
			h.internalError(w, r, "revoke integration authorization", err)
			return
		}
		if _, err := tx.ExecContext(r.Context(), `UPDATE warehouse_tool_credentials SET status='revoked', updated_at=(NOW() AT TIME ZONE 'UTC') WHERE integration_authorization_id=$1`, item.ID); err != nil {
			_ = tx.Rollback()
			h.internalError(w, r, "revoke integration tool credential", err)
			return
		}
		if err := h.insertAudit(r.Context(), tx, item.ID, item.ClientID, action, item.OwnerUserID.String, item.ApprovedScopes, item.PathPrefixes, "success", middleware.RequestID(r.Context())); err != nil {
			_ = tx.Rollback()
			h.internalError(w, r, "audit authorization revocation", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		h.internalError(w, r, "commit authorization revocation", err)
		return
	}
	h.writeJSON(w, r, http.StatusOK, map[string]any{"id": item.ID, "status": "revoked"})
}

func (h *IntegrationHandler) authorizationView(item *integrationAuthorization) map[string]any {
	clientName := item.ClientName
	if clientName == "" {
		clientName = item.ClientID
	}
	scopes := item.ApprovedScopes
	if len(scopes) == 0 {
		scopes = item.RequestedScopes
	}
	view := map[string]any{"id": item.ID, "clientId": item.ClientID, "clientName": clientName, "status": item.Status,
		"scopes": []string(scopes), "pathPrefixes": []string(item.PathPrefixes), "createdAt": item.CreatedAt.UTC().Format(time.RFC3339)}
	if item.AccessExpiresAt.Valid {
		view["expiresAt"] = item.AccessExpiresAt.Time.UTC().Format(time.RFC3339)
	} else {
		view["expiresAt"] = item.RequestExpiresAt.UTC().Format(time.RFC3339)
	}
	return view
}

func (h *IntegrationHandler) validateUserPaths(w http.ResponseWriter, r *http.Request, currentUser *user.User, prefixes, scopes []string) bool {
	for _, prefix := range prefixes {
		if !currentUser.CanAccess(prefix, "R") {
			h.writeError(w, r, http.StatusForbidden, "FORBIDDEN", "the selected path is outside the user's accessible assets")
			return false
		}
		if contains(scopes, toolcredential.ScopeAssetWrite) && !currentUser.CanAccess(prefix, "C") {
			h.writeError(w, r, http.StatusForbidden, "FORBIDDEN", "the user does not have write access to the selected path")
			return false
		}
		if contains(scopes, toolcredential.ScopeAssetRead) {
			if err := service.EnforceAppScope(r.Context(), h.config, prefix, "read"); err != nil {
				h.writeError(w, r, http.StatusForbidden, "FORBIDDEN", "the selected path exceeds the user's application read capability")
				return false
			}
		}
		if contains(scopes, toolcredential.ScopeAssetWrite) {
			// The delegated write scope can both create and replace objects.
			if service.EnforceAppScope(r.Context(), h.config, prefix, "create") != nil ||
				service.EnforceAppScope(r.Context(), h.config, prefix, "update") != nil {
				h.writeError(w, r, http.StatusForbidden, "FORBIDDEN", "the selected path exceeds the user's application write capability")
				return false
			}
		}
		if !h.assetDirectoryExists(r.Context(), currentUser, prefix) {
			h.writeError(w, r, http.StatusNotFound, "NOT_FOUND", "the selected directory does not exist or is not accessible")
			return false
		}
	}
	return true
}

func (h *IntegrationHandler) assetDirectoryExists(ctx context.Context, currentUser *user.User, prefix string) bool {
	if h.objects == nil {
		return false
	}
	ref, err := parseAssetPath(prefix, false)
	if err != nil {
		return false
	}
	parent := path.Dir(ref.Key)
	parentPrefix := ""
	if parent != "." {
		parentPrefix = parent + "/"
	}
	listed, err := h.objects.List(ctx, currentUser.Directory, ref.Bucket, parentPrefix, '/')
	if err != nil {
		return false
	}
	wanted := ref.Key + "/"
	for _, item := range listed.Prefixes {
		if item == wanted {
			return true
		}
	}
	return false
}

func (h *IntegrationHandler) currentUser(w http.ResponseWriter, r *http.Request) (*user.User, bool) {
	currentUser, ok := middleware.GetUserFromContext(r.Context())
	if !ok {
		h.writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Warehouse login is required")
		return nil, false
	}
	return currentUser, true
}

func (h *IntegrationHandler) idempotencyKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 8 || len(key) > 200 || strings.ContainsAny(key, "\r\n") {
		h.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "Idempotency-Key must contain 8 to 200 characters")
		return "", false
	}
	return key, true
}

func (h *IntegrationHandler) allowRate(w http.ResponseWriter, r *http.Request, subject, operation string, limit int) bool {
	if _, err := h.db.ExecContext(r.Context(), `DELETE FROM warehouse_integration_rate_limits WHERE expires_at <= (NOW() AT TIME ZONE 'UTC')`); err != nil {
		h.internalError(w, r, "clean expired integration request limits", err)
		return false
	}
	remoteIP := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(remoteIP); err == nil {
		remoteIP = host
	}
	if len(remoteIP) > 64 {
		remoteIP = remoteIP[:64]
	}
	minute := time.Now().UTC().Truncate(time.Minute)
	bucket := integrationSHA256Hex([]byte(subject + "|" + remoteIP + "|" + operation + "|" + minute.Format(time.RFC3339)))
	var count int
	err := h.db.QueryRowContext(r.Context(), `INSERT INTO warehouse_integration_rate_limits(bucket_key, request_count, expires_at)
		VALUES ($1,1,$2) ON CONFLICT (bucket_key) DO UPDATE SET request_count=warehouse_integration_rate_limits.request_count+1
		RETURNING request_count`, bucket, minute.Add(2*time.Minute)).Scan(&count)
	if err != nil {
		h.internalError(w, r, "apply integration request limit", err)
		return false
	}
	if count > limit {
		w.Header().Set("Retry-After", fmt.Sprint(int(time.Until(minute.Add(time.Minute)).Seconds())+1))
		h.writeError(w, r, http.StatusTooManyRequests, "TOO_MANY_REQUESTS", "integration request rate limit exceeded")
		return false
	}
	return true
}

func (h *IntegrationHandler) decodeJSON(w http.ResponseWriter, r *http.Request, destination any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(destination); err != nil {
		h.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "request body is invalid")
		return false
	}
	return true
}

func (h *IntegrationHandler) writeJSON(w http.ResponseWriter, r *http.Request, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil && h.logger != nil {
		h.logger.Error("write integration response", zap.Error(err))
	}
}

func (h *IntegrationHandler) writeError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	h.writeJSON(w, r, status, map[string]string{"code": code, "message": message, "request_id": middleware.RequestID(r.Context())})
}

func (h *IntegrationHandler) internalError(w http.ResponseWriter, r *http.Request, operation string, err error) {
	if h.logger != nil {
		h.logger.Error(operation, zap.Error(err), zap.String("request_id", middleware.RequestID(r.Context())))
	}
	h.writeError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "internal server error")
}

func scanIntegrationAuthorization(row interface{ Scan(...any) error }) (*integrationAuthorization, error) {
	item := new(integrationAuthorization)
	err := row.Scan(&item.ID, &item.RequestID, &item.ClientID, &item.ClientName, &item.OwnerUserID, &item.RedirectURI, &item.State,
		&item.CodeChallenge, &item.RequestedScopes, &item.ApprovedScopes, &item.PathPrefixes, &item.Status,
		&item.RequestExpiresAt, &item.RequestedAccessExpiresAt, &item.AccessExpiresAt, &item.CreatedAt,
		&item.CodeHash, &item.CodeExpiresAt, &item.CodeConsumedAt, &item.CreateRequestHash,
		&item.ApprovalIdempotencyHash, &item.ApprovalRequestHash, &item.ApprovalResponseCiphertext,
		&item.ExchangeIdempotencyHash, &item.ExchangeRequestHash, &item.ExchangeResponseCiphertext, &item.ExchangeResponseExpiresAt, &item.CredentialID)
	return item, err
}

func (h *IntegrationHandler) insertAudit(ctx context.Context, tx *sql.Tx, authorizationID, clientID, action, ownerID string, scopes, paths []string, outcome, requestID string) error {
	// No paths have been selected on create/deny. pq maps nil slices to SQL NULL.
	if scopes == nil {
		scopes = []string{}
	}
	if paths == nil {
		paths = []string{}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO warehouse_integration_audits
		(id, authorization_id, client_id, owner_user_id, action, scopes, path_prefixes, outcome, request_id, created_at)
		VALUES ($1,$2,$3,NULLIF($4,''),$5,$6,$7,$8,$9,(NOW() AT TIME ZONE 'UTC'))`, "wia_"+uuid.NewString(), nullableText(authorizationID), clientID, ownerID, action,
		pq.Array(scopes), pq.Array(paths), outcome, requestID)
	return err
}

func randomOpaque(prefix string, size int) (string, error) {
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(data), nil
}

func newIntegrationToolSecret(id string) (string, error) {
	data := make([]byte, 32)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return "wts_" + strings.TrimPrefix(id, "wt_") + "_" + base64.RawURLEncoding.EncodeToString(data), nil
}

func integrationSHA256Hex(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func normalizeIntegrationScopes(values []string) ([]string, bool) {
	if len(values) == 0 || len(values) > 2 {
		return nil, false
	}
	seen := map[string]bool{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != toolcredential.ScopeAssetRead && value != toolcredential.ScopeAssetWrite || seen[value] {
			return nil, false
		}
		seen[value] = true
		result = append(result, value)
	}
	sort.Strings(result)
	return result, true
}

func normalizeAssetPrefixes(values []string) ([]string, bool) {
	if len(values) == 0 || len(values) > 20 {
		return nil, false
	}
	seen := map[string]bool{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSuffix(value, "/")
		if !strings.HasPrefix(value, "/") || strings.Contains(value, "//") ||
			strings.ContainsAny(value, "\\\x00") || strings.TrimSpace(trimmed) != trimmed {
			return nil, false
		}
		for _, part := range strings.Split(value, "/") {
			if part == ".." || part == "." {
				return nil, false
			}
		}
		ref, err := parseAssetPath(value, false)
		if err != nil {
			return nil, false
		}
		normalized := ref.Path
		if seen[normalized] {
			return nil, false
		}
		seen[normalized] = true
		result = append(result, normalized)
	}
	sort.Strings(result)
	for index, item := range result {
		for _, other := range result[index+1:] {
			if strings.HasPrefix(other, item+"/") {
				return nil, false
			}
		}
	}
	return result, true
}

func isSubset(values, allowed []string) bool {
	set := make(map[string]bool, len(allowed))
	for _, value := range allowed {
		set[value] = true
	}
	for _, value := range values {
		if !set[value] {
			return false
		}
	}
	return true
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func callbackURL(redirectURI, state, errorCode string) string {
	parsed, err := url.Parse(redirectURI)
	if err != nil {
		return redirectURI
	}
	query := url.Values{}
	query.Set("state", state)
	query.Set("error", errorCode)
	parsed.Fragment = query.Encode()
	return parsed.String()
}

func integrationExchangeReplayAllowed(item *integrationAuthorization, keyHash, requestHash string, now time.Time) bool {
	return item.Status == "active" && item.AccessExpiresAt.Valid && item.AccessExpiresAt.Time.After(now) &&
		item.ExchangeIdempotencyHash.Valid && item.ExchangeIdempotencyHash.String == keyHash &&
		item.ExchangeRequestHash.Valid && item.ExchangeRequestHash.String == requestHash &&
		item.ExchangeResponseCiphertext.Valid && item.ExchangeResponseExpiresAt.Valid && now.Before(item.ExchangeResponseExpiresAt.Time)
}

func pathIDFromSuffix(rawPath, prefix, suffix string) string {
	if !strings.HasPrefix(rawPath, prefix) || !strings.HasSuffix(rawPath, suffix) {
		return ""
	}
	id := strings.TrimSuffix(strings.TrimPrefix(rawPath, prefix), suffix)
	if id == "" || strings.Contains(id, "/") {
		return ""
	}
	return id
}

func nullableText(value string) any {
	if value == "" {
		return nil
	}
	return value
}
