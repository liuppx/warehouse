package middleware

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/yeying-community/warehouse/internal/domain/user"
	"go.uber.org/zap"
)

func RecordActivity(ctx context.Context, repo user.Repository, id string, kind user.ActivityKind, logger *zap.Logger) {
	recorder, ok := repo.(user.ActivityRecorder)
	if !ok || id == "" {
		return
	}
	// Do not turn an activity write error into an apparent failure of a
	// successfully committed upload. A cancelled client still used the service.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 500*time.Millisecond)
	defer cancel()
	if err := recorder.RecordActivity(ctx, id, kind); err != nil && logger != nil {
		logger.Warn("account activity recording failed", zap.Int("kind", int(kind)), zap.Error(err))
	}
}

type writeMarker struct{}

func MarkStorageWrite(ctx context.Context) {
	if v, ok := ctx.Value(writeMarker{}).(*bool); ok {
		*v = true
	}
}

// Track only completed authenticated requests. Neither a background badge
// refresh nor opening a notification stream is evidence of active use.
func TrackActivity(w http.ResponseWriter, r *http.Request, repo user.Repository, id string, logger *zap.Logger, s3 bool, serve http.HandlerFunc) {
	p := r.URL.Path
	if repo == nil || (!s3 && (p == "/api/v1/public/notifications/unread-count" || p == "/api/v1/public/notifications/stream" ||
		p == "/api/v1/public/webdav/quota" || p == "/api/v1/public/webdav/user/info")) {
		serve(w, r)
		return
	}
	rw := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}
	write := false
	req := r.WithContext(context.WithValue(r.Context(), writeMarker{}, &write))
	serve(rw, req)
	if rw.statusCode < 200 || rw.statusCode >= 300 {
		return
	}
	kind := user.BusinessActivity
	if write || isStorageMutation(r, s3) {
		kind = user.StorageWrite
	}
	RecordActivity(r.Context(), repo, id, kind, logger)
}

func isStorageMutation(r *http.Request, s3 bool) bool {
	if s3 {
		q := r.URL.Query()
		return (r.Method == http.MethodPut && !q.Has("uploadId")) ||
			(r.Method == http.MethodDelete && !q.Has("uploadId")) ||
			(r.Method == http.MethodPost && (q.Has("delete") || q.Has("uploadId")))
	}
	p := r.URL.Path
	if strings.HasPrefix(p, "/api/v1/public/uploads/sessions/") {
		return r.Method == http.MethodPost && strings.HasSuffix(p, "/complete")
	}
	if !strings.HasPrefix(p, "/api/v1/") {
		switch r.Method {
		case "PUT", "DELETE", "MOVE", "COPY", "MKCOL", "PROPPATCH":
			return true
		}
	}
	if p == "/api/v1/public/assets/object/content" {
		return r.Method == http.MethodPut
	}
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		return false
	}
	switch strings.TrimPrefix(p, "/api/v1/public/") {
	case "webdav/recycle/recover", "webdav/recycle/permanent", "webdav/recycle/clear",
		"share/user/upload", "share/user/folder", "share/user/rename", "share/user/item",
		"share/resource/folder", "share/resource/rename", "share/resource/delete":
		return true
	}
	return false
}
