package http

import (
	"net/http"
	"strings"

	"github.com/yeying-community/warehouse/internal/application/service"
	"github.com/yeying-community/warehouse/internal/interface/http/middleware"
)

func (r *Router) setupClusterStorage(mux *http.ServeMux) {
	r.setupClusterCredentialRoutes(mux)
	if r.storageReplica != nil {
		mux.Handle(service.StorageReplicaPath, r.storageReplica)
	}
	webdavPrefix := r.normalizePrefix(r.config.WebDAV.Prefix)
	mux.Handle(webdavPrefix, r.createAuthenticatedHandler(withCurrentStorageOwner(r.webdavHandler.Handle)))
	mux.Handle(webdavPrefix+"share/", r.createAuthenticatedHandler(http.HandlerFunc(r.shareUserHandler.HandleDAV)))
	for path, next := range map[string]http.HandlerFunc{
		"/api/v1/public/share/list":               r.shareHandler.HandleList,
		"/api/v1/public/share/user/create":        r.shareUserHandler.HandleCreate,
		"/api/v1/public/share/user/list":          r.shareUserHandler.HandleListMine,
		"/api/v1/public/assets/spaces":            r.assetsHandler.GetSpaces,
		"/api/v1/public/assets/object":            r.assetObjectHandler.HandleObject,
		"/api/v1/public/assets/object/content":    r.assetObjectHandler.HandleObjectContent,
		"/api/v1/public/assets/objects":           r.assetObjectHandler.HandleObjects,
		"/api/v1/public/share/create":             r.shareHandler.HandleCreate,
		"/api/v1/public/webdav/recycle/list":      r.recycleHandler.HandleList,
		"/api/v1/public/webdav/recycle/recover":   r.recycleHandler.HandleRecover,
		"/api/v1/public/webdav/recycle/permanent": r.recycleHandler.HandleRemove,
		"/api/v1/public/webdav/recycle/clear":     r.recycleHandler.HandleClear,
	} {
		mux.Handle(path, r.createAuthenticatedHandler(withCurrentStorageOwner(next)))
	}
	for path, next := range map[string]http.HandlerFunc{
		"/api/v1/public/webdav/user/info":        r.userHandler.GetUserInfo,
		"/api/v1/public/webdav/quota":            r.quotaHandler.GetUserQuota,
		"/api/v1/public/share/user/received":     r.shareUserHandler.HandleListReceived,
		"/api/v1/public/uploads/sessions":        r.uploadSessionHandler.HandleCreate,
		"/api/v1/public/uploads/sessions/":       r.uploadSessionHandler.HandleItem,
		"/api/v1/public/share/user/entries":      r.shareUserHandler.HandleEntries,
		"/api/v1/public/share/user/download":     r.shareUserHandler.HandleDownload,
		"/api/v1/public/share/user/upload":       r.shareUserHandler.HandleUpload,
		"/api/v1/public/share/resource/folder":   r.shareUserHandler.HandleResourceCreateFolder,
		"/api/v1/public/share/resource/entries":  r.shareUserHandler.HandleResourceEntries,
		"/api/v1/public/share/resource/download": r.shareUserHandler.HandleResourceDownload,
	} {
		mux.Handle(path, r.createAuthenticatedHandler(next))
	}
	if r.notificationHandler != nil {
		mux.Handle("/api/v1/public/notifications/unread-count", r.createAuthenticatedHandler(http.HandlerFunc(r.notificationHandler.HandleUnreadCount)))
		mux.Handle("/api/v1/public/notifications/list", r.createAuthenticatedHandler(http.HandlerFunc(r.notificationHandler.HandleList)))
		mux.Handle("/api/v1/public/notifications/stream", r.createAuthenticatedHandler(http.HandlerFunc(r.notificationHandler.HandleStream)))
	}
	for _, path := range []string{"/api/v1/public/share/user/", "/api/v1/public/share/resource/", "/api/v1/public/share/create-from-resource", "/api/v1/public/share/revoke", "/api/v1/"} {
		mux.HandleFunc(path, http.NotFound)
	}
	mux.HandleFunc("/api/v1/public/share/directory/", r.shareHandler.HandleDirectoryAccess)
	mux.HandleFunc("/api/v1/public/share/", r.shareHandler.HandleAccess)
}

func (r *Router) setupClusterCredentialRoutes(mux *http.ServeMux) {
	if r.webdavAccessKeyHandler != nil {
		mux.Handle("/api/v1/public/webdav/access-keys/list", r.createAuthenticatedHandler(http.HandlerFunc(r.webdavAccessKeyHandler.HandleList)))
		mux.Handle("/api/v1/public/webdav/access-keys/create", r.createAuthenticatedHandler(http.HandlerFunc(r.webdavAccessKeyHandler.HandleCreate)))
		mux.Handle("/api/v1/public/webdav/access-keys/bind", r.createAuthenticatedHandler(http.HandlerFunc(r.webdavAccessKeyHandler.HandleBind)))
		mux.Handle("/api/v1/public/webdav/access-keys/revoke", r.createAuthenticatedHandler(http.HandlerFunc(r.webdavAccessKeyHandler.HandleRevoke)))
		mux.Handle("/api/v1/public/webdav/access-keys/delete", r.createAuthenticatedHandler(http.HandlerFunc(r.webdavAccessKeyHandler.HandleDelete)))
	}

	if r.toolCredentialHandler != nil {
		mux.Handle("/api/v1/public/tools/credentials", r.createAuthenticatedHandler(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch req.Method {
			case http.MethodGet:
				r.toolCredentialHandler.HandleList(w, req)
			case http.MethodPost:
				r.toolCredentialHandler.HandleCreate(w, req)
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
		})))
		mux.Handle("/api/v1/public/tools/credentials/", r.createAuthenticatedHandler(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if strings.HasSuffix(req.URL.Path, "/rotate") {
				r.toolCredentialHandler.HandleRotate(w, req)
				return
			}
			r.toolCredentialHandler.HandleRevoke(w, req)
		})))
		mux.Handle("/api/v1/public/tools/audits", r.createAuthenticatedHandler(http.HandlerFunc(r.toolCredentialHandler.HandleAudit)))
	}
}

func withCurrentStorageOwner(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			next(w, r)
			return
		}
		u, ok := middleware.GetUserFromContext(r.Context())
		if !ok {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		release, local := middleware.ServeStorageOwner(w, r, u.ID)
		if !local {
			return
		}
		defer release()
		next(w, r)
	}
}
