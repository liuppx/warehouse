package middleware

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
	"go.uber.org/zap"
)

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
