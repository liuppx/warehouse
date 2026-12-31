package service

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/yeying-community/warehouse/internal/infrastructure/atomicfile"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
)

const replicaDeltaManifestPath = "__warehouse_replica__/manifest.json"
const replicaDeltaBlobPrefix = "__warehouse_replica__/blobs/"
const maxReplicaManifestBytes = 256 << 20

var errDeltaUnconfirmed = errors.New("delta checksum missing")

func (s *StorageReplica) receiveSnapshotV2(ctx context.Context, resp *http.Response, assignment repository.StorageReplicaAssignment,
	directory, baseVersion, version, mode string) error {
	if mode == "full" {
		return s.receiveFullSnapshotV2(ctx, resp, assignment, directory, version)
	}
	if mode == "delta" {
		return s.receiveDeltaSnapshotV2(ctx, resp, assignment, directory, baseVersion, version)
	}
	return fmt.Errorf("unsupported replica response mode %q", mode)
}

func (s *StorageReplica) receiveFullSnapshotV2(ctx context.Context, resp *http.Response, assignment repository.StorageReplicaAssignment,
	directory, version string) error {
	target, err := atomicfile.Open(filepath.Join(directory, version+".tar"), 0o600)
	if err != nil {
		return err
	}
	defer target.Abort()
	digest := sha256.New()
	stream := io.TeeReader(resp.Body, io.MultiWriter(target, digest))
	archive := tar.NewReader(stream)
	manifest := replicaManifest{
		Format: replicaManifestFormat, OwnerHash: s.ownerPseudonym(assignment.OwnerID),
		NodeID: assignment.NodeID, ReplicaNodeID: assignment.ReplicaNodeID, Directory: assignment.Directory,
		Epoch: assignment.Epoch, Version: version, BaseArchiveVersion: version,
	}
	seen := make(map[string]bool)
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(header.Name, "/")
		if !validManifestPath(name) || seen[name] || header.Mode&^0o777 != 0 {
			return fmt.Errorf("invalid full replica path %q", header.Name)
		}
		seen[name] = true
		entry := replicaManifestEntry{Path: name, Mode: uint32(header.Mode), ModTimeNS: header.ModTime.UnixNano()}
		switch header.Typeflag {
		case tar.TypeDir:
			entry.Type, entry.Storage = "dir", "dir"
			manifest.Entries = append(manifest.Entries, entry)
		case tar.TypeReg, tar.TypeRegA:
			if name == "assets" || name == "recycle" || header.Size < 0 {
				return fmt.Errorf("invalid full replica file %q", header.Name)
			}
			entry.Type, entry.Storage, entry.SourcePath, entry.SourceMode, entry.SourceModTimeNS, entry.Size = "file", "base", name, uint32(header.Mode), header.ModTime.UnixNano(), header.Size
			hash := sha256.New()
			if _, err := io.Copy(hash, replicationSourceReader{ctx: ctx, source: archive}); err != nil {
				return err
			}
			entry.SHA256 = hex.EncodeToString(hash.Sum(nil))
			manifest.Entries = append(manifest.Entries, entry)
		default:
			return fmt.Errorf("unsupported full replica entry %q", header.Name)
		}
	}
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return err
	}
	checksum := hex.EncodeToString(digest.Sum(nil))
	if checksum != resp.Trailer.Get(snapshotDigestHeader) {
		return errors.New("snapshot checksum missing or invalid")
	}
	sortManifestEntries(&manifest)
	position, err := s.owners.ReplicaPosition(ctx, assignment.OwnerID)
	if err != nil {
		return err
	}
	manifest.Revision, manifest.Sequence = position.Revision, position.Sequence
	if snapshotVersionV2(assignment.OwnerID, assignment.StorageOwnerAssignment, position) != version {
		return errors.New("owner revision changed during full snapshot transfer")
	}
	if err := validateSnapshotManifest(manifest); err != nil {
		return err
	}
	if err := target.Close(); err != nil {
		return err
	}
	if err := atomicfile.WriteAll(filepath.Join(directory, version+".sha256"), strings.NewReader(checksum+"\n"), 0o600); err != nil {
		return err
	}
	if err := writeSnapshotManifest(directory, manifest); err != nil {
		return err
	}
	release, err := s.owners.PinSnapshot(ctx, assignment.OwnerID, assignment.StorageOwnerAssignment)
	if err != nil {
		return err
	}
	defer release()
	position, err = s.owners.ReplicaPosition(ctx, assignment.OwnerID)
	if err != nil || snapshotVersionV2(assignment.OwnerID, assignment.StorageOwnerAssignment, position) != version {
		return errors.New("owner changed before full snapshot publication")
	}
	if err := atomicfile.WriteAll(filepath.Join(directory, "current"), strings.NewReader(version+"\n"), 0o600); err != nil {
		return err
	}
	if err := atomicfile.WriteAll(filepath.Join(directory, "current.v2"), strings.NewReader(version+"\n"), 0o600); err != nil {
		return err
	}
	if err := cleanupSnapshots(directory, version); err != nil {
		return err
	}
	if err := cleanupReplicaManifests(directory, version); err != nil {
		return err
	}
	return cleanupReplicaBlobs(directory, manifest)
}

func (s *StorageReplica) receiveDeltaSnapshotV2(ctx context.Context, resp *http.Response, assignment repository.StorageReplicaAssignment,
	directory, baseVersion, version string) (returnErr error) {
	base, current := replicaManifestCurrent(directory)
	if current == "" || current != baseVersion || base.BaseArchiveVersion == "" {
		return errors.New("delta base snapshot is unavailable")
	}
	if currentSnapshot(directory) != base.BaseArchiveVersion || readSnapshotChecksum(directory, base.BaseArchiveVersion) == "" {
		return errors.New("delta full snapshot base is unavailable")
	}
	published := false
	defer func() {
		if published {
			return
		}
		if err := cleanupReplicaBlobs(directory, base); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("clean unreferenced delta blobs: %w", err))
		}
	}()
	digest := sha256.New()
	stream := io.TeeReader(resp.Body, digest)
	archive := tar.NewReader(stream)
	header, err := archive.Next()
	if err != nil || header.Name != replicaDeltaManifestPath || header.Typeflag != tar.TypeReg || header.Size < 1 || header.Size > maxReplicaManifestBytes {
		return errors.New("invalid delta manifest entry")
	}
	data, err := io.ReadAll(io.LimitReader(archive, header.Size+1))
	if err != nil || int64(len(data)) != header.Size {
		return errors.New("incomplete delta manifest")
	}
	var manifest replicaManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("decode delta manifest: %w", err)
	}
	if err := validateSnapshotManifest(manifest); err != nil {
		return err
	}
	if manifest.OwnerHash != base.OwnerHash || manifest.NodeID != assignment.NodeID || manifest.ReplicaNodeID != assignment.ReplicaNodeID ||
		manifest.Directory != assignment.Directory || manifest.Epoch != assignment.Epoch || manifest.Version != version ||
		manifest.ParentVersion != baseVersion || manifest.BaseArchiveVersion != base.BaseArchiveVersion ||
		manifest.Sequence <= base.Sequence || snapshotVersionV2(assignment.OwnerID, assignment.StorageOwnerAssignment,
		repository.StorageOwnerRevision{Revision: manifest.Revision, Sequence: manifest.Sequence}) != version {
		return errors.New("delta manifest does not match the current assignment or sequence")
	}
	if err := ensurePrivateReplicaSubdirectory(directory, "blobs"); err != nil {
		return err
	}
	targetSizes := make(map[string]int64)
	for _, entry := range manifest.Entries {
		if entry.Type != "file" || entry.Storage != "blob" {
			continue
		}
		if size, exists := targetSizes[entry.SHA256]; exists && size != entry.Size {
			return errors.New("delta manifest has inconsistent blob sizes")
		}
		targetSizes[entry.SHA256] = entry.Size
	}
	baseBlobs := make(map[string]bool)
	for _, entry := range base.Entries {
		if entry.Type == "file" && entry.Storage == "blob" {
			baseBlobs[entry.SHA256] = true
		}
	}
	received := make(map[string]bool)
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if header.Typeflag != tar.TypeReg || !strings.HasPrefix(header.Name, replicaDeltaBlobPrefix) || header.Size < 0 {
			return fmt.Errorf("invalid delta payload entry %q", header.Name)
		}
		blob := strings.TrimPrefix(header.Name, replicaDeltaBlobPrefix)
		if !validSnapshotHash(blob) || blob != strings.TrimPrefix(blob, "/") || received[blob] {
			return fmt.Errorf("invalid or duplicate delta blob %q", blob)
		}
		expectedSize, ok := targetSizes[blob]
		if !ok || expectedSize != header.Size {
			return fmt.Errorf("delta payload is absent from target manifest %q", blob)
		}
		file := manifestBlobPath(directory, blob)
		if info, statErr := os.Lstat(file); statErr == nil {
			if !info.Mode().IsRegular() || info.Size() != header.Size {
				return fmt.Errorf("invalid existing replica blob %q", blob)
			}
			existing, err := os.Open(file)
			if err != nil {
				return err
			}
			hash := sha256.New()
			_, hashErr := io.Copy(hash, existing)
			closeErr := existing.Close()
			if err := errors.Join(hashErr, closeErr); err != nil || hex.EncodeToString(hash.Sum(nil)) != blob {
				return fmt.Errorf("existing replica blob checksum mismatch %q", blob)
			}
			if _, err := io.Copy(io.Discard, replicationSourceReader{ctx: ctx, source: archive}); err != nil {
				return err
			}
			received[blob] = true
			continue
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return statErr
		}
		target, err := atomicfile.Open(file, 0o600)
		if err != nil {
			return err
		}
		hash := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(target, hash), replicationSourceReader{ctx: ctx, source: archive})
		if copyErr == nil && written != header.Size {
			copyErr = io.ErrUnexpectedEOF
		}
		if copyErr == nil && hex.EncodeToString(hash.Sum(nil)) != blob {
			copyErr = errors.New("replica blob checksum mismatch")
		}
		if copyErr != nil {
			target.Abort()
			return copyErr
		}
		if err := target.Close(); err != nil {
			return err
		}
		received[blob] = true
	}
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return err
	}
	checksum := hex.EncodeToString(digest.Sum(nil))
	if resp.Trailer.Get(snapshotDigestHeader) == "" {
		return errDeltaUnconfirmed
	}
	if checksum != resp.Trailer.Get(snapshotDigestHeader) {
		return errors.New("delta checksum invalid")
	}
	for blob, size := range targetSizes {
		file := manifestBlobPath(directory, blob)
		info, err := os.Lstat(file)
		if err != nil || !info.Mode().IsRegular() || info.Size() != size {
			return fmt.Errorf("delta target blob is missing or invalid %q", blob)
		}
		if !received[blob] && !baseBlobs[blob] {
			return fmt.Errorf("delta omitted new blob %q", blob)
		}
	}
	release, err := s.owners.PinSnapshot(ctx, assignment.OwnerID, assignment.StorageOwnerAssignment)
	if err != nil {
		return err
	}
	defer release()
	position, err := s.owners.ReplicaPosition(ctx, assignment.OwnerID)
	if err != nil || snapshotVersionV2(assignment.OwnerID, assignment.StorageOwnerAssignment, position) != version {
		return errors.New("owner changed before delta publication")
	}
	if strings.TrimSpace(readPointer(filepath.Join(directory, "current.v2"))) != baseVersion {
		return errors.New("delta base changed before publication")
	}
	if err := writeSnapshotManifest(directory, manifest); err != nil {
		return err
	}
	if err := atomicfile.WriteAll(filepath.Join(directory, "current.v2"), strings.NewReader(version+"\n"), 0o600); err != nil {
		return err
	}
	published = true
	return cleanupReplicaBlobs(directory, manifest)
}

func sortManifestEntries(manifest *replicaManifest) {
	sort.Slice(manifest.Entries, func(i, j int) bool { return manifest.Entries[i].Path < manifest.Entries[j].Path })
}

func readPointer(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func ensurePrivateReplicaSubdirectory(root, name string) error {
	directory := filepath.Join(root, name)
	if err := os.Mkdir(directory, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("unsafe replica subdirectory %q", name)
	}
	return nil
}

func cleanupReplicaBlobs(directory string, manifest replicaManifest) error {
	keep := make(map[string]bool)
	for _, entry := range manifest.Entries {
		if entry.Type == "file" && entry.Storage == "blob" {
			keep[entry.SHA256] = true
		}
	}
	blobDirectory := filepath.Join(directory, "blobs")
	info, err := os.Lstat(blobDirectory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return errors.New("unsafe replica blob directory")
	}
	entries, err := os.ReadDir(blobDirectory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || keep[entry.Name()] {
			continue
		}
		if !validSnapshotHash(entry.Name()) {
			return fmt.Errorf("unexpected replica blob entry %q", entry.Name())
		}
		if err := os.Remove(filepath.Join(blobDirectory, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func cleanupReplicaManifests(directory, current string) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, "._upload-") {
			continue
		}
		if strings.HasSuffix(name, ".manifest.json") {
			version := strings.TrimSuffix(name, ".manifest.json")
			if version != current {
				if err := os.Remove(filepath.Join(directory, name)); err != nil {
					return err
				}
			}
		}
		if strings.HasSuffix(name, ".manifest.sha256") {
			version := strings.TrimSuffix(name, ".manifest.sha256")
			if version != current {
				if err := os.Remove(filepath.Join(directory, name)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
