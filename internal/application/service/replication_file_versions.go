package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/yeying-community/warehouse/internal/infrastructure/atomicfile"
)

const replicationVersionTempPrefix = ".partial-"

// ReplicationFileVersions holds local copies of bytes referenced by the outbox.
// A process holds the directory lock until shutdown. The in-process lock
// prevents cleanup from racing publication of a file and its outbox rows.
type ReplicationFileVersions struct {
	directory *os.File
	mu        sync.RWMutex
}

// OpenReplicationFileVersions opens a private, node-specific directory on local disk.
func OpenReplicationFileVersions(root, webdavRoot, sourceNodeID string) (*ReplicationFileVersions, error) {
	if root == "" {
		return nil, nil
	}
	directory, err := openReplicationDirectory(root, webdavRoot, sourceNodeID)
	if err != nil {
		return nil, fmt.Errorf("open replication file versions: %w", err)
	}
	return &ReplicationFileVersions{directory: directory}, nil
}

func openReplicationDirectory(root, webdavRoot, nodeID string) (*os.File, error) {
	assetRoot, err := filepath.EvalSymlinks(webdavRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve WebDAV directory: %w", err)
	}
	assetRoot, err = filepath.Abs(assetRoot)
	if err != nil {
		return nil, err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if pathsOverlap(root, assetRoot) {
		return nil, fmt.Errorf("replication directory must be separate from the WebDAV directory")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create replication directory: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolve replication directory: %w", err)
	}
	if pathsOverlap(root, assetRoot) {
		return nil, fmt.Errorf("replication directory must be separate from the WebDAV directory")
	}
	nodeHash := sha256.Sum256([]byte(nodeID))
	localDirectory := filepath.Join(root, hex.EncodeToString(nodeHash[:]))
	if err := os.Mkdir(localDirectory, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create node replication directory: %w", err)
	}
	info, err := os.Lstat(localDirectory)
	if err != nil {
		return nil, fmt.Errorf("inspect node replication directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("node replication directory must be private: %s", localDirectory)
	}
	directory, err := os.Open(localDirectory)
	if err != nil {
		return nil, fmt.Errorf("open node replication directory: %w", err)
	}
	if err := lockVersionDirectory(directory); err != nil {
		_ = directory.Close()
		return nil, fmt.Errorf("lock node replication directory: %w", err)
	}
	// Persist the node directory itself before placing referenced files in it.
	if err := atomicfile.SyncParent(root); err != nil {
		_ = directory.Close()
		return nil, fmt.Errorf("sync replication directory: %w", err)
	}
	return directory, nil
}

func (v *ReplicationFileVersions) Close() error {
	return v.directory.Close()
}

type replicationFileVersion struct {
	id     string
	size   int64
	sha256 string
}

// capture requires a read lock held through the caller's outbox commit.
func (v *ReplicationFileVersions) capture(ctx context.Context, fullPath string) (replicationFileVersion, error) {
	var version replicationFileVersion
	source, err := os.Open(fullPath)
	if err != nil {
		return version, fmt.Errorf("open replication source: %w", err)
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return version, fmt.Errorf("stat replication source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return version, fmt.Errorf("replication source is not a regular file")
	}
	versionID, err := uuid.NewRandom()
	if err != nil {
		return version, fmt.Errorf("create replication file version ID: %w", err)
	}
	file, err := os.CreateTemp(v.directory.Name(), replicationVersionTempPrefix+"*")
	if err != nil {
		return version, fmt.Errorf("create replication file version: %w", err)
	}
	defer os.Remove(file.Name())
	defer file.Close()
	hasher := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, hasher), replicationSourceReader{ctx: ctx, source: source})
	if err != nil {
		return version, fmt.Errorf("copy replication file version: %w", err)
	}
	if err := file.Sync(); err != nil {
		return version, fmt.Errorf("sync replication file version: %w", err)
	}
	if err := file.Close(); err != nil {
		return version, fmt.Errorf("close replication file version: %w", err)
	}
	id := versionID.String()
	if err := os.Rename(file.Name(), filepath.Join(v.directory.Name(), id)); err != nil {
		return version, fmt.Errorf("publish replication file version: %w", err)
	}
	if err := atomicfile.SyncParent(v.directory.Name()); err != nil {
		return version, fmt.Errorf("sync published replication file version: %w", err)
	}
	return replicationFileVersion{id: id, size: size, sha256: hex.EncodeToString(hasher.Sum(nil))}, nil
}

type replicationSourceReader struct {
	ctx    context.Context
	source io.Reader
}

func (r replicationSourceReader) Read(buf []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.source.Read(buf)
}

func (v *ReplicationFileVersions) path(id string) (string, error) {
	if !validFileVersionID(id) {
		return "", fmt.Errorf("invalid replication file version ID")
	}
	if v == nil {
		return "", fmt.Errorf("replication file version directory is not configured")
	}
	return filepath.Join(v.directory.Name(), id), nil
}

func (v *ReplicationFileVersions) cleanup(ctx context.Context, listRetained func(context.Context) (map[string]struct{}, error)) error {
	if !v.mu.TryLock() {
		return nil
	}
	defer v.mu.Unlock()
	entries, err := os.ReadDir(v.directory.Name())
	if err != nil || len(entries) == 0 {
		return err
	}
	retained, err := listRetained(ctx)
	if err != nil {
		return err
	}
	var cleanupErr error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return errors.Join(cleanupErr, err)
		}
		name := entry.Name()
		if !entry.Type().IsRegular() || !validFileVersionID(name) && !strings.HasPrefix(name, replicationVersionTempPrefix) {
			continue
		}
		if _, keep := retained[name]; keep {
			continue
		}
		if err := os.Remove(filepath.Join(v.directory.Name(), name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	return cleanupErr
}

func validFileVersionID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.Version() == 4 && parsed.String() == id
}

func pathsOverlap(first, second string) bool {
	within := func(base, candidate string) bool {
		rel, err := filepath.Rel(base, candidate)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return within(first, second) || within(second, first)
}
