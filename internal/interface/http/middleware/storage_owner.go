package middleware

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/yeying-community/warehouse/internal/domain/cluster"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
	"go.uber.org/zap"
)

const (
	storageForwardHeader             = "X-Warehouse-Storage-Forward"
	storageForwardSignatureHeader    = "X-Warehouse-Storage-Signature"
	storageNodeStaleness             = 15 * time.Second
	storageOwnerLockLogThreshold     = time.Second
	storageOwnerLockLogInterval      = 30 * time.Second
	storageOwnerHoldLogThreshold     = 5 * time.Second
	storageOwnerWriteLockWaitTimeout = 10 * time.Second
)

type storageOwnerStore interface {
	Find(context.Context, string) (repository.StorageOwnerAssignment, error)
	Pin(context.Context, string, repository.StorageOwnerAssignment, bool) (func(), error)
}

type storageOwnerContext struct {
	router *StorageOwnerRouter
	s3     bool
	hop    *storageForward
	commit func() (func(), bool)
}

type storageOwnerContextKey struct{}

type storageForward struct {
	S3     bool `json:",omitempty"`
	Source string
	Target string
	Owner  string
	Epoch  int64
	SentAt int64
}

type StorageOwnerRouter struct {
	cfg         config.NodeConfig
	behindProxy bool
	davPrefix   string
	owners      storageOwnerStore
	nodes       repository.ClusterNodeRepository
	transport   *http.Transport
	logger      *zap.Logger
}

func NewStorageOwnerRouter(cfg *config.Config, owners storageOwnerStore, nodes repository.ClusterNodeRepository, logger *zap.Logger) *StorageOwnerRouter {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	davPrefix := strings.Trim(cfg.WebDAV.Prefix, "/")
	if davPrefix != "" {
		davPrefix = "/" + davPrefix + "/"
	} else {
		davPrefix = "/"
	}
	return &StorageOwnerRouter{cfg: cfg.Node, behindProxy: cfg.Security.BehindProxy, davPrefix: davPrefix, owners: owners, nodes: nodes, transport: transport, logger: logger}
}

// Handle validates one-hop forwarding before the destination runs its normal authentication.
func (o *StorageOwnerRouter) Handle(next http.Handler) http.Handler {
	return o.HandleHTTP(next, nil)
}

func (o *StorageOwnerRouter) HandleHTTP(next, forwardedS3 http.Handler) http.Handler {
	return o.handle(next, forwardedS3, false)
}

func (o *StorageOwnerRouter) HandleS3(next http.Handler) http.Handler {
	return o.handle(next, nil, true)
}

// S3 peers use the registered HTTP origin. Only a verified hop can select the
// S3 handler on that port. Both endpoints then run the normal SigV4 checks.
func (o *StorageOwnerRouter) handle(next, forwardedS3 http.Handler, s3Ingress bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s3Ingress && !o.behindProxy {
			r.Header.Del("X-Forwarded-Proto")
		}
		handler := next
		state := storageOwnerContext{router: o, s3: s3Ingress}
		wire := r.Header.Get(storageForwardHeader)
		signature := r.Header.Get(storageForwardSignatureHeader)
		if wire != "" || signature != "" {
			rawSignature, err := base64.RawURLEncoding.DecodeString(signature)
			if err != nil || len(wire) > 4096 || !hmac.Equal(rawSignature, o.sign(r, wire)) {
				http.Error(w, "Invalid storage forwarding", http.StatusForbidden)
				return
			}
			var hop storageForward
			raw, err := base64.RawURLEncoding.DecodeString(wire)
			now := time.Now().Unix()
			if err != nil || json.Unmarshal(raw, &hop) != nil || hop.Target != o.cfg.ID || hop.Source == o.cfg.ID ||
				hop.Epoch <= 0 || hop.SentAt < now-30 || hop.SentAt > now+30 {
				http.Error(w, "Invalid storage forwarding", http.StatusForbidden)
				return
			}
			source, err := o.nodes.Get(r.Context(), hop.Source)
			if err != nil && !errors.Is(err, cluster.ErrNodeNotFound) {
				o.unavailable(w, r, err)
				return
			}
			if source == nil || source.Role != "cluster" {
				http.Error(w, "Invalid forwarding node", http.StatusForbidden)
				return
			}
			if s3Ingress || (hop.S3 && forwardedS3 == nil) {
				http.Error(w, "Unexpected forwarding endpoint", http.StatusForbidden)
				return
			}
			if hop.S3 {
				handler = forwardedS3
				state.s3 = true
			}
			state.hop = &hop
		}
		handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), storageOwnerContextKey{}, state)))
	})
}

func HasStorageOwnerRouting(ctx context.Context) bool {
	_, enabled := ctx.Value(storageOwnerContextKey{}).(storageOwnerContext)
	return enabled
}

// IsStorageOwnerForwarded reports whether a verified one-hop owner forwarding
// request is being handled. Public endpoint limits are consumed at ingress so
// an owner-node hop does not count the same user action a second time.
func IsStorageOwnerForwarded(ctx context.Context) bool {
	state, enabled := ctx.Value(storageOwnerContextKey{}).(storageOwnerContext)
	return enabled && state.hop != nil
}

// ServeStorageOwner returns a release function only when this request can execute locally.
func ServeStorageOwner(w http.ResponseWriter, r *http.Request, ownerID string) (func(), bool) {
	state, enabled := r.Context().Value(storageOwnerContextKey{}).(storageOwnerContext)
	if !enabled {
		return func() {}, true
	}
	assignment, local := state.router.route(w, r, ownerID, state)
	if !local {
		return nil, false
	}
	write := r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != "PROPFIND"
	return state.router.pin(w, r, ownerID, assignment, write)
}

// RouteStorageOwner routes work that only accesses node-local upload staging.
// The returned guard rechecks the same assignment under the write lock before
// any staged data can be published to the owner's live filesystem.
func RouteStorageOwner(w http.ResponseWriter, r *http.Request, ownerID string) (func() (func(), bool), bool) {
	state, enabled := r.Context().Value(storageOwnerContextKey{}).(storageOwnerContext)
	if !enabled {
		return func() (func(), bool) { return func() {}, true }, true
	}
	assignment, local := state.router.route(w, r, ownerID, state)
	if !local {
		return nil, false
	}
	return func() (func(), bool) { return state.router.pin(w, r, ownerID, assignment, true) }, true
}

// WithStorageOwnerCommitGuard marks a request whose body or object data is
// staged. The guard acquires the owner lock only when staged data is ready to
// be published.
func WithStorageOwnerCommitGuard(r *http.Request, guard func() (func(), bool)) *http.Request {
	state, enabled := r.Context().Value(storageOwnerContextKey{}).(storageOwnerContext)
	if !enabled {
		return r
	}
	state.commit = guard
	return r.WithContext(context.WithValue(r.Context(), storageOwnerContextKey{}, state))
}

// PinStorageOwnerCommit acquires the deferred owner write pin for a staged
// write. Requests without a deferred guard are rejected.
func PinStorageOwnerCommit(w http.ResponseWriter, r *http.Request) (func(), bool) {
	state, enabled := r.Context().Value(storageOwnerContextKey{}).(storageOwnerContext)
	if !enabled || state.commit == nil {
		http.Error(w, "Storage owner commit guard unavailable", http.StatusServiceUnavailable)
		return nil, false
	}
	release, ok := state.commit()
	if !ok {
		return nil, false
	}
	return release, true
}

func (o *StorageOwnerRouter) route(w http.ResponseWriter, r *http.Request, ownerID string, state storageOwnerContext) (repository.StorageOwnerAssignment, bool) {
	hop := state.hop
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	assignment, err := o.owners.Find(ctx, ownerID)
	if err != nil {
		o.unavailable(w, r, err)
		return repository.StorageOwnerAssignment{}, false
	}
	if hop != nil && (hop.Owner != ownerID || hop.Epoch != assignment.Epoch || assignment.NodeID != o.cfg.ID) {
		o.unavailable(w, r, repository.ErrStorageOwnerUnavailable)
		return repository.StorageOwnerAssignment{}, false
	}
	if assignment.NodeID == o.cfg.ID {
		return assignment, true
	}
	node, err := o.nodes.Get(ctx, assignment.NodeID)
	if err == nil && (node == nil || node.Role != "cluster" || !node.Healthy(time.Now(), storageNodeStaleness)) {
		err = repository.ErrStorageOwnerUnavailable
	}
	if err != nil {
		o.unavailable(w, r, err)
		return repository.StorageOwnerAssignment{}, false
	}
	if err := config.ValidateClusterNodeURL(node.AdvertiseURL); err != nil {
		o.unavailable(w, r, err)
		return repository.StorageOwnerAssignment{}, false
	}
	target, _ := url.Parse(node.AdvertiseURL)
	o.forward(w, r, target, storageForward{S3: state.s3, Source: o.cfg.ID, Target: assignment.NodeID, Owner: ownerID, Epoch: assignment.Epoch, SentAt: time.Now().Unix()})
	return repository.StorageOwnerAssignment{}, false
}

func (o *StorageOwnerRouter) pin(w http.ResponseWriter, r *http.Request, ownerID string, assignment repository.StorageOwnerAssignment, write bool) (func(), bool) {
	timeout := 3 * time.Second
	if write {
		timeout = storageOwnerWriteLockWaitTimeout
	}
	pinCtx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	lockStarted := time.Now()
	stopLockWaitLog := o.watchOwnerLockWait(r, ownerID, write, assignment.NodeID, lockStarted)
	release, err := o.owners.Pin(pinCtx, ownerID, assignment, write)
	stopLockWaitLog()
	lockWait := time.Since(lockStarted)
	if err != nil {
		o.logger.Warn("storage owner lock acquisition failed",
			zap.String("request_id", RequestID(r.Context())),
			zap.String("owner_id", ownerID),
			zap.String("node_id", assignment.NodeID),
			zap.String("method", r.Method),
			zap.Bool("write", write),
			zap.Duration("lock_wait", lockWait),
			zap.Error(err))
		o.unavailable(w, r, err)
		return nil, false
	}
	if lockWait >= storageOwnerLockLogThreshold {
		o.logger.Info("storage owner lock acquired after waiting",
			zap.String("request_id", RequestID(r.Context())),
			zap.String("owner_id", ownerID),
			zap.String("node_id", assignment.NodeID),
			zap.String("method", r.Method),
			zap.Bool("write", write),
			zap.Duration("lock_wait", lockWait))
	}
	stopLockHoldLog := o.watchOwnerLockHold(r, ownerID, write, assignment.NodeID, lockWait, lockStarted)
	return func() {
		heldFor := time.Since(lockStarted) - lockWait
		stopLockHoldLog()
		release()
		if heldFor >= storageOwnerHoldLogThreshold {
			o.logger.Info("storage owner lock released after long request",
				zap.String("request_id", RequestID(r.Context())),
				zap.String("owner_id", ownerID),
				zap.String("node_id", assignment.NodeID),
				zap.String("method", r.Method),
				zap.Bool("write", write),
				zap.Duration("lock_wait", lockWait),
				zap.Duration("lock_held", heldFor))
		}
	}, true
}

func (o *StorageOwnerRouter) watchOwnerLockHold(r *http.Request, ownerID string, write bool, nodeID string, lockWait time.Duration, started time.Time) func() {
	if !write || o.logger == nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		timer := time.NewTimer(storageOwnerHoldLogThreshold)
		defer timer.Stop()
		select {
		case <-done:
			return
		case <-timer.C:
		}

		ticker := time.NewTicker(storageOwnerLockLogInterval)
		defer ticker.Stop()
		for {
			o.logger.Warn("storage owner lock is still held",
				zap.String("request_id", RequestID(r.Context())),
				zap.String("owner_id", ownerID),
				zap.String("node_id", nodeID),
				zap.String("method", r.Method),
				zap.Bool("write", write),
				zap.Duration("lock_wait", lockWait),
				zap.Duration("lock_held", time.Since(started)-lockWait))
			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { close(done) }
}

func (o *StorageOwnerRouter) watchOwnerLockWait(r *http.Request, ownerID string, write bool, nodeID string, started time.Time) func() {
	if !write || o.logger == nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		timer := time.NewTimer(storageOwnerLockLogThreshold)
		defer timer.Stop()
		select {
		case <-done:
			return
		case <-timer.C:
		}

		ticker := time.NewTicker(storageOwnerLockLogInterval)
		defer ticker.Stop()
		for {
			o.logger.Warn("storage owner lock is still waiting",
				zap.String("request_id", RequestID(r.Context())),
				zap.String("owner_id", ownerID),
				zap.String("node_id", nodeID),
				zap.String("method", r.Method),
				zap.Bool("write", write),
				zap.Duration("lock_wait", time.Since(started)))
			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { close(done) }
}

func (o *StorageOwnerRouter) forward(w http.ResponseWriter, r *http.Request, target *url.URL, hop storageForward) {
	forwardStarted := time.Now()
	if strings.HasPrefix(r.URL.Path, o.davPrefix) || (r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/public/uploads/sessions/")) {
		// WebDAV handlers clear these deadlines on the owner. Apply the same
		// behavior on the ingress node while it streams the request and response.
		controller := http.NewResponseController(w)
		_ = controller.SetReadDeadline(time.Time{})
		_ = controller.SetWriteDeadline(time.Time{})
	}
	raw, _ := json.Marshal(hop)
	wire := base64.RawURLEncoding.EncodeToString(raw)
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	if value := r.Header.Get("X-Forwarded-Proto"); o.behindProxy && (value == "https" || value == "http") {
		proto = value
	}
	proxy := httputil.ReverseProxy{
		Transport: o.transport,
		Rewrite: func(req *httputil.ProxyRequest) {
			// Preserve escaped paths, the raw query and the original Host for WebDAV Destination.
			req.Out.URL.Scheme, req.Out.URL.Host = target.Scheme, target.Host
			req.Out.URL.RawQuery = req.In.URL.RawQuery
			req.Out.Header.Set("X-Forwarded-Proto", proto)
			req.Out.Header.Set("X-Forwarded-Host", req.In.Host)
			req.Out.Header.Set("X-Request-ID", RequestID(req.In.Context()))
			req.Out.Header.Set(storageForwardHeader, wire)
			req.Out.Header.Set(storageForwardSignatureHeader, base64.RawURLEncoding.EncodeToString(o.sign(req.Out, wire)))
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			o.logger.Warn("storage owner forwarding failed",
				zap.String("request_id", RequestID(r.Context())),
				zap.String("owner_id", hop.Owner),
				zap.String("source_node_id", hop.Source),
				zap.String("target_node_id", hop.Target),
				zap.String("method", r.Method),
				zap.Duration("forward_duration", time.Since(forwardStarted)),
				zap.Error(err))
			o.unavailable(w, r, err)
		},
	}
	proxy.ServeHTTP(w, r)
	if duration := time.Since(forwardStarted); duration >= storageOwnerHoldLogThreshold {
		o.logger.Info("storage owner forwarding completed",
			zap.String("request_id", RequestID(r.Context())),
			zap.String("owner_id", hop.Owner),
			zap.String("source_node_id", hop.Source),
			zap.String("target_node_id", hop.Target),
			zap.String("method", r.Method),
			zap.Duration("forward_duration", duration))
	}
}

func (o *StorageOwnerRouter) sign(r *http.Request, wire string) []byte {
	mac := hmac.New(sha256.New, []byte(o.cfg.ForwardingSecret))
	_, _ = mac.Write([]byte(strings.Join([]string{wire, r.Method, r.Host, r.URL.RequestURI(), r.Header.Get("Destination")}, "\n")))
	return mac.Sum(nil)
}

func (o *StorageOwnerRouter) unavailable(w http.ResponseWriter, r *http.Request, err error) {
	if !errors.Is(err, repository.ErrStorageOwnerUnavailable) {
		o.logger.Warn("storage owner unavailable", zap.Error(err))
	}
	w.Header().Set("Retry-After", "1")
	if HasAPIErrorResponses(r) {
		WriteAPIError(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "storage owner is unavailable")
		return
	}
	http.Error(w, "Storage owner unavailable", http.StatusServiceUnavailable)
}
