package http

import (
	"net/http"
	"strings"

	"github.com/yeying-community/warehouse/internal/application/service"
	"github.com/yeying-community/warehouse/internal/interface/http/middleware"
)

func (r *Router) setupClusterStorage(mux *http.ServeMux) {
	r.setupClusterCredentialRoutes(mux)
	r.setupClusterMetadataRoutes(mux)
	if r.storageReplica != nil {
		mux.Handle(service.StorageReplicaPath, r.storageReplica)
	}
	webdavPrefix := r.normalizePrefix(r.config.WebDAV.Prefix)
	mux.Handle(webdavPrefix, r.createAuthenticatedHandler(withWebDAVStorageOwner(r.webdavHandler.Handle)))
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
		"/api/v1/public/webdav/recycle/directory": r.recycleHandler.HandleDirectory,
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
	// The handler resolves the resource's owner from the current read grant and
	// routes filesystem access by that owner, not by the recipient making the
	// request.
	r.setupReceivedShareLinkRoute(mux)
	r.setupClusterNotificationRoutes(mux)
	for _, path := range []string{"/api/v1/public/share/user/", "/api/v1/public/share/resource/", "/api/v1/"} {
		mux.HandleFunc(path, http.NotFound)
	}
	mux.HandleFunc("/api/v1/public/share/directory/", r.shareHandler.HandleDirectoryAccess)
	mux.HandleFunc("/api/v1/public/share/", r.shareHandler.HandleAccess)
}

// setupClusterMetadataRoutes registers endpoints whose state is stored in the
// shared database. File operations are registered separately so they can pass
// through storage-owner routing before touching a local filesystem.
func (r *Router) setupClusterMetadataRoutes(mux *http.ServeMux) {
	// User administration is backed by shared database metadata, so these routes
	// must be available on every cluster node just like the user info endpoint.
	if r.adminUserHandler != nil {
		mux.Handle("/api/v1/admin/users/status", r.createAdminHandler(http.HandlerFunc(r.adminUserHandler.HandleStatus)))
		mux.Handle("/api/v1/admin/users/list", r.createAdminHandler(http.HandlerFunc(r.adminUserHandler.HandleList)))
		mux.Handle("/api/v1/admin/users/create", r.createAdminHandler(http.HandlerFunc(r.adminUserHandler.HandleCreate)))
		mux.Handle("/api/v1/admin/users/update", r.createAdminHandler(http.HandlerFunc(r.adminUserHandler.HandleUpdate)))
		mux.Handle("/api/v1/admin/users/delete", r.createAdminHandler(http.HandlerFunc(r.adminUserHandler.HandleDelete)))
		mux.Handle("/api/v1/admin/users/reset-password", r.createAdminHandler(http.HandlerFunc(r.adminUserHandler.HandleResetPassword)))
	}

	if r.assetToolHandler != nil {
		mux.Handle("/api/v1/public/tools/warehouse", r.createAuthenticatedHandler(withCurrentStorageOwner(r.assetToolHandler.HandleCatalog)))
		mux.Handle("/api/v1/public/tools/warehouse/call", r.createAuthenticatedHandler(withCurrentStorageOwner(r.assetToolHandler.HandleCall)))
	}
	if r.userHandler != nil {
		mux.Handle("/api/v1/public/webdav/user/password", r.createAuthenticatedHandler(http.HandlerFunc(r.userHandler.UpdatePassword)))
	}
	if r.notificationHandler != nil {
		mux.Handle("/api/v1/public/notifications/preferences", r.createAuthenticatedHandler(http.HandlerFunc(r.notificationHandler.HandlePreferences)))
	}
	if r.groupHandler != nil {
		for path, next := range map[string]http.HandlerFunc{
			"/api/v1/public/webdav/group/groups":          r.groupHandler.HandleGroupList,
			"/api/v1/public/webdav/group/groups/create":   r.groupHandler.HandleGroupCreate,
			"/api/v1/public/webdav/group/groups/update":   r.groupHandler.HandleGroupUpdate,
			"/api/v1/public/webdav/group/groups/delete":   r.groupHandler.HandleGroupDelete,
			"/api/v1/public/webdav/group/members":         r.groupHandler.HandleMemberList,
			"/api/v1/public/webdav/group/members/create":  r.groupHandler.HandleMemberCreate,
			"/api/v1/public/webdav/group/members/update":  r.groupHandler.HandleMemberUpdate,
			"/api/v1/public/webdav/group/members/name":    r.groupHandler.HandleMemberNameUpdate,
			"/api/v1/public/webdav/group/members/alias":   r.groupHandler.HandleMemberAliasUpdate,
			"/api/v1/public/webdav/group/members/approve": r.groupHandler.HandleMemberApprove,
			"/api/v1/public/webdav/group/members/reject":  r.groupHandler.HandleMemberReject,
			"/api/v1/public/webdav/group/members/delete":  r.groupHandler.HandleMemberDelete,
		} {
			mux.Handle(path, r.createAuthenticatedHandler(next))
		}
	}
	if r.notificationHandler != nil {
		for path, next := range map[string]http.HandlerFunc{
			"/api/v1/admin/notifications/list":         r.notificationHandler.HandleAdminList,
			"/api/v1/admin/notifications/unread-count": r.notificationHandler.HandleAdminUnreadCount,
			"/api/v1/admin/notifications/read":         r.notificationHandler.HandleAdminMarkRead,
			"/api/v1/admin/notifications/read-all":     r.notificationHandler.HandleAdminMarkAllRead,
			"/api/v1/admin/notifications/create":       r.notificationHandler.HandleAdminCreate,
			"/api/v1/admin/notifications/stream":       r.notificationHandler.HandleAdminStream,
		} {
			mux.Handle(path, r.createAdminHandler(http.HandlerFunc(next)))
		}
	}
	if r.shareHandler != nil {
		mux.Handle("/api/v1/public/share/revoke", r.createAuthenticatedHandler(http.HandlerFunc(r.shareHandler.HandleRevoke)))
	}
	if r.shareUserHandler != nil {
		mux.Handle("/api/v1/public/share/user/revoke", r.createAuthenticatedHandler(http.HandlerFunc(r.shareUserHandler.HandleRevoke)))
		mux.Handle("/api/v1/public/share/user/audiences", r.createAuthenticatedHandler(http.HandlerFunc(r.shareUserHandler.HandleListAudiences)))
	}
}

func (r *Router) setupClusterNotificationRoutes(mux *http.ServeMux) {
	if r.notificationHandler == nil {
		return
	}
	mux.Handle("/api/v1/public/notifications/unread-count", r.createAuthenticatedHandler(http.HandlerFunc(r.notificationHandler.HandleUnreadCount)))
	mux.Handle("/api/v1/public/notifications/list", r.createAuthenticatedHandler(http.HandlerFunc(r.notificationHandler.HandleList)))
	mux.Handle("/api/v1/public/notifications/read", r.createAuthenticatedHandler(http.HandlerFunc(r.notificationHandler.HandleMarkRead)))
	mux.Handle("/api/v1/public/notifications/read-all", r.createAuthenticatedHandler(http.HandlerFunc(r.notificationHandler.HandleMarkAllRead)))
	mux.Handle("/api/v1/public/notifications/stream", r.createAuthenticatedHandler(http.HandlerFunc(r.notificationHandler.HandleStream)))
}

func (r *Router) setupClusterCredentialRoutes(mux *http.ServeMux) {
	r.setupIntegrationRoutes(mux, true)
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

func withWebDAVStorageOwner(next http.HandlerFunc) http.HandlerFunc {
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
		if r.Method == http.MethodPut && middleware.HasStorageOwnerRouting(r.Context()) {
			guard, local := middleware.RouteStorageOwner(w, r, u.ID)
			if !local {
				return
			}
			next(w, middleware.WithStorageOwnerCommitGuard(r, guard))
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
