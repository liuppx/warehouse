package handler

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Node verifies the published application and exact callback. An app ID is
// public metadata, not a credential. The code and PKCE verifier bind exchange.
type registeredApplication struct {
	ID          string `json:"appId"`
	Name        string `json:"appName"`
	RedirectURI string `json:"redirectUri"`
	ClientType  string `json:"clientType"`
	Online      *bool  `json:"isOnline"`
}

var appRegistryHTTP = &http.Client{
	Timeout:       5 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (h *IntegrationHandler) registeredApp(w http.ResponseWriter, r *http.Request, id, callback string) (*registeredApplication, bool) {
	if h.secretBox == nil || h.config.Identity.NodeURL == "" {
		h.writeError(w, r, 503, "SERVICE_UNAVAILABLE", "application authorization is not configured")
		return nil, false
	}
	u, err := url.Parse(callback)
	if id == "" || len(id) > 120 || strings.TrimSpace(id) != id || strings.ContainsAny(id, "\r\n\t\x00") ||
		err != nil || u.Hostname() == "" || u.User != nil || strings.Contains(callback, "#") || strings.TrimSpace(callback) != callback ||
		(u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost"))) {
		h.writeError(w, r, 400, "INVALID_ARGUMENT", "appId or redirectUri is invalid")
		return nil, false
	}
	payload, _ := json.Marshal(map[string]string{"appId": id, "redirectUri": callback, "clientType": "web"})
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, h.config.Identity.NodeURL+"/api/v1/public/identity/authorize/validate", bytes.NewReader(payload))
	if err != nil {
		h.writeError(w, r, 503, "SERVICE_UNAVAILABLE", "application registry is unavailable")
		return nil, false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := appRegistryHTTP.Do(req)
	if err != nil {
		h.writeError(w, r, 503, "SERVICE_UNAVAILABLE", "application registry is unavailable")
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode == 400 || resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 404 {
		h.writeError(w, r, 403, "FORBIDDEN", "application or callback is not registered")
		return nil, false
	}
	var result struct {
		Code *int                  `json:"code"`
		Data registeredApplication `json:"data"`
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if resp.StatusCode != 200 || err != nil || len(body) > 65536 || json.Unmarshal(body, &result) != nil ||
		result.Code == nil || *result.Code != 0 || result.Data.Online == nil {
		h.writeError(w, r, 503, "SERVICE_UNAVAILABLE", "application registry could not confirm publication")
		return nil, false
	}
	app := &result.Data
	if !*app.Online || app.ID != id || app.ClientType != "web" || app.RedirectURI != callback || strings.TrimSpace(app.Name) == "" {
		h.writeError(w, r, 403, "FORBIDDEN", "published application and callback do not match")
		return nil, false
	}
	return app, true
}

func (h *IntegrationHandler) requestClient(w http.ResponseWriter, r *http.Request, item *integrationAuthorization) (*registeredApplication, bool) {
	app, ok := h.registeredApp(w, r, item.ClientID, item.RedirectURI)
	if ok && app.Name != item.ClientName {
		h.writeError(w, r, 409, "CONFLICT", "application registration changed, start a new authorization")
		return nil, false
	}
	return app, ok
}
