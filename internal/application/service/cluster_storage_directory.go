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

	"github.com/yeying-community/warehouse/internal/infrastructure/atomicfile"
)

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
		return nil, fmt.Errorf("replica directory must be separate from the WebDAV directory")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create replica directory: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolve replica directory: %w", err)
	}
	if pathsOverlap(root, assetRoot) {
		return nil, fmt.Errorf("replica directory must be separate from the WebDAV directory")
	}
	nodeHash := sha256.Sum256([]byte(nodeID))
	localDirectory := filepath.Join(root, hex.EncodeToString(nodeHash[:]))
	if err := os.Mkdir(localDirectory, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create node replica directory: %w", err)
	}
	info, err := os.Lstat(localDirectory)
	if err != nil {
		return nil, fmt.Errorf("inspect node replica directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("node replica directory must be private: %s", localDirectory)
	}
	directory, err := os.Open(localDirectory)
	if err != nil {
		return nil, err
	}
	if err := lockVersionDirectory(directory); err != nil {
		_ = directory.Close()
		return nil, fmt.Errorf("lock node replica directory: %w", err)
	}
	if err := atomicfile.SyncParent(root); err != nil {
		_ = directory.Close()
		return nil, fmt.Errorf("sync replica directory: %w", err)
	}
	return directory, nil
}

func pathsOverlap(first, second string) bool {
	within := func(base, candidate string) bool {
		rel, err := filepath.Rel(base, candidate)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return within(first, second) || within(second, first)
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
