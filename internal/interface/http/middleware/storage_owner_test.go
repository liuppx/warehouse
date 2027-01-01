package middleware

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yeying-community/warehouse/internal/domain/cluster"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
	"go.uber.org/zap"
)

func TestIsStorageOwnerForwardedOnlyForVerifiedHopContext(t *testing.T) {
	base := context.Background()
	if IsStorageOwnerForwarded(base) {
		t.Fatal("context without owner routing was reported as forwarded")
	}
	local := context.WithValue(base, storageOwnerContextKey{}, storageOwnerContext{router: &StorageOwnerRouter{}})
	if IsStorageOwnerForwarded(local) {
		t.Fatal("initial owner-routed request was reported as forwarded")
	}
	forwarded := context.WithValue(base, storageOwnerContextKey{}, storageOwnerContext{router: &StorageOwnerRouter{}, hop: &storageForward{Source: "node-a", Target: "node-b"}})
	if !IsStorageOwnerForwarded(forwarded) {
		t.Fatal("verified forwarding context was not reported as forwarded")
	}
}

type storageOwnerPinRecorder struct {
	lockWaitTimeout time.Duration
	assignment      repository.StorageOwnerAssignment
	pinCalls        int
}

func (r *storageOwnerPinRecorder) Find(context.Context, string) (repository.StorageOwnerAssignment, error) {
	return r.assignment, nil
}

func (r *storageOwnerPinRecorder) Pin(ctx context.Context, _ string, _ repository.StorageOwnerAssignment, _ bool) (func(), error) {
	r.pinCalls++
	deadline, ok := ctx.Deadline()
	if !ok {
		return nil, context.DeadlineExceeded
	}
	r.lockWaitTimeout = time.Until(deadline)
	return func() {}, nil
}

func TestStorageOwnerWriteLockWaitIsBoundedForCommit(t *testing.T) {
	recorder := &storageOwnerPinRecorder{}
	router := &StorageOwnerRouter{owners: recorder, logger: zap.NewNop()}
	assignment := repository.StorageOwnerAssignment{NodeID: "warehouse-node-0001", Epoch: 1}

	release, ok := router.pin(httptest.NewRecorder(), httptest.NewRequest("PUT", "/dav/personal/archive.tar.gz", nil), "owner", assignment, true)
	if !ok {
		t.Fatal("expected write lock to be acquired")
	}
	release()

	if recorder.lockWaitTimeout < 9*time.Second || recorder.lockWaitTimeout > 10*time.Second {
		t.Fatalf("write lock timeout = %s, want approximately 10 seconds", recorder.lockWaitTimeout)
	}
}

func TestStorageOwnerCommitGuardDefersPinUntilCommit(t *testing.T) {
	assignment := repository.StorageOwnerAssignment{NodeID: "warehouse-node-0001", Epoch: 4}
	recorder := &storageOwnerPinRecorder{assignment: assignment}
	router := &StorageOwnerRouter{
		cfg:    config.NodeConfig{ID: assignment.NodeID},
		owners: recorder,
		logger: zap.NewNop(),
	}
	req := httptest.NewRequest("PUT", "/dav/personal/archive.tar.gz", nil)
	req = req.WithContext(context.WithValue(req.Context(), storageOwnerContextKey{}, storageOwnerContext{router: router}))
	guard, local := RouteStorageOwner(httptest.NewRecorder(), req, "owner")
	if !local {
		t.Fatal("expected request to route locally")
	}
	if recorder.pinCalls != 0 {
		t.Fatalf("owner pin acquired before commit: calls=%d", recorder.pinCalls)
	}
	req = WithStorageOwnerCommitGuard(req, guard)
	release, ok := PinStorageOwnerCommit(httptest.NewRecorder(), req)
	if !ok {
		t.Fatal("expected owner pin at commit")
	}
	release()
	if recorder.pinCalls != 1 {
		t.Fatalf("owner pin calls=%d, want 1", recorder.pinCalls)
	}
}

type fixedStorageOwnerStore struct {
	assignment repository.StorageOwnerAssignment
	mu         sync.Mutex
	pinCalls   int
}

func (s *fixedStorageOwnerStore) Find(context.Context, string) (repository.StorageOwnerAssignment, error) {
	return s.assignment, nil
}

func (s *fixedStorageOwnerStore) Pin(context.Context, string, repository.StorageOwnerAssignment, bool) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pinCalls++
	return func() {}, nil
}

func (s *fixedStorageOwnerStore) pinCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pinCalls
}

type fixedClusterNodeRepository map[string]*cluster.Node

func (r fixedClusterNodeRepository) UpsertHeartbeat(context.Context, *cluster.Node) error { return nil }
func (r fixedClusterNodeRepository) Get(_ context.Context, id string) (*cluster.Node, error) {
	return r[id], nil
}
func (r fixedClusterNodeRepository) ListByRole(context.Context, string) ([]*cluster.Node, error) {
	return nil, nil
}

func TestStorageOwnerForwardsRequestBodyToAssignedNode(t *testing.T) {
	const secret = "test-storage-forwarding-secret"
	assignment := repository.StorageOwnerAssignment{NodeID: "warehouse-node-0002", Epoch: 7}
	now := time.Now()
	targetOwners := &fixedStorageOwnerStore{assignment: assignment}
	targetRouter := &StorageOwnerRouter{
		cfg:       config.NodeConfig{ID: "warehouse-node-0002", ForwardingSecret: secret},
		owners:    targetOwners,
		transport: http.DefaultTransport.(*http.Transport).Clone(),
		nodes: fixedClusterNodeRepository{
			"warehouse-node-0001": {NodeID: "warehouse-node-0001", Role: "cluster", LastHeartbeatAt: now},
		},
		logger: zap.NewNop(),
	}
	forwardedBody := make(chan string, 1)
	target := httptest.NewServer(targetRouter.Handle(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		release, local := ServeStorageOwner(w, r, "owner-1")
		if !local {
			http.Error(w, "request not local", http.StatusServiceUnavailable)
			return
		}
		defer release()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		forwardedBody <- string(body)
		w.WriteHeader(http.StatusCreated)
	})))
	defer target.Close()

	sourceOwners := &fixedStorageOwnerStore{assignment: assignment}
	sourceRouter := &StorageOwnerRouter{
		cfg:       config.NodeConfig{ID: "warehouse-node-0001", ForwardingSecret: secret},
		owners:    sourceOwners,
		transport: http.DefaultTransport.(*http.Transport).Clone(),
		nodes: fixedClusterNodeRepository{
			"warehouse-node-0002": {NodeID: "warehouse-node-0002", Role: "cluster", AdvertiseURL: target.URL, LastHeartbeatAt: now},
		},
		logger: zap.NewNop(),
	}
	body := `{"resourceId":"resource-1","relativePath":"folder/file.txt","mode":"download"}`
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/v2/public/share/links:derive", strings.NewReader(body))
	sourceRouter.Handle(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if release, local := ServeStorageOwner(w, r, "owner-1"); local {
			defer release()
			http.Error(w, "request unexpectedly ran on ingress node", http.StatusInternalServerError)
		}
	})).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusCreated {
		t.Fatalf("forwarded status = %d, body=%q", recorder.Code, recorder.Body.String())
	}
	select {
	case got := <-forwardedBody:
		if got != body {
			t.Fatalf("forwarded body = %q, want original request body %q", got, body)
		}
	default:
		t.Fatal("target node did not receive the request body")
	}
	if sourceOwners.pinCallCount() != 0 || targetOwners.pinCallCount() != 1 {
		t.Fatalf("owner pins source=%d target=%d, want source=0 target=1", sourceOwners.pinCallCount(), targetOwners.pinCallCount())
	}
}
