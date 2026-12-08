//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/yeying-community/warehouse/internal/domain/replication"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"go.uber.org/zap"
)

func TestReplicationDispatchesRetainedVersionsAfterSourceDeletion(t *testing.T) {
	ctx := context.Background()
	assetRoot, versionRoot := t.TempDir(), t.TempDir()
	versions, err := OpenReplicationFileVersions(versionRoot, assetRoot, "active")
	if err != nil {
		t.Fatal(err)
	}
	defer versions.Close()
	if second, err := OpenReplicationFileVersions(versionRoot, assetRoot, "active"); err == nil {
		second.Close()
		t.Fatal("a second process may use the same version directory")
	}
	if _, err := OpenReplicationFileVersions(filepath.Join(assetRoot, "versions"), assetRoot, "active"); err == nil {
		t.Fatal("version directory inside WebDAV data was accepted")
	}

	arrivals := make(chan string, 2)
	standby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		payload, err := io.ReadAll(req.Body)
		if err != nil || req.URL.Query().Get("path") != "/same.txt" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		arrivals <- string(payload)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer standby.Close()

	cfg := config.DefaultConfig()
	cfg.Replication.Enabled = true
	cfg.Node.ID = "active"
	cfg.WebDAV.Directory = assetRoot
	resolver := fakeMutationRecorderResolver{peers: []*ResolvedReplicationPeer{
		{NodeID: "standby-b", BaseURL: standby.URL, AssignmentGeneration: int64Pointer(1)},
		{NodeID: "standby-c", AssignmentGeneration: int64Pointer(1)},
	}}
	outbox := &fakeReplicationOutboxRepository{}
	recorder := NewMutationRecorder(cfg, outbox, resolver, versions, zap.NewNop())
	live := filepath.Join(assetRoot, "same.txt")
	want := []string{"original", "replacement"}
	for _, value := range want {
		if err := os.WriteFile(live, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := recorder.UpsertFile(ctx, live); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(live); err != nil {
		t.Fatal(err)
	}
	if len(outbox.events) != 4 {
		t.Fatalf("outbox events = %d, want 4", len(outbox.events))
	}
	first, firstOther := outbox.events[0].FileVersionID, outbox.events[1].FileVersionID
	second, secondOther := outbox.events[2].FileVersionID, outbox.events[3].FileVersionID
	if first == nil || firstOther == nil || second == nil || secondOther == nil ||
		*first != *firstOther || *second != *secondOther || *first == *second {
		t.Fatal("each version must be immutable and reused across targets")
	}

	worker := NewReplicationWorker(cfg, outbox, resolver, versions, zap.NewNop())
	var received []string
	for _, idx := range []int{0, 2} {
		if err := worker.dispatchFileApply(ctx, resolver.peers[0], outbox.events[idx]); err != nil {
			t.Fatal(err)
		}
		received = append(received, <-arrivals)
	}
	if !reflect.DeepEqual(received, want) {
		t.Fatalf("replicated %q, want %q", received, want)
	}

	firstPath, _ := versions.path(*first)
	secondPath, _ := versions.path(*second)
	outbox.events[0].Status = replication.StatusDispatched
	outbox.events[1].Status = replication.StatusFailed
	outbox.events[2].Status = replication.StatusDispatched
	outbox.events[3].Status = replication.StatusDispatched
	worker.cleanupFileVersions(ctx)
	if _, err := os.Stat(firstPath); err != nil {
		t.Fatalf("a referenced version was removed: %v", err)
	}
	if _, err := os.Stat(secondPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an unreferenced version remains: %v", err)
	}
}
