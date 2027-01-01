package middleware

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/yeying-community/warehouse/internal/interface/http/dto"
)

const PublicShareFromResourcePath = "/api/v2/public/share/links:derive"

type apiErrorResponseContextKey struct{}

// WithAPIErrorResponses marks requests whose public contract uses the
// community API error envelope. The marker follows the request through local
// middleware and is reapplied by the authenticated handler after forwarding.
func WithAPIErrorResponses(r *http.Request) *http.Request {
	return r.WithContext(contextWithAPIErrorResponses(r))
}

func contextWithAPIErrorResponses(r *http.Request) context.Context {
	return context.WithValue(r.Context(), apiErrorResponseContextKey{}, true)
}

// HasAPIErrorResponses reports whether a request opts into the stable API
// error envelope.
func HasAPIErrorResponses(r *http.Request) bool {
	return r != nil && r.Context().Value(apiErrorResponseContextKey{}) == true
}

// WriteAPIError writes the community-standard public API error envelope.
func WriteAPIError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(dto.APIErrorResponse{
		Code: code, Message: message, RequestID: RequestID(r.Context()),
	})
}
