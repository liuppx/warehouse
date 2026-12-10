package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/yeying-community/warehouse/internal/domain/recycle"
	"github.com/yeying-community/warehouse/internal/infrastructure/atomicfile"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
)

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
		// Quota usage follows the persisted recycle item size. Recycled
		// directories with Size == 0 still contain files, but their contents
		// are not counted toward the user's stored used_space value.
		total += item.Size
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
