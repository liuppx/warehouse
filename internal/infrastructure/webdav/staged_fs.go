package webdavfs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yeying-community/warehouse/internal/infrastructure/atomicfile"
	"golang.org/x/net/webdav"
)

// StagedWriteFileSystem writes one WebDAV PUT to a hidden sibling file. The
// caller publishes it with Commit after acquiring the storage-owner lock.
type StagedWriteFileSystem struct {
	base      *UnicodeFileSystem
	name      string
	target    string
	staged    string
	committed bool
}

func NewStagedWriteFileSystem(base *UnicodeFileSystem, name, uploadID string) (*StagedWriteFileSystem, error) {
	if base == nil || strings.TrimSpace(uploadID) == "" {
		return nil, fmt.Errorf("staged WebDAV filesystem requires a base filesystem and upload id")
	}
	relativeName := strings.TrimLeft(filepath.FromSlash(name), string(filepath.Separator))
	cleanName := filepath.Clean(relativeName)
	if cleanName == ".." || strings.HasPrefix(cleanName, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("invalid staged WebDAV target %q", name)
	}
	target := filepath.Join(base.dir, cleanName)
	relative, err := filepath.Rel(base.dir, target)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("invalid staged WebDAV target %q", name)
	}
	stageDirectory := filepath.Join(filepath.Dir(target), ".__warehouse_staging")
	if err := os.MkdirAll(stageDirectory, 0o700); err != nil {
		return nil, err
	}
	stageInfo, err := os.Lstat(stageDirectory)
	if err != nil || !stageInfo.IsDir() || stageInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("invalid WebDAV staging directory")
	}
	if err := os.Chmod(stageDirectory, 0o700); err != nil {
		return nil, err
	}
	if err := cleanupExpiredStagedUploads(stageDirectory, time.Now().Add(-24*time.Hour)); err != nil {
		return nil, err
	}
	cleanUploadID := filepath.Base(uploadID)
	if cleanUploadID != uploadID || cleanUploadID == "." || cleanUploadID == string(filepath.Separator) {
		return nil, fmt.Errorf("invalid staged WebDAV upload id")
	}
	return &StagedWriteFileSystem{
		base:   base,
		name:   filepath.ToSlash(cleanName),
		target: target,
		staged: filepath.Join(stageDirectory, cleanUploadID),
	}, nil
}

func cleanupExpiredStagedUploads(directory string, cutoff time.Time) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() && info.ModTime().Before(cutoff) {
			if err := os.Remove(filepath.Join(directory, entry.Name())); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

func (fsys *StagedWriteFileSystem) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	return fsys.base.Stat(ctx, name)
}

func (fsys *StagedWriteFileSystem) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	cleanName := filepath.ToSlash(filepath.Clean(strings.TrimLeft(filepath.FromSlash(name), string(filepath.Separator))))
	if cleanName == fsys.name && opensForWrite(flag) {
		if !shouldAtomicWrite(flag) {
			return nil, fmt.Errorf("unsupported staged WebDAV open flags")
		}
		return fsys.base.openAtomicWriteFile(fsys.staged, fsys.name, perm)
	}
	return fsys.base.OpenFile(ctx, name, flag, perm)
}

func (fsys *StagedWriteFileSystem) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	return fsys.base.Mkdir(ctx, name, perm)
}

func (fsys *StagedWriteFileSystem) Rename(ctx context.Context, oldName, newName string) error {
	return fsys.base.Rename(ctx, oldName, newName)
}

func (fsys *StagedWriteFileSystem) RemoveAll(ctx context.Context, name string) error {
	return fsys.base.RemoveAll(ctx, name)
}

func (fsys *StagedWriteFileSystem) ReadDir(ctx context.Context, name string) ([]os.FileInfo, error) {
	return fsys.base.ReadDir(ctx, name)
}

func (fsys *StagedWriteFileSystem) Commit() error {
	if err := os.Rename(fsys.staged, fsys.target); err != nil {
		return err
	}
	if err := atomicfile.SyncParent(filepath.Dir(fsys.target)); err != nil {
		return err
	}
	if err := atomicfile.SyncParent(filepath.Dir(fsys.staged)); err != nil {
		return err
	}
	fsys.committed = true
	return nil
}

func (fsys *StagedWriteFileSystem) Discard() {
	if fsys == nil || fsys.committed {
		return
	}
	_ = os.Remove(fsys.staged)
}

var _ webdav.FileSystem = (*StagedWriteFileSystem)(nil)
