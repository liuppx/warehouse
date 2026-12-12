package service

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yeying-community/warehouse/internal/infrastructure/atomicfile"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
	"github.com/yeying-community/warehouse/internal/interface/http/middleware"
	"go.uber.org/zap"
)

const (
	StorageReplicaPath   = "/api/v1/internal/cluster/replica/"
	snapshotDigestHeader = "X-Warehouse-Snapshot-SHA256"
)

type StorageReplica struct {
	cfg       *config.Config
	owners    *repository.PostgresStorageOwnerRepository
	nodes     repository.ClusterNodeRepository
	recycle   *RecycleService
	directory *os.File
	client    *http.Client
	logger    *zap.Logger
}

func OpenStorageReplica(cfg *config.Config, owners *repository.PostgresStorageOwnerRepository, nodes repository.ClusterNodeRepository, recycle *RecycleService, logger *zap.Logger) (*StorageReplica, error) {
	directory, err := openReplicationDirectory(cfg.Node.ReplicaDirectory, cfg.WebDAV.Directory, cfg.Node.ID)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &StorageReplica{
		cfg: cfg, owners: owners, nodes: nodes, recycle: recycle, directory: directory, logger: logger,
		client: &http.Client{
			Transport:     transport,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (s *StorageReplica) Close() error {
	s.client.CloseIdleConnections()
	return s.directory.Close()
}

func (s *StorageReplica) Handler() http.Handler {
	auth := middleware.NewInternalAuthMiddleware(config.ReplicationConfig{
		Enabled:          true,
		SharedSecret:     s.cfg.Node.ForwardingSecret,
		AllowedClockSkew: 30 * time.Second,
	}, s.logger)
	return auth.Handle(http.HandlerFunc(s.serveSnapshot))
}

func (s *StorageReplica) serveSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	ownerID, err := base64.RawURLEncoding.Strict().DecodeString(strings.TrimPrefix(r.URL.Path, StorageReplicaPath))
	if err != nil || len(ownerID) == 0 || len(ownerID) > 200 {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.Node.ReplicaTimeout)
	defer cancel()
	checkCtx, cancelCheck := context.WithTimeout(ctx, 3*time.Second)
	defer cancelCheck()
	assignment, err := s.owners.Find(checkCtx, string(ownerID))
	if err != nil {
		if errors.Is(err, repository.ErrStorageOwnerUnavailable) {
			http.NotFound(w, r)
		} else {
			http.Error(w, "Owner lookup unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	peer := r.Header.Get(middleware.InternalNodeIDHeader)
	if assignment.NodeID != s.cfg.Node.ID || assignment.ReplicaNodeID != peer {
		http.Error(w, "Replica assignment mismatch", http.StatusForbidden)
		return
	}
	node, err := s.nodes.Get(checkCtx, peer)
	if err != nil || node == nil || node.Role != "cluster" {
		http.Error(w, "Replica node unavailable", http.StatusServiceUnavailable)
		return
	}
	revision, err := s.snapshotRevision(checkCtx, string(ownerID), assignment)
	if err != nil {
		http.Error(w, "Owner busy", http.StatusServiceUnavailable)
		return
	}
	cancelCheck()
	tag := "\"" + snapshotVersion(string(ownerID), assignment, revision) + "\""
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("ETag", tag)
	if r.Header.Get("If-None-Match") == tag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(s.cfg.Node.ReplicaTimeout)); err != nil &&
		!errors.Is(err, http.ErrNotSupported) {
		http.Error(w, "Snapshot stream unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("Trailer", snapshotDigestHeader)
	digest := sha256.New()
	if err := s.writeSnapshot(ctx, io.MultiWriter(w, digest), string(ownerID), assignment.Directory); err != nil {
		s.logger.Warn("owner snapshot generation failed", zap.String("owner_id", string(ownerID)), zap.Error(err))
		// A missing trailer makes the receiver discard the entire transfer.
		return
	}
	// Snapshot streaming can take a long time for large owners. Keep the
	// owner write lock only around the initial and final revision checks so
	// ordinary uploads are not blocked for the duration of the transfer.
	checkCtx, cancelCheck = context.WithTimeout(ctx, 3*time.Second)
	defer cancelCheck()
	currentRevision, err := s.snapshotRevision(checkCtx, string(ownerID), assignment)
	if err != nil {
		s.logger.Info("owner snapshot discarded because storage is busy",
			zap.String("owner_id", string(ownerID)), zap.Error(err))
		return
	}
	if currentRevision != revision {
		s.logger.Info("owner snapshot discarded because storage changed during transfer",
			zap.String("owner_id", string(ownerID)))
		return
	}
	w.Header().Set(snapshotDigestHeader, hex.EncodeToString(digest.Sum(nil)))
}

func (s *StorageReplica) snapshotRevision(ctx context.Context, ownerID string, assignment repository.StorageOwnerAssignment) (string, error) {
	release, err := s.owners.PinSnapshot(ctx, ownerID, assignment)
	if err != nil {
		return "", err
	}
	defer release()
	return s.owners.ReplicaRevision(ctx, ownerID)
}

func (s *StorageReplica) Run(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.Node.ReplicaInterval)
	defer ticker.Stop()
	for {
		s.syncReplicas(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *StorageReplica) syncReplicas(ctx context.Context) {
	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	assignments, err := s.owners.ListReplicaAssignments(lookupCtx, s.cfg.Node.ID)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Warn("list storage replica assignments failed", zap.Error(err))
		}
		return
	}
	for _, assignment := range assignments {
		if ctx.Err() != nil {
			return
		}
		err := s.pullSnapshot(ctx, assignment)
		if err != nil && ctx.Err() == nil {
			s.logger.Warn("owner replica sync failed", zap.String("owner_id", assignment.OwnerID), zap.Error(err))
		}
	}
}

func (s *StorageReplica) pullSnapshot(ctx context.Context, assignment repository.StorageReplicaAssignment) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Node.ReplicaTimeout)
	defer cancel()
	lookupCtx, cancelLookup := context.WithTimeout(ctx, 3*time.Second)
	node, err := s.nodes.Get(lookupCtx, assignment.NodeID)
	cancelLookup()
	if err != nil {
		return err
	}
	if node == nil || node.Role != "cluster" || !node.Healthy(time.Now(), defaultClusterNodeStaleness) {
		return ErrReplicationPeerUnavailable
	}
	if err := config.ValidateClusterNodeURL(node.AdvertiseURL); err != nil {
		return err
	}
	directory := filepath.Join(s.directory.Name(), snapshotHash([]byte(assignment.OwnerID)))
	if err := os.Mkdir(directory, 0o700); err == nil {
		if err := atomicfile.SyncParent(s.directory.Name()); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("invalid owner snapshot directory %q", directory)
	}
	current := currentSnapshot(directory)
	if err := cleanupSnapshots(directory, current); err != nil {
		return err
	}
	path := StorageReplicaPath + base64.RawURLEncoding.EncodeToString([]byte(assignment.OwnerID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(node.AdvertiseURL, "/")+path, nil)
	if err != nil {
		return err
	}
	timestamp := time.Now().UTC().Format(time.RFC3339)
	req.Header.Set(middleware.InternalNodeIDHeader, s.cfg.Node.ID)
	req.Header.Set(middleware.InternalTimestampHeader, timestamp)
	req.Header.Set(middleware.InternalSignatureHeader, middleware.SignInternalRequest(req.Method, path, s.cfg.Node.ID, timestamp, "", s.cfg.Node.ForwardingSecret))
	// Archives created before checksum persistence are refreshed once.
	if current != "" && readSnapshotChecksum(directory, current) != "" {
		req.Header.Set("If-None-Match", "\""+current+"\"")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified && current != "" {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("snapshot HTTP status %d", resp.StatusCode)
	}
	etag := resp.Header.Get("ETag")
	version := strings.Trim(etag, "\"")
	if etag != "\""+version+"\"" || !validSnapshotHash(version) {
		return fmt.Errorf("invalid snapshot ETag")
	}
	if err := s.receiveSnapshot(ctx, resp, assignment, directory, version); err != nil {
		return err
	}
	s.logger.Info("owner replica snapshot published", zap.String("owner_id", assignment.OwnerID),
		zap.Int64("epoch", assignment.Epoch), zap.String("version", version))
	return cleanupSnapshots(directory, version)
}

func (s *StorageReplica) receiveSnapshot(ctx context.Context, resp *http.Response, assignment repository.StorageReplicaAssignment, directory, version string) error {
	target, err := atomicfile.Open(filepath.Join(directory, version+".tar"), 0o600)
	if err != nil {
		return err
	}
	defer target.Abort()
	digest := sha256.New()
	if _, err := io.Copy(io.MultiWriter(target, digest), resp.Body); err != nil {
		return err
	}
	checksum := hex.EncodeToString(digest.Sum(nil))
	if checksum != resp.Trailer.Get(snapshotDigestHeader) {
		return fmt.Errorf("snapshot checksum missing or invalid")
	}
	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// Publish while briefly excluding owner writes. This closes the race where
	// a write could start after the revision read but before current is moved.
	release, err := s.owners.PinSnapshot(checkCtx, assignment.OwnerID, assignment.StorageOwnerAssignment)
	if err != nil {
		return err
	}
	defer release()
	revision, err := s.owners.ReplicaRevision(checkCtx, assignment.OwnerID)
	if err != nil {
		return err
	}
	if snapshotVersion(assignment.OwnerID, assignment.StorageOwnerAssignment, revision) != version {
		return fmt.Errorf("owner revision changed during snapshot transfer")
	}
	if err := target.Close(); err != nil {
		return err
	}
	if err := atomicfile.WriteAll(filepath.Join(directory, version+".sha256"), strings.NewReader(checksum+"\n"), 0o600); err != nil {
		return err
	}
	return atomicfile.WriteAll(filepath.Join(directory, "current"), strings.NewReader(version+"\n"), 0o600)
}

func readSnapshotChecksum(dir, version string) string {
	data, err := os.ReadFile(filepath.Join(dir, version+".sha256"))
	checksum := strings.TrimSpace(string(data))
	if err != nil || !validSnapshotHash(checksum) {
		return ""
	}
	return checksum
}

func snapshotVersion(ownerID string, assignment repository.StorageOwnerAssignment, revision string) string {
	// Bind the revision to the source, target, directory and epoch.
	data, _ := json.Marshal([]any{ownerID, assignment, revision})
	return snapshotHash(data)
}

func snapshotHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validSnapshotHash(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size && value == strings.ToLower(value)
}

func currentSnapshot(dir string) string {
	pointer, err := os.ReadFile(filepath.Join(dir, "current"))
	if err != nil {
		return ""
	}
	version := strings.TrimSpace(string(pointer))
	if !validSnapshotHash(version) {
		return ""
	}
	info, err := os.Lstat(filepath.Join(dir, version+".tar"))
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return version
}

func cleanupSnapshots(dir, current string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		version := strings.TrimSuffix(strings.TrimSuffix(name, ".sha256"), ".tar")
		obsolete := current != "" && version != name && version != current && validSnapshotHash(version)
		if obsolete || strings.HasPrefix(name, "._upload-") {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				return err
			}
		}
	}
	return nil
}
