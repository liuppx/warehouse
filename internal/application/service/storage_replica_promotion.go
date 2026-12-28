package service

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yeying-community/warehouse/internal/infrastructure/atomicfile"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
)

type StoragePromotionResult struct {
	OwnerID   string `json:"owner_id"`
	NodeID    string `json:"node_id"`
	Epoch     int64  `json:"epoch"`
	Version   string `json:"snapshot"`
	UsedSpace int64  `json:"used_space"`
}

func PromoteStorageReplica(ctx context.Context, cfg *config.Config, owners *repository.PostgresStorageOwnerRepository, recycleRepo repository.RecycleRepository,
	ownerID, source string, epoch int64) (StoragePromotionResult, error) {
	result := StoragePromotionResult{OwnerID: ownerID, NodeID: cfg.Node.ID, Epoch: epoch + 1}
	directory, err := openReplicationDirectory(cfg.Node.ReplicaDirectory, cfg.WebDAV.Directory, cfg.Node.ID)
	if err != nil {
		return result, fmt.Errorf("open local replica storage (stop the target Warehouse before promotion): %w", err)
	}
	defer directory.Close()
	err = owners.PromoteReplica(ctx, ownerID, source, cfg.Node.ID, epoch, func(assignment repository.StorageOwnerAssignment, revision string, sequence, usedSpace int64) error {
		position := repository.StorageOwnerRevision{Revision: revision, Sequence: sequence}
		result.Version = snapshotVersionV2(ownerID, assignment, position)
		result.UsedSpace = usedSpace
		snapshotDir := filepath.Join(directory.Name(), snapshotHash([]byte(ownerID)))
		items, err := recycleRepo.GetByUserID(ctx, ownerID)
		if err != nil {
			return err
		}
		if manifest, version := replicaManifestCurrent(snapshotDir); version == result.Version {
			if err := validateReplicaManifestPosition(cfg.Node.ForwardingSecret, ownerID, assignment, position, manifest); err != nil {
				return err
			}
			if manifest.BaseArchiveVersion == "" || currentSnapshot(snapshotDir) != manifest.BaseArchiveVersion {
				return errors.New("replica manifest full baseline is unavailable")
			}
			return restoreStorageManifestSnapshot(ctx, cfg, assignment.Directory, snapshotDir, manifest, usedSpace, items)
		}
		legacyVersion := snapshotVersion(ownerID, assignment, revision)
		if currentSnapshot(snapshotDir) != legacyVersion {
			return fmt.Errorf("current replica does not match the latest source revision and assignment; required snapshot %s", result.Version)
		}
		result.Version = legacyVersion
		return restoreStorageSnapshot(ctx, cfg, assignment.Directory, snapshotDir, result.Version, usedSpace, items)
	})
	return result, err
}

func extractStorageSnapshot(ctx context.Context, dest string, input io.Reader, expectedChecksum string) (int64, error) {
	digest := sha256.New()
	stream := io.TeeReader(replicationSourceReader{ctx: ctx, source: input}, digest)
	archive := tar.NewReader(stream)
	var activeBytes int64
	directoryTimes := make(map[string]time.Time)
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
		name := strings.TrimSuffix(header.Name, "/")
		if !fs.ValidPath(name) || strings.ContainsRune(name, '\\') ||
			(name != "assets" && name != "recycle" && !strings.HasPrefix(name, "assets/") && !strings.HasPrefix(name, "recycle/")) {
			return 0, fmt.Errorf("invalid snapshot path %q", header.Name)
		}
		target := filepath.Join(dest, filepath.FromSlash(name))
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.Mkdir(target, 0o755); err != nil {
				return 0, err
			}
			directoryTimes[target] = header.ModTime
		case tar.TypeReg:
			if name == "assets" || name == "recycle" {
				return 0, fmt.Errorf("expected snapshot directory at %q", name)
			}
			file, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, header.FileInfo().Mode().Perm())
			if err != nil {
				return 0, err
			}
			_, copyErr := io.Copy(file, archive)
			if copyErr == nil && !header.ModTime.IsZero() {
				copyErr = os.Chtimes(target, header.ModTime, header.ModTime)
			}
			if err := errors.Join(copyErr, file.Sync(), file.Close()); err != nil {
				return 0, err
			}
			if strings.HasPrefix(name, "assets/") {
				activeBytes += header.Size
			}
		default:
			return 0, fmt.Errorf("unsupported snapshot entry %q", header.Name)
		}
	}
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return 0, err
	}
	if hex.EncodeToString(digest.Sum(nil)) != expectedChecksum {
		return 0, errors.New("stored snapshot checksum mismatch")
	}
	for _, name := range []string{"assets", "recycle"} {
		info, err := os.Stat(filepath.Join(dest, name))
		if err != nil || !info.IsDir() {
			return 0, fmt.Errorf("missing snapshot directory %q", name)
		}
	}
	err := filepath.WalkDir(dest, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			if modified := directoryTimes[path]; !modified.IsZero() {
				if err := os.Chtimes(path, modified, modified); err != nil {
					return err
				}
			}
			return atomicfile.SyncParent(path)
		}
		return err
	})
	return activeBytes, err
}

func recoveryPathMatches(ctx context.Context, staged, existing string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	first, err := os.Lstat(staged)
	if err != nil {
		return false, err
	}
	second, err := os.Lstat(existing)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if first.IsDir() && second.IsDir() {
		a, err := os.ReadDir(staged)
		if err != nil {
			return false, err
		}
		b, err := os.ReadDir(existing)
		if err != nil {
			return false, err
		}
		if len(a) != len(b) {
			return false, fmt.Errorf("existing directory %q differs from snapshot", existing)
		}
		for i, entry := range a {
			if entry.Name() != b[i].Name() {
				return false, fmt.Errorf("existing directory %q differs from snapshot", existing)
			}
			match, err := recoveryPathMatches(ctx, filepath.Join(staged, entry.Name()), filepath.Join(existing, entry.Name()))
			if err != nil {
				return false, err
			}
			if !match {
				return false, fmt.Errorf("existing directory %q differs from snapshot", existing)
			}
		}
		return true, nil
	}
	if !first.Mode().IsRegular() || !second.Mode().IsRegular() || first.Size() != second.Size() {
		return false, fmt.Errorf("existing path %q differs from snapshot", existing)
	}
	a, err := recoveryFileHash(ctx, staged)
	if err != nil {
		return false, err
	}
	b, err := recoveryFileHash(ctx, existing)
	if err != nil {
		return false, err
	}
	if a != b {
		return false, fmt.Errorf("existing file %q differs from snapshot", existing)
	}
	return true, nil
}

func recoveryFileHash(ctx context.Context, path string) (string, error) {
	in, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer in.Close()
	sum := sha256.New()
	_, err = io.Copy(sum, replicationSourceReader{ctx: ctx, source: in})
	return hex.EncodeToString(sum.Sum(nil)), err
}
