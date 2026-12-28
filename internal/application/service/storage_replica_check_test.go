package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
	cfg := &config.Config{Node: config.NodeConfig{ID: "target", Role: "cluster", ForwardingSecret: "test-cluster-secret", ReplicaDirectory: t.TempDir()}}
	entry := repository.ReplicaAuditEntry{
		StorageReplicaAssignment: repository.StorageReplicaAssignment{
			OwnerID: "user", StorageOwnerAssignment: repository.StorageOwnerAssignment{NodeID: "source", Directory: "assets", Epoch: 5, ReplicaNodeID: "target"},
		}, Revision: "revision",
	}
	inv := &testReplicaInventory{entry: entry}
	key := ownerPseudonym(cfg.Node.ForwardingSecret, entry.OwnerID)
	root := filepath.Join(cfg.Node.ReplicaDirectory, snapshotHash([]byte(cfg.Node.ID)))
	dir := filepath.Join(root, snapshotHash([]byte(entry.OwnerID)))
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

func TestCheckStorageReplicasValidatesV2ManifestAndBlob(t *testing.T) {
	cfg := &config.Config{Node: config.NodeConfig{ID: "target", Role: "cluster", ForwardingSecret: "test-cluster-secret", ReplicaDirectory: t.TempDir()}}
	entry := repository.ReplicaAuditEntry{
		StorageReplicaAssignment: repository.StorageReplicaAssignment{
			OwnerID: "owner-2", StorageOwnerAssignment: repository.StorageOwnerAssignment{
				NodeID: "source", ReplicaNodeID: "target", Directory: "owner-dir", Epoch: 3,
			},
		},
		Revision: "rev-2", Sequence: 9,
	}
	inv := &testReplicaInventory{entry: entry}
	root := filepath.Join(cfg.Node.ReplicaDirectory, snapshotHash([]byte(cfg.Node.ID)))
	directory := filepath.Join(root, snapshotHash([]byte(entry.OwnerID)))
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	blob := []byte("incremental-content")
	blobHash := hashBytes(blob)
	if err := os.Mkdir(filepath.Join(directory, "blobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "blobs", blobHash), blob, 0o600); err != nil {
		t.Fatal(err)
	}
	baseVersion := snapshotHash([]byte("full-base"))
	baseArchive := []byte("a complete owner baseline archive")
	if err := os.WriteFile(filepath.Join(directory, baseVersion+".tar"), baseArchive, 0o600); err != nil {
		t.Fatal(err)
	}
	baseDigest := sha256.Sum256(baseArchive)
	if err := os.WriteFile(filepath.Join(directory, baseVersion+".sha256"), []byte(hex.EncodeToString(baseDigest[:])+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	version := snapshotVersionV2(entry.OwnerID, entry.StorageOwnerAssignment,
		repository.StorageOwnerRevision{Revision: entry.Revision, Sequence: entry.Sequence})
	manifest := replicaManifest{
		Format: replicaManifestFormat, OwnerHash: ownerPseudonym(cfg.Node.ForwardingSecret, entry.OwnerID), NodeID: entry.NodeID,
		ReplicaNodeID: entry.ReplicaNodeID, Directory: entry.Directory, Epoch: entry.Epoch,
		Revision: entry.Revision, Sequence: entry.Sequence, Version: version, BaseArchiveVersion: baseVersion,
		Entries: []replicaManifestEntry{
			{Path: "assets", Type: "dir", Mode: 0o700, Storage: "dir"},
			{Path: "assets/new.bin", Type: "file", Mode: 0o600, Size: int64(len(blob)), SHA256: blobHash, Storage: "blob"},
			{Path: "recycle", Type: "dir", Mode: 0o700, Storage: "dir"},
		},
	}
	if err := writeSnapshotManifest(directory, manifest); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"current": baseVersion + "\n", "current.v2": version + "\n"} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(deep bool, want string) ReplicaCheckResult {
		t.Helper()
		result, err := CheckStorageReplicas(context.Background(), cfg, inv, deep, 64)
		if err != nil {
			t.Fatalf("check replicas: %v", err)
		}
		key := ownerPseudonym(cfg.Node.ForwardingSecret, entry.OwnerID)
		if result.Issues[key] != want {
			t.Fatalf("issue = %q, want %q, full result %+v", result.Issues[key], want, result)
		}
		return result
	}
	if result := check(false, ""); !result.Healthy() || result.Current != 1 {
		t.Fatalf("metadata check did not accept valid v2 replica: %+v", result)
	}
	if err := os.WriteFile(filepath.Join(directory, "blobs", blobHash), []byte(strings.Repeat("x", len(blob))), 0o600); err != nil {
		t.Fatal(err)
	}
	check(false, "")
	check(true, "blob_checksum_mismatch")
	if err := os.Remove(filepath.Join(directory, "blobs", blobHash)); err != nil {
		t.Fatal(err)
	}
	check(false, "missing_or_invalid_blob")
}
