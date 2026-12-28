package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/yeying-community/warehouse/internal/infrastructure/atomicfile"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
)

const replicaManifestFormat = 1

type replicaManifest struct {
	Format             int                     `json:"format"`
	OwnerHash          string                  `json:"owner_hash"`
	NodeID             string                  `json:"node_id"`
	ReplicaNodeID      string                  `json:"replica_node_id"`
	Directory          string                  `json:"directory"`
	Epoch              int64                   `json:"epoch"`
	Revision           string                  `json:"revision"`
	Sequence           int64                   `json:"sequence"`
	Version            string                  `json:"version"`
	ParentVersion      string                  `json:"parent_version,omitempty"`
	BaseArchiveVersion string                  `json:"base_archive_version"`
	Entries            []replicaManifestEntry  `json:"entries"`
	Changes            []replicaManifestChange `json:"changes,omitempty"`
}

type replicaManifestEntry struct {
	Path            string `json:"path"`
	Type            string `json:"type"`
	Mode            uint32 `json:"mode"`
	ModTimeNS       int64  `json:"mod_time_ns"`
	Size            int64  `json:"size"`
	SHA256          string `json:"sha256,omitempty"`
	Storage         string `json:"storage"`
	SourcePath      string `json:"source_path,omitempty"`
	SourceMode      uint32 `json:"source_mode,omitempty"`
	SourceModTimeNS int64  `json:"source_mod_time_ns,omitempty"`
	FileIdentity    string `json:"file_identity,omitempty"`
	ChangeTimeNS    int64  `json:"change_time_ns,omitempty"`
}

type replicaManifestChange struct {
	Operation string `json:"operation"`
	Path      string `json:"path"`
	SHA256    string `json:"sha256,omitempty"`
	Size      int64  `json:"size,omitempty"`
}

func snapshotVersionV2(ownerID string, assignment repository.StorageOwnerAssignment, position repository.StorageOwnerRevision) string {
	data, _ := json.Marshal([]any{"warehouse-replica-v2", ownerID, assignment, position.Revision, position.Sequence})
	return snapshotHash(data)
}

func validateReplicaManifestPosition(secret, ownerID string, assignment repository.StorageOwnerAssignment,
	position repository.StorageOwnerRevision, manifest replicaManifest) error {
	if manifest.OwnerHash != ownerPseudonym(secret, ownerID) || manifest.NodeID != assignment.NodeID ||
		manifest.ReplicaNodeID != assignment.ReplicaNodeID || manifest.Directory != assignment.Directory ||
		manifest.Epoch != assignment.Epoch || manifest.Revision != position.Revision ||
		manifest.Sequence != position.Sequence || manifest.Version != snapshotVersionV2(ownerID, assignment, position) {
		return errors.New("replica manifest does not match the latest owner assignment and generation")
	}
	return nil
}

func (s *StorageReplica) buildSnapshotManifest(ctx context.Context, ownerID string, assignment repository.StorageOwnerAssignment,
	position repository.StorageOwnerRevision, base *replicaManifest) (replicaManifest, map[string]string, error) {
	version := snapshotVersionV2(ownerID, assignment, position)
	manifest := replicaManifest{
		Format: replicaManifestFormat, OwnerHash: s.ownerPseudonym(ownerID),
		NodeID: assignment.NodeID, ReplicaNodeID: assignment.ReplicaNodeID, Directory: assignment.Directory,
		Epoch: assignment.Epoch, Revision: position.Revision, Sequence: position.Sequence,
		Version: version, BaseArchiveVersion: version,
	}
	if base != nil {
		manifest.ParentVersion = base.Version
		manifest.BaseArchiveVersion = base.BaseArchiveVersion
	}

	previous := make(map[string]replicaManifestEntry)
	previousByDigest := make(map[string]replicaManifestEntry)
	if base != nil {
		if err := validateSnapshotManifest(*base); err != nil {
			return replicaManifest{}, nil, fmt.Errorf("invalid base replica manifest: %w", err)
		}
		for _, entry := range base.Entries {
			previous[entry.Path] = entry
			if entry.Type == "file" {
				if _, exists := previousByDigest[entry.SHA256]; !exists {
					previousByDigest[entry.SHA256] = entry
				}
			}
		}
	}

	root, err := os.OpenRoot(s.cfg.WebDAV.Directory)
	if err != nil {
		return replicaManifest{}, nil, err
	}
	defer root.Close()

	manifest.Entries = append(manifest.Entries,
		replicaManifestEntry{Path: "assets", Type: "dir", Mode: 0o700, Storage: "dir"},
		replicaManifestEntry{Path: "recycle", Type: "dir", Mode: 0o700, Storage: "dir"},
	)
	seen := map[string]bool{"assets": true, "recycle": true}
	addTree := func(source, destination string, skipRoot bool) error {
		info, statErr := root.Lstat(source)
		if skipRoot && errors.Is(statErr, fs.ErrNotExist) {
			return nil
		}
		if statErr != nil {
			return statErr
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
			if !fs.ValidPath(name) || strings.ContainsRune(name, '\\') || !(name == "assets" || strings.HasPrefix(name, "assets/") || name == "recycle" || strings.HasPrefix(name, "recycle/")) {
				return fmt.Errorf("invalid snapshot manifest path %q", name)
			}
			if seen[name] {
				return fmt.Errorf("duplicate snapshot manifest path %q", name)
			}
			seen[name] = true
			item := replicaManifestEntry{Path: name, Mode: uint32(info.Mode().Perm()), ModTimeNS: info.ModTime().UnixNano(), Storage: "dir"}
			if info.IsDir() {
				item.Type = "dir"
				manifest.Entries = append(manifest.Entries, item)
				return nil
			}
			item.Type, item.Size = "file", info.Size()
			item.FileIdentity, item.ChangeTimeNS = fileChangeIdentity(info)
			if old, ok := previous[name]; ok && old.Type == "file" && old.Size == item.Size && old.Mode == item.Mode &&
				old.ModTimeNS == item.ModTimeNS && old.FileIdentity != "" && old.FileIdentity == item.FileIdentity &&
				old.ChangeTimeNS != 0 && old.ChangeTimeNS == item.ChangeTimeNS && validSnapshotHash(old.SHA256) {
				item.SHA256 = old.SHA256
			} else {
				input, err := root.Open(file)
				if err != nil {
					return err
				}
				digest := sha256.New()
				_, copyErr := io.Copy(digest, replicationSourceReader{ctx: ctx, source: input})
				closeErr := input.Close()
				if err := errors.Join(copyErr, closeErr); err != nil {
					return err
				}
				item.SHA256 = hex.EncodeToString(digest.Sum(nil))
			}
			manifest.Entries = append(manifest.Entries, item)
			return nil
		})
	}
	if err := addTree(assignment.Directory, "assets", true); err != nil {
		return replicaManifest{}, nil, err
	}
	items, err := s.recycle.recycleRepo.GetByUserID(ctx, ownerID)
	if err != nil {
		return replicaManifest{}, nil, err
	}
	for _, item := range items {
		file, err := s.recycle.findRecyclePath(item)
		if err != nil {
			return replicaManifest{}, nil, fmt.Errorf("resolve recycle item %q: %w", item.Hash, err)
		}
		if filepath.Dir(file) != s.recycle.getRecycleDir() {
			return replicaManifest{}, nil, fmt.Errorf("invalid recycle path for item %q", item.Hash)
		}
		relative, err := filepath.Rel(s.cfg.WebDAV.Directory, file)
		if err != nil || filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return replicaManifest{}, nil, fmt.Errorf("invalid recycle path for item %q", item.Hash)
		}
		if err := addTree(filepath.ToSlash(relative), "recycle/"+filepath.Base(file), false); err != nil {
			return replicaManifest{}, nil, err
		}
	}

	sort.Slice(manifest.Entries, func(i, j int) bool { return manifest.Entries[i].Path < manifest.Entries[j].Path })
	payloads := make(map[string]string)
	baseByDigest := previousByDigest
	for i := range manifest.Entries {
		entry := &manifest.Entries[i]
		if entry.Type == "dir" {
			entry.Storage = "dir"
			continue
		}
		if base == nil {
			entry.Storage, entry.SourcePath = "base", entry.Path
			entry.SourceMode, entry.SourceModTimeNS = entry.Mode, entry.ModTimeNS
			continue
		}
		if old, ok := previous[entry.Path]; ok && old.Type == "file" && old.SHA256 == entry.SHA256 {
			entry.Storage, entry.SourcePath, entry.SourceMode, entry.SourceModTimeNS = old.Storage, old.SourcePath, old.SourceMode, old.SourceModTimeNS
			continue
		}
		if old, ok := baseByDigest[entry.SHA256]; ok {
			entry.Storage, entry.SourcePath, entry.SourceMode, entry.SourceModTimeNS = old.Storage, old.SourcePath, old.SourceMode, old.SourceModTimeNS
			continue
		}
		entry.Storage = "blob"
		entry.SourcePath = ""
		if _, ok := payloads[entry.SHA256]; !ok {
			payloads[entry.SHA256] = entry.Path
		}
	}
	if base != nil {
		manifest.Changes = diffReplicaManifest(base, &manifest)
	}
	if err := validateSnapshotManifest(manifest); err != nil {
		return replicaManifest{}, nil, err
	}
	return manifest, payloads, nil
}

func fileChangeIdentity(info os.FileInfo) (string, int64) {
	if info == nil || info.Sys() == nil {
		return "", 0
	}
	value := reflect.ValueOf(info.Sys())
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return "", 0
		}
		value = value.Elem()
	}
	if value.Kind() != reflect.Struct {
		return "", 0
	}
	dev, devOK := statUnsignedField(value, "Dev")
	ino, inoOK := statUnsignedField(value, "Ino")
	if !devOK || !inoOK || ino == 0 {
		return "", 0
	}
	identity := fmt.Sprintf("%x:%x", dev, ino)
	for _, name := range []string{"Ctim", "Ctimespec"} {
		field := value.FieldByName(name)
		if !field.IsValid() || field.Kind() != reflect.Struct {
			continue
		}
		sec, secOK := statIntegerField(field, "Sec", "Tv_sec")
		nsec, nsecOK := statIntegerField(field, "Nsec", "Tv_nsec")
		if secOK && nsecOK && nsec >= 0 && nsec < 1_000_000_000 {
			return identity, sec*1_000_000_000 + nsec
		}
	}
	return "", 0
}

func statUnsignedField(value reflect.Value, name string) (uint64, bool) {
	field := value.FieldByName(name)
	if !field.IsValid() {
		return 0, false
	}
	switch field.Kind() {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return field.Uint(), true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if field.Int() < 0 {
			return 0, false
		}
		return uint64(field.Int()), true
	default:
		return 0, false
	}
}

func statIntegerField(value reflect.Value, names ...string) (int64, bool) {
	for _, name := range names {
		field := value.FieldByName(name)
		if !field.IsValid() {
			continue
		}
		switch field.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return field.Int(), true
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return int64(field.Uint()), true
		}
	}
	return 0, false
}

func diffReplicaManifest(previous, current *replicaManifest) []replicaManifestChange {
	old := make(map[string]replicaManifestEntry, len(previous.Entries))
	for _, entry := range previous.Entries {
		old[entry.Path] = entry
	}
	changes := make([]replicaManifestChange, 0)
	for _, entry := range current.Entries {
		before, ok := old[entry.Path]
		operation := ""
		if !ok {
			operation = "create"
		} else if before.Type != entry.Type || before.Mode != entry.Mode || before.ModTimeNS != entry.ModTimeNS || before.Size != entry.Size || before.SHA256 != entry.SHA256 {
			operation = "update"
		}
		delete(old, entry.Path)
		if operation != "" {
			changes = append(changes, replicaManifestChange{Operation: operation, Path: entry.Path, SHA256: entry.SHA256, Size: entry.Size})
		}
	}
	for name := range old {
		changes = append(changes, replicaManifestChange{Operation: "delete", Path: name})
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes
}

func validateSnapshotManifest(manifest replicaManifest) error {
	if manifest.Format != replicaManifestFormat || !validSnapshotHash(manifest.OwnerHash) || !validSnapshotHash(manifest.Version) ||
		!validSnapshotHash(manifest.BaseArchiveVersion) || manifest.NodeID == "" || manifest.ReplicaNodeID == "" ||
		manifest.NodeID == manifest.ReplicaNodeID || manifest.Directory == "" || manifest.Epoch < 1 || manifest.Sequence < 0 {
		return errors.New("invalid snapshot manifest metadata")
	}
	if manifest.ParentVersion != "" && !validSnapshotHash(manifest.ParentVersion) {
		return errors.New("invalid snapshot manifest parent")
	}
	seen := make(map[string]bool, len(manifest.Entries))
	last := ""
	for _, entry := range manifest.Entries {
		if !fs.ValidPath(entry.Path) || strings.ContainsRune(entry.Path, '\\') ||
			!(entry.Path == "assets" || strings.HasPrefix(entry.Path, "assets/") || entry.Path == "recycle" || strings.HasPrefix(entry.Path, "recycle/")) ||
			seen[entry.Path] || entry.Path <= last || entry.Size < 0 || entry.Mode&^0o777 != 0 {
			return fmt.Errorf("invalid snapshot manifest entry %q", entry.Path)
		}
		seen[entry.Path] = true
		last = entry.Path
		if entry.Type == "dir" {
			if entry.Storage != "dir" || entry.SHA256 != "" || entry.Size != 0 || entry.SourcePath != "" {
				return fmt.Errorf("invalid snapshot manifest directory %q", entry.Path)
			}
			continue
		}
		if entry.Type != "file" || !validSnapshotHash(entry.SHA256) || len(entry.FileIdentity) > 128 {
			return fmt.Errorf("invalid snapshot manifest file %q", entry.Path)
		}
		switch entry.Storage {
		case "base":
			if !validManifestPath(entry.SourcePath) || entry.SourceMode&^0o777 != 0 {
				return fmt.Errorf("invalid base snapshot reference for %q", entry.Path)
			}
		case "blob":
			if entry.SourcePath != "" || entry.SourceMode != 0 || entry.SourceModTimeNS != 0 {
				return fmt.Errorf("invalid blob snapshot reference for %q", entry.Path)
			}
		default:
			return fmt.Errorf("invalid snapshot storage kind for %q", entry.Path)
		}
	}
	if !seen["assets"] || !seen["recycle"] {
		return errors.New("snapshot manifest is missing a root directory")
	}
	lastChange := ""
	for _, change := range manifest.Changes {
		if !validManifestPath(change.Path) || change.Path <= lastChange || change.Size < 0 {
			return fmt.Errorf("invalid snapshot manifest change %q", change.Path)
		}
		lastChange = change.Path
		switch change.Operation {
		case "create", "update":
			if change.SHA256 != "" && !validSnapshotHash(change.SHA256) {
				return fmt.Errorf("invalid snapshot manifest change digest for %q", change.Path)
			}
		case "delete":
			if change.SHA256 != "" || change.Size != 0 {
				return fmt.Errorf("invalid snapshot manifest delete change for %q", change.Path)
			}
		default:
			return fmt.Errorf("invalid snapshot manifest change operation for %q", change.Path)
		}
	}
	return nil
}

func validManifestPath(value string) bool {
	return fs.ValidPath(value) && !strings.ContainsRune(value, '\\') &&
		(value == "assets" || strings.HasPrefix(value, "assets/") || value == "recycle" || strings.HasPrefix(value, "recycle/"))
}

func marshalSnapshotManifest(manifest replicaManifest) ([]byte, string, error) {
	data, err := json.Marshal(manifest)
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxReplicaManifestBytes {
		return nil, "", fmt.Errorf("snapshot manifest exceeds %d bytes", maxReplicaManifestBytes)
	}
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:]), nil
}

func writeSnapshotManifest(directory string, manifest replicaManifest) error {
	data, checksum, err := marshalSnapshotManifest(manifest)
	if err != nil {
		return err
	}
	if err := atomicfile.WriteAll(filepath.Join(directory, manifest.Version+".manifest.json"), strings.NewReader(string(data)), 0o600); err != nil {
		return err
	}
	return atomicfile.WriteAll(filepath.Join(directory, manifest.Version+".manifest.sha256"), strings.NewReader(checksum+"\n"), 0o600)
}

func readSnapshotManifest(directory, version string) (replicaManifest, error) {
	var manifest replicaManifest
	if !validSnapshotHash(version) {
		return manifest, errors.New("invalid snapshot manifest version")
	}
	manifestFile := filepath.Join(directory, version+".manifest.json")
	info, err := os.Lstat(manifestFile)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > maxReplicaManifestBytes {
		return manifest, errors.New("snapshot manifest file is missing or unsafe")
	}
	data, err := os.ReadFile(manifestFile)
	if err != nil {
		return manifest, err
	}
	checksumFile := filepath.Join(directory, version+".manifest.sha256")
	info, err = os.Lstat(checksumFile)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 128 {
		return manifest, errors.New("snapshot manifest checksum file is missing or unsafe")
	}
	checksum, err := os.ReadFile(checksumFile)
	if err != nil || strings.TrimSpace(string(checksum)) != hashBytes(data) {
		return manifest, errors.New("snapshot manifest checksum mismatch")
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return manifest, fmt.Errorf("decode snapshot manifest: %w", err)
	}
	if manifest.Version != version {
		return manifest, errors.New("snapshot manifest version mismatch")
	}
	if err := validateSnapshotManifest(manifest); err != nil {
		return manifest, err
	}
	return manifest, nil
}

func hashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeOutgoingManifest(root, ownerHash string, manifest replicaManifest, baseVersion string) error {
	directory := filepath.Join(root, "outgoing", ownerHash)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return errors.New("unsafe outgoing manifest directory")
	}
	data, _, err := marshalSnapshotManifest(manifest)
	if err != nil {
		return err
	}
	if err := atomicfile.WriteAll(filepath.Join(directory, manifest.Version+".json"), strings.NewReader(string(data)), 0o600); err != nil {
		return err
	}
	keep := map[string]bool{manifest.Version + ".json": true}
	if validSnapshotHash(baseVersion) {
		keep[baseVersion+".json"] = true
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || keep[entry.Name()] {
			continue
		}
		if strings.HasSuffix(entry.Name(), ".json") {
			if err := os.Remove(filepath.Join(directory, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func readOutgoingManifest(root, ownerHash, version string) (*replicaManifest, error) {
	if !validSnapshotHash(version) {
		return nil, errors.New("invalid outgoing manifest version")
	}
	file := filepath.Join(root, "outgoing", ownerHash, version+".json")
	info, err := os.Lstat(filepath.Dir(file))
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, os.ErrNotExist
	}
	info, err = os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, os.ErrNotExist
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	if len(data) > maxReplicaManifestBytes {
		return nil, errors.New("outgoing manifest exceeds size limit")
	}
	var manifest replicaManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, err
	}
	if err := validateSnapshotManifest(manifest); err != nil {
		return nil, err
	}
	if manifest.Version != version {
		return nil, errors.New("outgoing manifest version mismatch")
	}
	return &manifest, nil
}

func manifestBlobPath(directory, digest string) string {
	return filepath.Join(directory, "blobs", digest)
}

func replicaManifestCurrent(directory string) (replicaManifest, string) {
	data, err := os.ReadFile(filepath.Join(directory, "current.v2"))
	if err != nil {
		return replicaManifest{}, ""
	}
	version := strings.TrimSpace(string(data))
	manifest, err := readSnapshotManifest(directory, version)
	if err != nil {
		return replicaManifest{}, ""
	}
	return manifest, version
}

func removeReplicaManifestPointer(directory string) error {
	err := os.Remove(filepath.Join(directory, "current.v2"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
