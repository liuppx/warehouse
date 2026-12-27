package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
)

type testReplicaInventory struct {
	entry       repository.ReplicaAuditEntry
	unavailable int
	change      bool
}

func (i *testReplicaInventory) ReplicaAuditInventory(context.Context, string) (map[string]repository.ReplicaAuditEntry, int, error) {
	entry := i.entry
	if i.change {
		i.entry.Epoch++
	}
	return map[string]repository.ReplicaAuditEntry{entry.OwnerID: entry}, i.unavailable, nil
}

func TestCheckStorageReplicas(t *testing.T) {
	cfg := &config.Config{Node: config.NodeConfig{ID: "target", Role: "cluster", ReplicaDirectory: t.TempDir()}}
	entry := repository.ReplicaAuditEntry{
		StorageReplicaAssignment: repository.StorageReplicaAssignment{
			OwnerID: "user", StorageOwnerAssignment: repository.StorageOwnerAssignment{NodeID: "source", Directory: "assets", Epoch: 5, ReplicaNodeID: "target"},
		}, Revision: "revision",
	}
	inv := &testReplicaInventory{entry: entry}
	key := snapshotHash([]byte(entry.OwnerID))
	root := filepath.Join(cfg.Node.ReplicaDirectory, snapshotHash([]byte(cfg.Node.ID)))
	dir := filepath.Join(root, key)
	version := snapshotVersion(entry.OwnerID, entry.StorageOwnerAssignment, entry.Revision)
	if _, err := CheckStorageReplicas(t.Context(), cfg, inv, false, 64); err == nil {
		t.Fatal("missing node storage accepted")
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("audit created a directory")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(deep bool, want string) ReplicaCheckResult {
		t.Helper()
		got, err := CheckStorageReplicas(t.Context(), cfg, inv, deep, 64)
		if err != nil || got.Issues[key] != want || got.Healthy() != (want == "" && inv.unavailable == 0) {
			t.Fatalf("want %q got %+v, %v", want, got, err)
		}
		return got
	}
	write("current", "not a version")
	check(false, "invalid_pointer")
	write("current", snapshotHash([]byte("old")))
	check(false, "stale")
	write("current", version+"\n")
	check(true, "invalid_checksum_file")
	data := "published snapshot"
	write(version+".sha256", snapshotHash([]byte(data))+"\n")
	check(false, "missing_or_invalid_archive")
	write(version+".tar", "corrupt")
	if got := check(false, ""); got.BytesRead != 0 || got.Verified != 0 {
		t.Fatal("metadata mode read an archive")
	}
	check(true, "checksum_mismatch")
	write(version+".tar", data)
	if got := check(true, ""); got.Current != 1 || got.Verified != 1 || got.BytesRead != int64(len(data)) {
		t.Fatal("valid archive not counted")
	}
	inv.unavailable = 1
	check(false, "")
	inv.unavailable = 0
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := CheckStorageReplicas(ctx, cfg, inv, true, 64); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, version+".tar")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("current", filepath.Join(dir, version+".tar")); err != nil {
		t.Fatal(err)
	}
	check(true, "missing_or_invalid_archive")
	inv.change = true
	check(true, "changed_during_scan")
}
