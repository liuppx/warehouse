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
	"path"
	"path/filepath"
	"strings"

	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
)

func (s *StorageReplica) writeSnapshot(ctx context.Context, out io.Writer, ownerID, directory string) error {
	root, err := os.OpenRoot(s.cfg.WebDAV.Directory)
	if err != nil {
		return err
	}
	defer root.Close()

	archive := tar.NewWriter(out)
	if err := archive.WriteHeader(&tar.Header{Name: "assets/", Mode: 0o700, Typeflag: tar.TypeDir}); err != nil {
		return err
	}
	if err := appendSnapshotTree(ctx, archive, root, directory, "assets", true); err != nil {
		return err
	}
	if err := archive.WriteHeader(&tar.Header{Name: "recycle/", Mode: 0o700, Typeflag: tar.TypeDir}); err != nil {
		return err
	}
	items, err := s.recycle.recycleRepo.GetByUserID(ctx, ownerID)
	if err != nil {
		return err
	}
	if len(items) > 0 {
		info, err := root.Lstat(".recycle")
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("invalid recycle directory")
		}
	}
	for _, item := range items {
		file, err := s.recycle.findRecyclePath(item)
		if err != nil {
			return fmt.Errorf("resolve recycle item %q: %w", item.Hash, err)
		}
		if filepath.Dir(file) != s.recycle.getRecycleDir() {
			return fmt.Errorf("invalid recycle path for item %q", item.Hash)
		}
		name := filepath.Base(file)
		if err := appendSnapshotTree(ctx, archive, root, ".recycle/"+name, "recycle/"+name, false); err != nil {
			return err
		}
	}
	return archive.Close()
}

// writeSnapshotWithManifest creates the initial v2 baseline and its manifest
// in one pass. Hashing each file while writing the legacy-compatible tar avoids
// reading a large owner tree once to build metadata and a second time to send
// the baseline.
func (s *StorageReplica) writeSnapshotWithManifest(ctx context.Context, out io.Writer, ownerID string,
	assignment repository.StorageOwnerAssignment, position repository.StorageOwnerRevision) (replicaManifest, error) {
	manifest := replicaManifest{
		Format: replicaManifestFormat, OwnerHash: s.ownerPseudonym(ownerID),
		NodeID: assignment.NodeID, ReplicaNodeID: assignment.ReplicaNodeID, Directory: assignment.Directory,
		Epoch: assignment.Epoch, Revision: position.Revision, Sequence: position.Sequence,
		Version: snapshotVersionV2(ownerID, assignment, position),
	}
	manifest.BaseArchiveVersion = manifest.Version
	manifest.Entries = append(manifest.Entries,
		replicaManifestEntry{Path: "assets", Type: "dir", Mode: 0o700, Storage: "dir"},
		replicaManifestEntry{Path: "recycle", Type: "dir", Mode: 0o700, Storage: "dir"},
	)

	root, err := os.OpenRoot(s.cfg.WebDAV.Directory)
	if err != nil {
		return replicaManifest{}, err
	}
	defer root.Close()
	archive := tar.NewWriter(out)
	if err := archive.WriteHeader(&tar.Header{Name: "assets/", Mode: 0o700, Typeflag: tar.TypeDir}); err != nil {
		return replicaManifest{}, err
	}
	if err := appendSnapshotTreeWithManifest(ctx, archive, root, assignment.Directory, "assets", true, &manifest); err != nil {
		return replicaManifest{}, err
	}
	if err := archive.WriteHeader(&tar.Header{Name: "recycle/", Mode: 0o700, Typeflag: tar.TypeDir}); err != nil {
		return replicaManifest{}, err
	}
	items, err := s.recycle.recycleRepo.GetByUserID(ctx, ownerID)
	if err != nil {
		return replicaManifest{}, err
	}
	if len(items) > 0 {
		info, err := root.Lstat(".recycle")
		if err != nil {
			return replicaManifest{}, err
		}
		if !info.IsDir() {
			return replicaManifest{}, errors.New("invalid recycle directory")
		}
	}
	for _, item := range items {
		file, err := s.recycle.findRecyclePath(item)
		if err != nil {
			return replicaManifest{}, fmt.Errorf("resolve recycle item %q: %w", item.Hash, err)
		}
		if filepath.Dir(file) != s.recycle.getRecycleDir() {
			return replicaManifest{}, fmt.Errorf("invalid recycle path for item %q", item.Hash)
		}
		name := filepath.Base(file)
		if err := appendSnapshotTreeWithManifest(ctx, archive, root, ".recycle/"+name, "recycle/"+name, false, &manifest); err != nil {
			return replicaManifest{}, err
		}
	}
	if err := archive.Close(); err != nil {
		return replicaManifest{}, err
	}
	sortManifestEntries(&manifest)
	if err := validateSnapshotManifest(manifest); err != nil {
		return replicaManifest{}, err
	}
	return manifest, nil
}

func appendSnapshotTree(ctx context.Context, archive *tar.Writer, root *os.Root, source, destination string, skipRoot bool) error {
	info, err := root.Lstat(source)
	if skipRoot && errors.Is(err, fs.ErrNotExist) {
		// An assigned user may not yet have accessed their storage.
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || skipRoot && !info.IsDir() {
		return fmt.Errorf("unsupported snapshot source %q", source)
	}
	return fs.WalkDir(root.FS(), source, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if file == source && skipRoot {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported snapshot entry %q", file)
		}
		name := destination
		if file != source {
			name = path.Join(destination, strings.TrimPrefix(file, source+"/"))
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = name
		if info.IsDir() {
			header.Name += "/"
			return archive.WriteHeader(header)
		}
		input, err := root.Open(file)
		if err != nil {
			return err
		}
		defer input.Close()
		if err := archive.WriteHeader(header); err != nil {
			return err
		}
		_, err = io.Copy(archive, input)
		return err
	})
}

func appendSnapshotTreeWithManifest(ctx context.Context, archive *tar.Writer, root *os.Root,
	source, destination string, skipRoot bool, manifest *replicaManifest) error {
	info, err := root.Lstat(source)
	if skipRoot && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || skipRoot && !info.IsDir() {
		return fmt.Errorf("unsupported snapshot source %q", source)
	}
	return fs.WalkDir(root.FS(), source, func(file string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if file == source && skipRoot {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported snapshot entry %q", file)
		}
		name := destination
		if file != source {
			name = path.Join(destination, strings.TrimPrefix(file, source+"/"))
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = name
		item := replicaManifestEntry{Path: name, Mode: uint32(info.Mode().Perm()), ModTimeNS: info.ModTime().UnixNano(), Storage: "dir"}
		if info.IsDir() {
			header.Name += "/"
			item.Type = "dir"
			manifest.Entries = append(manifest.Entries, item)
			return archive.WriteHeader(header)
		}
		item.Type, item.Size = "file", info.Size()
		item.FileIdentity, item.ChangeTimeNS = fileChangeIdentity(info)
		input, err := root.Open(file)
		if err != nil {
			return err
		}
		if err := archive.WriteHeader(header); err != nil {
			_ = input.Close()
			return err
		}
		digest := sha256.New()
		written, copyErr := io.Copy(archive, io.TeeReader(replicationSourceReader{ctx: ctx, source: input}, digest))
		closeErr := input.Close()
		if err := errors.Join(copyErr, closeErr); err != nil {
			return err
		}
		if written != info.Size() {
			return io.ErrUnexpectedEOF
		}
		item.SHA256 = hex.EncodeToString(digest.Sum(nil))
		item.Storage, item.SourcePath = "base", item.Path
		item.SourceMode, item.SourceModTimeNS = item.Mode, item.ModTimeNS
		manifest.Entries = append(manifest.Entries, item)
		return nil
	})
}
