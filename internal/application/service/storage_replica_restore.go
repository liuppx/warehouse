package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/yeying-community/warehouse/internal/domain/recycle"
	"github.com/yeying-community/warehouse/internal/infrastructure/atomicfile"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
)

func restoreStorageManifestSnapshot(ctx context.Context, cfg *config.Config, directory, snapshotDir string,
	manifest replicaManifest, usedSpace int64, items []*recycle.RecycleItem) error {
	if err := validateSnapshotManifest(manifest); err != nil {
		return err
	}
	baseChecksum := readSnapshotChecksum(snapshotDir, manifest.BaseArchiveVersion)
	if baseChecksum == "" {
		return errors.New("replica manifest base archive checksum is unavailable")
	}
	baseInput, err := os.Open(filepath.Join(snapshotDir, manifest.BaseArchiveVersion+".tar"))
	if err != nil {
		return err
	}
	defer baseInput.Close()
	stage, err := os.MkdirTemp(cfg.WebDAV.Directory, ".warehouse-restore-v2-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	baseStage := filepath.Join(stage, ".base")
	if err := os.Mkdir(baseStage, 0o700); err != nil {
		return err
	}
	if _, err := extractStorageSnapshot(ctx, baseStage, baseInput, baseChecksum); err != nil {
		return fmt.Errorf("extract replica base: %w", err)
	}
	var activeBytes int64
	if err := os.RemoveAll(filepath.Join(stage, "assets")); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(stage, "recycle")); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(stage, "assets"), 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(stage, "recycle"), 0o700); err != nil {
		return err
	}
	for _, entry := range manifest.Entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		destination := filepath.Join(stage, filepath.FromSlash(entry.Path))
		if entry.Type == "dir" {
			if err := os.MkdirAll(destination, 0o700); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			return err
		}
		var source string
		switch entry.Storage {
		case "base":
			if !validManifestPath(entry.SourcePath) {
				return fmt.Errorf("invalid base source for %q", entry.Path)
			}
			source = filepath.Join(baseStage, filepath.FromSlash(entry.SourcePath))
		case "blob":
			source = manifestBlobPath(snapshotDir, entry.SHA256)
		default:
			return fmt.Errorf("invalid storage source for %q", entry.Path)
		}
		input, err := os.Open(source)
		if err != nil {
			return err
		}
		info, err := input.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() != entry.Size {
			_ = input.Close()
			return fmt.Errorf("invalid manifest source file for %q", entry.Path)
		}
		output, err := atomicfile.Open(destination, 0o600)
		if err != nil {
			_ = input.Close()
			return err
		}
		hash := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(output, hash), replicationSourceReader{ctx: ctx, source: input})
		closeErr := input.Close()
		if err := errors.Join(copyErr, closeErr); err != nil {
			output.Abort()
			return err
		}
		if written != entry.Size || hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
			output.Abort()
			return fmt.Errorf("manifest source checksum mismatch for %q", entry.Path)
		}
		if err := output.Close(); err != nil {
			return err
		}
		if strings.HasPrefix(entry.Path, "assets/") {
			activeBytes += entry.Size
		}
	}
	recycleEntries, recycleBytes, err := verifyRecoveryRecycle(stage, items)
	if err != nil {
		return err
	}
	if total := activeBytes + recycleBytes; total != usedSpace {
		return fmt.Errorf("snapshot usage %d bytes differs from database used space %d bytes", total, usedSpace)
	}
	if err := publishStorageRestore(ctx, cfg.WebDAV.Directory, directory, stage, recycleEntries); err != nil {
		return err
	}
	return restoreManifestMetadata(ctx, cfg.WebDAV.Directory, directory, manifest)
}

func restoreManifestMetadata(ctx context.Context, root, directory string, manifest replicaManifest) error {
	files := make([]replicaManifestEntry, 0)
	directories := make([]replicaManifestEntry, 0)
	for _, entry := range manifest.Entries {
		if entry.Path == "recycle" {
			continue
		}
		if entry.Type == "dir" {
			directories = append(directories, entry)
		} else {
			files = append(files, entry)
		}
	}
	pathFor := func(name string) string {
		if name == "assets" {
			return filepath.Join(root, directory)
		}
		if strings.HasPrefix(name, "assets/") {
			return filepath.Join(root, directory, filepath.FromSlash(strings.TrimPrefix(name, "assets/")))
		}
		return filepath.Join(root, ".recycle", filepath.FromSlash(strings.TrimPrefix(name, "recycle/")))
	}
	apply := func(entry replicaManifestEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		destination := pathFor(entry.Path)
		if err := os.Chmod(destination, fs.FileMode(entry.Mode)); err != nil {
			return err
		}
		if entry.ModTimeNS != 0 {
			modified := time.Unix(0, entry.ModTimeNS)
			if err := os.Chtimes(destination, modified, modified); err != nil {
				return err
			}
		}
		return atomicfile.SyncParent(destination)
	}
	for _, entry := range files {
		if err := apply(entry); err != nil {
			return err
		}
	}
	sort.Slice(directories, func(i, j int) bool {
		leftDepth := strings.Count(directories[i].Path, "/")
		rightDepth := strings.Count(directories[j].Path, "/")
		if leftDepth != rightDepth {
			return leftDepth > rightDepth
		}
		return directories[i].Path > directories[j].Path
	})
	for _, entry := range directories {
		if err := apply(entry); err != nil {
			return err
		}
	}
	return nil
}

func restoreStorageSnapshot(ctx context.Context, cfg *config.Config, directory, snapshotDir, version string, usedSpace int64, items []*recycle.RecycleItem) error {
	checksum := readSnapshotChecksum(snapshotDir, version)
	if checksum == "" {
		return errors.New("snapshot checksum is unavailable; refresh the replica while the source is available")
	}
	input, err := os.Open(filepath.Join(snapshotDir, version+".tar"))
	if err != nil {
		return err
	}
	defer input.Close()
	stage, err := os.MkdirTemp(cfg.WebDAV.Directory, ".warehouse-restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	activeBytes, err := extractStorageSnapshot(ctx, stage, input, checksum)
	if err != nil {
		return fmt.Errorf("extract snapshot: %w", err)
	}
	recycleEntries, recycleBytes, err := verifyRecoveryRecycle(stage, items)
	if err != nil {
		return err
	}
	if total := activeBytes + recycleBytes; total != usedSpace {
		return fmt.Errorf("snapshot usage %d bytes differs from database used space %d bytes", total, usedSpace)
	}
	return publishStorageRestore(ctx, cfg.WebDAV.Directory, directory, stage, recycleEntries)
}

func verifyRecoveryRecycle(stage string, items []*recycle.RecycleItem) ([]os.DirEntry, int64, error) {
	// Reuse the legacy recycle filename lookup against the staged archive.
	if err := os.Rename(filepath.Join(stage, "recycle"), filepath.Join(stage, ".recycle")); err != nil {
		return nil, 0, err
	}
	stagedConfig := &config.Config{}
	stagedConfig.WebDAV.Directory = stage
	stagedRecycle := &RecycleService{config: stagedConfig}

	entries, err := os.ReadDir(stagedRecycle.getRecycleDir())
	if err != nil {
		return nil, 0, err
	}
	if len(entries) != len(items) {
		return nil, 0, errors.New("recycle snapshot entry count differs from database")
	}
	checked := make(map[string]bool, len(items))
	var total int64
	for _, item := range items {
		file, err := stagedRecycle.findRecyclePath(item)
		if err != nil || filepath.Dir(file) != stagedRecycle.getRecycleDir() || checked[file] {
			return nil, 0, fmt.Errorf("recycle archive entry mismatch for %q", item.Hash)
		}
		checked[file] = true
		info, err := os.Lstat(file)
		if err != nil || info.IsDir() != item.IsDir {
			return nil, 0, fmt.Errorf("recycle archive entry type mismatch for %q", item.Hash)
		}
		size, err := calculatePathSize(file)
		if err != nil {
			return nil, 0, err
		}
		// WebDAV records zero for recycled directories while their contents
		// continue to count toward the stored quota until permanent deletion.
		if size != item.Size && !(item.IsDir && item.Size == 0) {
			return nil, 0, fmt.Errorf("recycle archive size differs for %q", item.Hash)
		}
		total += size
	}
	return entries, total, nil
}

func publishStorageRestore(ctx context.Context, root, directory, stage string, recycleEntries []os.DirEntry) error {
	recycleDir := filepath.Join(root, ".recycle")
	if len(recycleEntries) > 0 {
		if err := os.Mkdir(recycleDir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		info, err := os.Lstat(recycleDir)
		if err != nil || !info.IsDir() {
			return errors.New("target recycle path must be a directory")
		}
	}
	type move struct{ from, to string }
	moves := make([]move, 0, len(recycleEntries)+1)
	for _, entry := range recycleEntries {
		moves = append(moves, move{filepath.Join(stage, ".recycle", entry.Name()), filepath.Join(recycleDir, entry.Name())})
	}
	moves = append(moves, move{filepath.Join(stage, "assets"), filepath.Join(root, directory)})
	pending := make([]move, 0, len(moves))
	for _, item := range moves {
		matches, err := recoveryPathMatches(ctx, item.from, item.to)
		if err != nil {
			return err
		}
		if !matches {
			pending = append(pending, item)
		}
	}
	for _, item := range pending {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.Rename(item.from, item.to); err != nil {
			return err
		}
	}
	if len(recycleEntries) > 0 {
		if err := atomicfile.SyncParent(recycleDir); err != nil {
			return err
		}
	}
	return atomicfile.SyncParent(root)
}
