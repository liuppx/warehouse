package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
)

type ReplicaCheckResult struct {
	Node               string            `json:"node"`
	Assigned           int               `json:"assigned"`
	ClusterUnavailable int               `json:"cluster_unavailable"`
	Current            int               `json:"current"`
	Verified           int               `json:"verified"`
	BytesRead          int64             `json:"bytes_read"`
	Checksum           bool              `json:"checksum"`
	Issues             map[string]string `json:"issues"`
}

func (r ReplicaCheckResult) Healthy() bool {
	return r.ClusterUnavailable == 0 && len(r.Issues) == 0 && r.Assigned == r.Current && (!r.Checksum || r.Verified == r.Assigned)
}

type replicaInventory interface {
	ReplicaAuditInventory(context.Context, string) (map[string]repository.ReplicaAuditEntry, int, error)
}

// Read the inventory before and after the scan without pinning owners or
// acquiring the running replica worker's lock. Never create or repair files.
func CheckStorageReplicas(ctx context.Context, cfg *config.Config, owners replicaInventory, checksum bool, mibPerSecond int) (ReplicaCheckResult, error) {
	result := ReplicaCheckResult{Node: cfg.Node.ID, Checksum: checksum, Issues: make(map[string]string)}
	if cfg.Node.Role != "cluster" || result.Node == "" || cfg.Node.ReplicaDirectory == "" || mibPerSecond < 1 {
		return result, fmt.Errorf("expected a cluster node with local replicas and a positive read rate")
	}
	root := filepath.Join(cfg.Node.ReplicaDirectory, snapshotHash([]byte(result.Node)))
	if !privateSnapshotDirectory(root) {
		return result, fmt.Errorf("local node replica directory missing or not private")
	}
	inventory, unavailable, err := owners.ReplicaAuditInventory(ctx, result.Node)
	if err != nil {
		return result, err
	}
	result.Assigned = len(inventory)
	result.ClusterUnavailable = unavailable
	var buf []byte
	if checksum {
		buf = make([]byte, 1<<20)
	}
	for id, entry := range inventory {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		key := snapshotHash([]byte(id))
		version := snapshotVersion(id, entry.StorageOwnerAssignment, entry.Revision)
		issue, n := checkPublishedReplica(ctx, filepath.Join(root, key), version, checksum, mibPerSecond, buf)
		result.BytesRead += n
		if issue != "" {
			result.Issues[key] = issue
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	latest, unavailable, err := owners.ReplicaAuditInventory(ctx, result.Node)
	if err != nil {
		return result, err
	}
	result.ClusterUnavailable = max(unavailable, result.ClusterUnavailable)
	for id, entry := range inventory {
		key := snapshotHash([]byte(id))
		current, ok := latest[id]
		if !ok || current != entry {
			result.Issues[key] = "changed_during_scan"
		} else if result.Issues[key] == "" {
			result.Current++
			if checksum {
				result.Verified++
			}
		}
	}
	for id := range latest {
		if _, ok := inventory[id]; !ok {
			result.Issues[snapshotHash([]byte(id))] = "changed_during_scan"
		}
	}
	return result, nil
}

func privateSnapshotDirectory(dir string) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && info.Mode().Perm()&0o077 == 0
}

func auditSnapshotHash(file string) string {
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 128 {
		return ""
	}
	data, err := os.ReadFile(file)
	hash := strings.TrimSpace(string(data))
	if err != nil || !validSnapshotHash(hash) {
		return ""
	}
	return hash
}

func checkPublishedReplica(ctx context.Context, dir, expected string, checksum bool, mibPerSecond int, buf []byte) (string, int64) {
	if !privateSnapshotDirectory(dir) {
		return "missing_or_unsafe_directory", 0
	}
	pointer := filepath.Join(dir, "current")
	version := auditSnapshotHash(pointer)
	if version == "" {
		return "invalid_pointer", 0
	}
	if version != expected {
		return "stale", 0
	}
	sidecar := filepath.Join(dir, version+".sha256")
	digest := auditSnapshotHash(sidecar)
	if digest == "" {
		return "invalid_checksum_file", 0
	}
	archive := filepath.Join(dir, version+".tar")
	info, err := os.Lstat(archive)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return "missing_or_invalid_archive", 0
	}
	if !checksum {
		return "", 0
	}

	file, err := os.Open(archive)
	if err != nil {
		return "unreadable_archive", 0
	}
	defer file.Close()
	h := sha256.New()
	var total int64
	start := time.Now()
	for {
		if ctx.Err() != nil {
			return "cancelled", total
		}
		n, err := file.Read(buf)
		h.Write(buf[:n])
		total += int64(n)
		if err == io.EOF {
			break
		}
		if err != nil {
			return "unreadable_archive", total
		}
		// Keep at most one buffer in flight, including across small archives.
		elapsed := time.Duration(float64(total) * float64(time.Second) / (float64(mibPerSecond) * (1 << 20)))
		if delay := elapsed - time.Since(start); delay > 0 {
			select {
			case <-ctx.Done():
				return "cancelled", total
			case <-time.After(delay):
			}
		}
	}
	after, err := os.Lstat(archive)
	if err != nil || !os.SameFile(info, after) || !info.ModTime().Equal(after.ModTime()) || total != after.Size() ||
		auditSnapshotHash(pointer) != version || auditSnapshotHash(sidecar) != digest {
		return "changed_during_scan", total
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		return "checksum_mismatch", total
	}
	return "", total
}
