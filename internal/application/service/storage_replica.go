package service

import (
	"archive/tar"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/yeying-community/warehouse/internal/domain/cluster"
	"github.com/yeying-community/warehouse/internal/infrastructure/atomicfile"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
	"github.com/yeying-community/warehouse/internal/interface/http/middleware"
	"go.uber.org/zap"
)

const (
	StorageReplicaPath   = "/api/v1/internal/cluster/replica/"
	storageReplicaV2Path = StorageReplicaPath + "v2/"
	snapshotDigestHeader = "X-Warehouse-Snapshot-SHA256"
	replicaModeHeader    = "X-Warehouse-Replica-Mode"
)

type StorageReplica struct {
	signals   ReplicaSignals
	outgoing  chan replicaHint
	cfg       *config.Config
	owners    storageReplicaOwnerRepository
	nodes     repository.ClusterNodeRepository
	recycle   *RecycleService
	directory *os.File
	client    *http.Client
	logger    *zap.Logger
}

type storageReplicaOwnerRepository interface {
	Find(context.Context, string) (repository.StorageOwnerAssignment, error)
	ListReplicaAssignments(context.Context, string, ...string) ([]repository.StorageReplicaAssignment, error)
	ReplicaPosition(context.Context, string) (repository.StorageOwnerRevision, error)
	ReplicaRevision(context.Context, string) (string, error)
	PinSnapshot(context.Context, string, repository.StorageOwnerAssignment) (func(), error)
}

type replicaCountingReadCloser struct {
	io.ReadCloser
	bytes int64
}

type replicaCountingWriter struct {
	writer io.Writer
	bytes  int64
}

func (w *replicaCountingWriter) Write(buf []byte) (int, error) {
	n, err := w.writer.Write(buf)
	w.bytes += int64(n)
	return n, err
}

func (r *replicaCountingReadCloser) Read(buf []byte) (int, error) {
	n, err := r.ReadCloser.Read(buf)
	r.bytes += int64(n)
	return n, err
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
	auth := middleware.NewInternalAuthMiddleware(s.cfg.Node.ForwardingSecret, 30*time.Second, s.logger)
	return auth.Handle(http.HandlerFunc(s.serveSnapshot))
}

func (s *StorageReplica) serveSnapshot(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(strings.TrimPrefix(r.URL.Path, StorageReplicaPath), "v2/") {
		s.serveSnapshotV2(w, r)
		return
	}
	s.serveLegacySnapshot(w, r)
}

func (s *StorageReplica) serveLegacySnapshot(w http.ResponseWriter, r *http.Request) {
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
		s.logger.Debug("owner replica generation is current",
			zap.String("owner_hash", s.ownerLogPseudonym(string(ownerID))),
			zap.String("source_node", assignment.NodeID), zap.String("target_node", peer),
			zap.Int64("base_sequence", -1), zap.Int64("sequence", -1), zap.Int64("bytes", 0),
			zap.Duration("duration", 0), zap.String("mode", "legacy_not_modified"), zap.String("result", "not_modified"))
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
	started := time.Now()
	counter := &replicaCountingWriter{writer: io.MultiWriter(w, digest)}
	if err := s.writeSnapshot(ctx, counter, string(ownerID), assignment.Directory); err != nil {
		s.logger.Warn("owner snapshot generation failed", zap.String("owner_hash", s.ownerLogPseudonym(string(ownerID))),
			zap.String("source_node", assignment.NodeID), zap.String("target_node", peer),
			zap.Int64("base_sequence", -1), zap.Int64("sequence", -1), zap.Int64("bytes", counter.bytes),
			zap.Duration("duration", time.Since(started)), zap.String("mode", "legacy_full"), zap.String("result", "retry"), zap.Error(err))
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
			zap.String("owner_hash", s.ownerLogPseudonym(string(ownerID))),
			zap.String("source_node", assignment.NodeID), zap.String("target_node", peer),
			zap.Int64("base_sequence", -1), zap.Int64("sequence", -1), zap.Int64("bytes", counter.bytes),
			zap.Duration("duration", time.Since(started)), zap.String("mode", "legacy_full"),
			zap.String("result", "discarded"), zap.Error(err))
		return
	}
	if currentRevision != revision {
		s.logger.Info("owner snapshot discarded because storage changed during transfer",
			zap.String("owner_hash", s.ownerLogPseudonym(string(ownerID))),
			zap.String("source_node", assignment.NodeID), zap.String("target_node", peer),
			zap.Int64("base_sequence", -1), zap.Int64("sequence", -1), zap.Int64("bytes", counter.bytes),
			zap.Duration("duration", time.Since(started)), zap.String("mode", "legacy_full"),
			zap.String("result", "discarded"))
		return
	}
	s.logger.Info("owner replica generation streamed", zap.String("owner_hash", s.ownerLogPseudonym(string(ownerID))),
		zap.String("source_node", assignment.NodeID), zap.String("target_node", peer),
		zap.Int64("base_sequence", -1), zap.Int64("sequence", -1), zap.Int64("bytes", counter.bytes),
		zap.Duration("duration", time.Since(started)), zap.String("mode", "legacy_full"), zap.String("result", "streamed"))
	w.Header().Set(snapshotDigestHeader, hex.EncodeToString(digest.Sum(nil)))
}

func (s *StorageReplica) serveSnapshotV2(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, storageReplicaV2Path), "/")
	if len(parts) < 1 || len(parts) > 2 {
		http.NotFound(w, r)
		return
	}
	ownerID, err := base64.RawURLEncoding.Strict().DecodeString(parts[0])
	if err != nil || len(ownerID) == 0 || len(ownerID) > 200 {
		http.NotFound(w, r)
		return
	}
	baseVersion := ""
	if len(parts) == 2 {
		baseVersion = parts[1]
		if !validSnapshotHash(baseVersion) {
			http.NotFound(w, r)
			return
		}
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
	position, err := s.snapshotPosition(checkCtx, string(ownerID), assignment)
	if err != nil {
		http.Error(w, "Owner revision unavailable", http.StatusServiceUnavailable)
		return
	}
	version := snapshotVersionV2(string(ownerID), assignment, position)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("ETag", "\""+version+"\"")
	if baseVersion == version {
		s.logger.Debug("owner replica generation is current",
			zap.String("owner_hash", s.ownerLogPseudonym(string(ownerID))),
			zap.String("source_node", assignment.NodeID), zap.String("target_node", peer),
			zap.Int64("base_sequence", position.Sequence), zap.Int64("sequence", position.Sequence),
			zap.Int64("bytes", 0), zap.Duration("duration", 0), zap.String("mode", "not_modified"),
			zap.String("result", "not_modified"))
		w.WriteHeader(http.StatusNotModified)
		return
	}
	cancelCheck()
	var base *replicaManifest
	if baseVersion != "" {
		base, err = readOutgoingManifest(s.directory.Name(), snapshotHash(ownerID), baseVersion)
		if err != nil || base.OwnerHash != s.ownerPseudonym(string(ownerID)) || base.NodeID != assignment.NodeID ||
			base.ReplicaNodeID != assignment.ReplicaNodeID || base.Directory != assignment.Directory || base.Epoch != assignment.Epoch {
			base = nil
		}
	}
	mode := "full"
	var manifest replicaManifest
	var payloads map[string]string
	if base != nil {
		manifest, payloads, err = s.buildSnapshotManifest(ctx, string(ownerID), assignment, position, base)
		if err != nil {
			http.Error(w, "Snapshot manifest unavailable", http.StatusServiceUnavailable)
			return
		}
		if manifest.BaseArchiveVersion == base.BaseArchiveVersion {
			mode = "delta"
		}
	}
	w.Header().Set(replicaModeHeader, mode)
	if mode == "full" {
		w.Header().Set("Content-Type", "application/x-tar")
	} else {
		w.Header().Set("Content-Type", "application/vnd.warehouse.replica-delta+tar")
	}
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(s.cfg.Node.ReplicaTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		http.Error(w, "Snapshot stream unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Trailer", snapshotDigestHeader)
	digest := sha256.New()
	started := time.Now()
	counter := &replicaCountingWriter{writer: io.MultiWriter(w, digest)}
	var writeErr error
	if mode == "full" {
		manifest, writeErr = s.writeSnapshotWithManifest(ctx, counter, string(ownerID), assignment, position)
	} else {
		writeErr = s.writeSnapshotDelta(ctx, counter, assignment, manifest, payloads)
	}
	if writeErr != nil {
		s.logger.Warn("owner replica generation failed", zap.String("owner_hash", s.ownerLogPseudonym(string(ownerID))),
			zap.String("source_node", assignment.NodeID), zap.String("target_node", peer),
			zap.Int64("base_sequence", baseSequence(base)), zap.Int64("sequence", position.Sequence),
			zap.Int64("bytes", counter.bytes), zap.Duration("duration", time.Since(started)), zap.String("mode", mode),
			zap.String("result", "retry"), zap.Error(writeErr))
		return
	}
	checkCtx, cancelCheck = context.WithTimeout(ctx, 3*time.Second)
	defer cancelCheck()
	current, err := s.snapshotPosition(checkCtx, string(ownerID), assignment)
	if err != nil || current != position {
		s.logger.Info("owner replica generation discarded because storage changed",
			zap.String("owner_hash", s.ownerLogPseudonym(string(ownerID))),
			zap.String("source_node", assignment.NodeID), zap.String("target_node", peer),
			zap.Int64("base_sequence", baseSequence(base)), zap.Int64("sequence", position.Sequence),
			zap.Int64("bytes", counter.bytes), zap.Duration("duration", time.Since(started)),
			zap.String("mode", mode), zap.String("result", "discarded"))
		return
	}
	manifestBaseVersion := ""
	if mode == "delta" {
		manifestBaseVersion = base.Version
	}
	if err := writeOutgoingManifest(s.directory.Name(), snapshotHash(ownerID), manifest, manifestBaseVersion); err != nil {
		s.logger.Warn("owner replica manifest cache failed", zap.String("owner_hash", s.ownerLogPseudonym(string(ownerID))),
			zap.String("source_node", assignment.NodeID), zap.String("target_node", peer),
			zap.Int64("base_sequence", baseSequence(base)), zap.Int64("sequence", position.Sequence),
			zap.Int64("bytes", counter.bytes), zap.Duration("duration", time.Since(started)),
			zap.String("mode", mode), zap.String("result", "retry"), zap.Error(err))
		return
	}
	s.logger.Info("owner replica generation streamed", zap.String("owner_hash", s.ownerLogPseudonym(string(ownerID))),
		zap.String("source_node", assignment.NodeID), zap.String("target_node", peer),
		zap.Int64("base_sequence", baseSequence(base)), zap.Int64("sequence", position.Sequence),
		zap.Int64("bytes", counter.bytes), zap.Duration("duration", time.Since(started)),
		zap.String("mode", mode), zap.String("result", "streamed"))
	w.Header().Set(snapshotDigestHeader, hex.EncodeToString(digest.Sum(nil)))
}

func baseSequence(manifest *replicaManifest) int64 {
	if manifest == nil {
		return 0
	}
	return manifest.Sequence
}

func (s *StorageReplica) snapshotPosition(ctx context.Context, ownerID string, assignment repository.StorageOwnerAssignment) (repository.StorageOwnerRevision, error) {
	release, err := s.owners.PinSnapshot(ctx, ownerID, assignment)
	if err != nil {
		return repository.StorageOwnerRevision{}, err
	}
	defer release()
	return s.owners.ReplicaPosition(ctx, ownerID)
}

func (s *StorageReplica) writeSnapshotDelta(ctx context.Context, out io.Writer, assignment repository.StorageOwnerAssignment,
	manifest replicaManifest, payloads map[string]string) error {
	archive := tar.NewWriter(out)
	data, _, err := marshalSnapshotManifest(manifest)
	if err != nil {
		return err
	}
	if err := archive.WriteHeader(&tar.Header{Name: "__warehouse_replica__/manifest.json", Mode: 0o600, Typeflag: tar.TypeReg, Size: int64(len(data))}); err != nil {
		return err
	}
	if _, err := archive.Write(data); err != nil {
		return err
	}
	hashes := make([]string, 0, len(payloads))
	for digest := range payloads {
		hashes = append(hashes, digest)
	}
	sort.Strings(hashes)
	root, err := os.OpenRoot(s.cfg.WebDAV.Directory)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, digest := range hashes {
		if err := ctx.Err(); err != nil {
			return err
		}
		logical := payloads[digest]
		var source string
		switch {
		case strings.HasPrefix(logical, "assets/"):
			source = filepath.ToSlash(filepath.Join(assignment.Directory, filepath.FromSlash(strings.TrimPrefix(logical, "assets/"))))
		case strings.HasPrefix(logical, "recycle/"):
			source = ".recycle/" + strings.TrimPrefix(logical, "recycle/")
		default:
			return fmt.Errorf("invalid replica payload path %q", logical)
		}
		input, err := root.Open(source)
		if err != nil {
			return err
		}
		info, err := input.Stat()
		if err != nil || !info.Mode().IsRegular() {
			_ = input.Close()
			return fmt.Errorf("invalid replica payload %q", logical)
		}
		if err := archive.WriteHeader(&tar.Header{Name: "__warehouse_replica__/blobs/" + digest, Mode: 0o600, Typeflag: tar.TypeReg, Size: info.Size()}); err != nil {
			_ = input.Close()
			return err
		}
		sum := sha256.New()
		_, copyErr := io.Copy(archive, io.TeeReader(replicationSourceReader{ctx: ctx, source: input}, sum))
		closeErr := input.Close()
		if err := errors.Join(copyErr, closeErr); err != nil {
			return err
		}
		if hex.EncodeToString(sum.Sum(nil)) != digest {
			return fmt.Errorf("replica payload changed while generating %q", logical)
		}
	}
	return archive.Close()
}

func (s *StorageReplica) snapshotRevision(ctx context.Context, ownerID string, assignment repository.StorageOwnerAssignment) (string, error) {
	release, err := s.owners.PinSnapshot(ctx, ownerID, assignment)
	if err != nil {
		return "", err
	}
	defer release()
	return s.owners.ReplicaRevision(ctx, ownerID)
}

type replicaSourceRetry struct {
	next  time.Time
	delay time.Duration
}

var errDeltaDeferred = errors.New("delta deferred until next sync")

func (s *StorageReplica) syncReplicas(ctx context.Context, retries map[string]replicaSourceRetry, round time.Time, ownerIDs ...string) []repository.StorageReplicaAssignment {
	startedRound := time.Now()
	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	assignments, err := s.owners.ListReplicaAssignments(lookupCtx, s.cfg.Node.ID, ownerIDs...)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Warn("list storage replica assignments failed", zap.Error(err))
		}
		return nil
	}
	full := len(ownerIDs) == 0
	var current, attempts, skipped, failed, deferred int
	remaining := make(map[string]int)
	for _, a := range assignments {
		remaining[a.NodeID]++
	}
	if full {
		for id := range retries {
			if remaining[id] == 0 {
				delete(retries, id)
			}
		}
	}
	for _, assignment := range assignments {
		if ctx.Err() != nil {
			return nil
		}
		source := assignment.NodeID
		if s.replicaCurrent(assignment) {
			current++
			remaining[source]--
			continue
		}
		retry, paused := retries[source]
		if paused && round.Before(retry.next) {
			skipped++
			continue
		}
		attempts++
		started := time.Now()
		var err error
		if paused {
			err = s.probeReplicaSource(ctx, source)
		}
		if err == nil {
			err = s.pullSnapshot(ctx, assignment)
		}
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, ErrReplicationPeerUnavailable) {
			failed++
			delay := min(s.cfg.Node.ReplicaInterval, time.Minute)
			if paused {
				delay = min(2*retry.delay, time.Minute)
			}
			retries[source] = replicaSourceRetry{next: round.Add(delay), delay: delay}
			s.logger.Warn("replica source unavailable", zap.String("source_node", source),
				zap.String("target_node", s.cfg.Node.ID), zap.Int("deferred_owners", remaining[source]),
				zap.Duration("retry_after", delay), zap.String("result", "backoff"), zap.Error(err))
			continue
		}
		if paused {
			delete(retries, source)
			s.logger.Info("replica source ready", zap.String("source_node", source),
				zap.String("target_node", s.cfg.Node.ID), zap.Int("pending_owners", remaining[source]))
		}
		remaining[source]--
		if errors.Is(err, errDeltaDeferred) {
			deferred++
			continue
		}
		if err != nil {
			failed++
			directory := filepath.Join(s.directory.Name(), snapshotHash([]byte(assignment.OwnerID)))
			base, _ := replicaManifestCurrent(directory)
			position, positionErr := s.owners.ReplicaPosition(ctx, assignment.OwnerID)
			targetSequence := int64(-1)
			if positionErr == nil {
				targetSequence = position.Sequence
			}
			s.logger.Warn("owner replica sync retry scheduled", zap.String("owner_hash", s.ownerLogPseudonym(assignment.OwnerID)),
				zap.String("source_node", assignment.NodeID), zap.String("target_node", s.cfg.Node.ID),
				zap.Int64("base_sequence", base.Sequence), zap.Int64("sequence", targetSequence),
				zap.Int64("bytes", 0), zap.Duration("duration", time.Since(started)),
				zap.String("mode", "unknown"), zap.String("result", "retry"), zap.Error(err))
		}
	}
	if full {
		s.logger.Info("replica reconciliation", zap.String("target_node", s.cfg.Node.ID),
			zap.Int("assigned", len(assignments)), zap.Int("current", current), zap.Int("attempted", attempts),
			zap.Int("backoff_skipped", skipped), zap.Int("deferred", deferred), zap.Int("failed", failed),
			zap.Duration("duration", time.Since(startedRound)))
	}
	return assignments
}

func (s *StorageReplica) replicaSource(ctx context.Context, id string) (*cluster.Node, error) {
	lookupCtx, cancelLookup := context.WithTimeout(ctx, 3*time.Second)
	node, err := s.nodes.Get(lookupCtx, id)
	cancelLookup()
	if errors.Is(err, cluster.ErrNodeNotFound) {
		return nil, ErrReplicationPeerUnavailable
	}
	if err != nil {
		return nil, err
	}
	if node == nil || node.Role != "cluster" || !node.Healthy(time.Now(), defaultClusterNodeStaleness) {
		return nil, ErrReplicationPeerUnavailable
	}
	if err := config.ValidateClusterNodeURL(node.AdvertiseURL); err != nil {
		return nil, err
	}
	return node, nil
}

// A fresh heartbeat alone can outlive the source process during a restart.
func (s *StorageReplica) probeReplicaSource(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	node, err := s.replicaSource(ctx, id)
	if err != nil {
		return fmt.Errorf("%w: probe lookup failed", ErrReplicationPeerUnavailable)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(node.AdvertiseURL, "/")+"/api/v1/public/health/readiness", nil)
	if err != nil {
		return ErrReplicationPeerUnavailable
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: probe failed", ErrReplicationPeerUnavailable)
	}
	defer resp.Body.Close()
	var result struct{ Status string }
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&result) != nil || result.Status != "ready" {
		return fmt.Errorf("%w: readiness HTTP %d", ErrReplicationPeerUnavailable, resp.StatusCode)
	}
	return nil
}

func (s *StorageReplica) pullSnapshot(ctx context.Context, assignment repository.StorageReplicaAssignment) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Node.ReplicaTimeout)
	defer cancel()
	requestStarted := time.Now()
	node, err := s.replicaSource(ctx, assignment.NodeID)
	if err != nil {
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
	base, baseVersion := replicaManifestCurrent(directory)
	if baseVersion != "" && (base.BaseArchiveVersion == "" || current != base.BaseArchiveVersion) {
		if err := removeReplicaManifestPointer(directory); err != nil {
			return err
		}
		base, baseVersion = replicaManifest{}, ""
	}
	// An invalid local manifest must not turn into a 304 just because its
	// pointer still names the version advertised by the source.
	basePosition := repository.StorageOwnerRevision{Revision: base.Revision, Sequence: base.Sequence}
	if baseVersion != "" && (!validReplicaBaseline(directory, base.BaseArchiveVersion) ||
		validateReplicaManifestPosition(s.cfg.Node.ForwardingSecret, assignment.OwnerID, assignment.StorageOwnerAssignment, basePosition, base) != nil) {
		base, baseVersion = replicaManifest{}, ""
	}
	ownerToken := base64.RawURLEncoding.EncodeToString([]byte(assignment.OwnerID))
	encoded := ownerToken
	if baseVersion != "" {
		encoded += "/" + baseVersion
	}
	path := storageReplicaV2Path + encoded
	resp, counter, err := s.replicaRequest(ctx, node.AdvertiseURL, assignment.OwnerID, path, "")
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		_ = resp.Body.Close()
		return s.pullLegacySnapshot(ctx, node.AdvertiseURL, assignment, directory, current)
	}
	if resp.StatusCode == http.StatusNotModified && baseVersion != "" {
		_ = resp.Body.Close()
		s.logger.Debug("owner replica is current", zap.String("owner_hash", s.ownerLogPseudonym(assignment.OwnerID)),
			zap.String("source_node", assignment.NodeID), zap.String("target_node", s.cfg.Node.ID),
			zap.Int64("base_sequence", base.Sequence), zap.Int64("sequence", base.Sequence),
			zap.String("mode", "not_modified"), zap.String("result", "not_modified"),
			zap.Int64("bytes", counter.bytes), zap.Duration("duration", time.Since(requestStarted)))
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return fmt.Errorf("snapshot v2 HTTP status %d", resp.StatusCode)
	}
	version, err := responseVersion(resp)
	if err != nil {
		_ = resp.Body.Close()
		return err
	}
	mode := resp.Header.Get(replicaModeHeader)
	started := time.Now()
	if err := s.receiveSnapshotV2(ctx, resp, assignment, directory, baseVersion, version, mode); err != nil {
		_ = resp.Body.Close()
		if mode == "delta" {
			// A concurrent write can invalidate an otherwise healthy delta.
			// Keep the published base and retry from it on the next pass.
			checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			current, checkErr := s.snapshotPosition(checkCtx, assignment.OwnerID, assignment.StorageOwnerAssignment)
			cancel()
			if checkErr != nil {
				return fmt.Errorf("recheck rejected delta before rebuild: %w", checkErr)
			}
			if snapshotVersionV2(assignment.OwnerID, assignment.StorageOwnerAssignment, current) != version || errors.Is(err, errDeltaUnconfirmed) {
				s.logger.Info("owner replica delta deferred", zap.String("owner_hash", s.ownerLogPseudonym(assignment.OwnerID)),
					zap.String("source_node", assignment.NodeID), zap.String("target_node", s.cfg.Node.ID),
					zap.Int64("base_sequence", base.Sequence), zap.Int64("sequence", current.Sequence),
					zap.Int64("bytes", counter.bytes), zap.Duration("duration", time.Since(started)),
					zap.String("mode", mode), zap.String("result", "deferred"), zap.Error(err))
				return fmt.Errorf("%w: %w", errDeltaDeferred, err)
			}
		}
		s.logger.Warn("owner replica transfer rejected", zap.String("owner_hash", s.ownerLogPseudonym(assignment.OwnerID)),
			zap.String("source_node", assignment.NodeID), zap.String("target_node", s.cfg.Node.ID),
			zap.Int64("base_sequence", base.Sequence), zap.Int64("bytes", counter.bytes),
			zap.Duration("duration", time.Since(started)), zap.String("mode", mode),
			zap.String("result", "retry"), zap.Error(err))
		if mode != "delta" {
			return fmt.Errorf("receive %s snapshot: %w", mode, err)
		}
		// A bad delta base or a locally missing blob is repaired by a full
		// snapshot. The current v2 pointer remains unchanged until publication.
		return s.pullFullSnapshotV2(ctx, node.AdvertiseURL, assignment, directory)
	}
	_ = resp.Body.Close()
	s.logger.Info("owner replica snapshot published", zap.String("owner_hash", s.ownerLogPseudonym(assignment.OwnerID)),
		zap.String("source_node", assignment.NodeID), zap.String("target_node", s.cfg.Node.ID),
		zap.Int64("epoch", assignment.Epoch), zap.Int64("base_sequence", base.Sequence), zap.Int64("sequence", manifestSequence(directory, version)),
		zap.String("version", version), zap.String("mode", mode), zap.Int64("bytes", counter.bytes),
		zap.Duration("duration", time.Since(started)), zap.String("result", "success"))
	return cleanupReplicaManifests(directory, version)
}

func (s *StorageReplica) replicaRequest(ctx context.Context, advertiseURL, ownerID, requestPath, etag string) (*http.Response, *replicaCountingReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(advertiseURL, "/")+requestPath, nil)
	if err != nil {
		return nil, nil, err
	}
	timestamp := time.Now().UTC().Format(time.RFC3339)
	req.Header.Set(middleware.InternalNodeIDHeader, s.cfg.Node.ID)
	req.Header.Set(middleware.InternalTimestampHeader, timestamp)
	req.Header.Set(middleware.InternalSignatureHeader, middleware.SignInternalRequest(req.Method, requestPath, s.cfg.Node.ID, timestamp, "", s.cfg.Node.ForwardingSecret))
	if etag != "" {
		req.Header.Set("If-None-Match", "\""+etag+"\"")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		// A failed dial applies to all owners at this origin. Transfer
		// timeouts, bad snapshots and HTTP errors may affect just one owner.
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return nil, nil, fmt.Errorf("%w: %w", ErrReplicationPeerUnavailable, op)
		}
		return nil, nil, err
	}
	counter := &replicaCountingReadCloser{ReadCloser: resp.Body}
	resp.Body = counter
	return resp, counter, nil
}

func responseVersion(resp *http.Response) (string, error) {
	etag := resp.Header.Get("ETag")
	version := strings.Trim(etag, "\"")
	if etag != "\""+version+"\"" || !validSnapshotHash(version) {
		return "", errors.New("invalid snapshot ETag")
	}
	return version, nil
}

func manifestSequence(directory, version string) int64 {
	manifest, err := readSnapshotManifest(directory, version)
	if err != nil {
		return 0
	}
	return manifest.Sequence
}

func (s *StorageReplica) pullFullSnapshotV2(ctx context.Context, advertiseURL string, assignment repository.StorageReplicaAssignment, directory string) error {
	started := time.Now()
	path := storageReplicaV2Path + base64.RawURLEncoding.EncodeToString([]byte(assignment.OwnerID))
	resp, counter, err := s.replicaRequest(ctx, advertiseURL, assignment.OwnerID, path, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get(replicaModeHeader) != "full" {
		return fmt.Errorf("full snapshot v2 HTTP status %d", resp.StatusCode)
	}
	version, err := responseVersion(resp)
	if err != nil {
		return err
	}
	if err := s.receiveSnapshotV2(ctx, resp, assignment, directory, "", version, "full"); err != nil {
		return err
	}
	s.logger.Info("owner replica snapshot rebuilt", zap.String("owner_hash", s.ownerLogPseudonym(assignment.OwnerID)),
		zap.String("source_node", assignment.NodeID), zap.String("target_node", s.cfg.Node.ID),
		zap.Int64("epoch", assignment.Epoch), zap.Int64("base_sequence", 0), zap.Int64("sequence", manifestSequence(directory, version)),
		zap.String("version", version), zap.String("mode", "full"), zap.Int64("bytes", counter.bytes),
		zap.Duration("duration", time.Since(started)), zap.String("result", "success"))
	return nil
}

func (s *StorageReplica) pullLegacySnapshot(ctx context.Context, advertiseURL string, assignment repository.StorageReplicaAssignment,
	directory, current string) error {
	started := time.Now()
	path := StorageReplicaPath + base64.RawURLEncoding.EncodeToString([]byte(assignment.OwnerID))
	resp, counter, err := s.replicaRequest(ctx, advertiseURL, assignment.OwnerID, path, current)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified && current != "" {
		s.logger.Debug("owner replica is current", zap.String("owner_hash", s.ownerLogPseudonym(assignment.OwnerID)),
			zap.String("source_node", assignment.NodeID), zap.String("target_node", s.cfg.Node.ID),
			zap.Int64("base_sequence", -1), zap.Int64("sequence", -1), zap.Int64("bytes", counter.bytes),
			zap.Duration("duration", time.Since(started)), zap.String("mode", "legacy_not_modified"),
			zap.String("result", "not_modified"))
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("snapshot HTTP status %d", resp.StatusCode)
	}
	version, err := responseVersion(resp)
	if err != nil {
		return err
	}
	if err := s.receiveSnapshot(ctx, resp, assignment, directory, version); err != nil {
		return err
	}
	position, _ := s.owners.ReplicaPosition(ctx, assignment.OwnerID)
	s.logger.Info("owner replica snapshot published", zap.String("owner_hash", s.ownerLogPseudonym(assignment.OwnerID)),
		zap.String("source_node", assignment.NodeID), zap.String("target_node", s.cfg.Node.ID),
		zap.Int64("epoch", assignment.Epoch), zap.Int64("base_sequence", 0), zap.Int64("sequence", position.Sequence),
		zap.String("version", version), zap.String("mode", "legacy_full"), zap.Int64("bytes", counter.bytes),
		zap.Duration("duration", time.Since(started)), zap.String("result", "success"))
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
	if err := atomicfile.WriteAll(filepath.Join(directory, "current"), strings.NewReader(version+"\n"), 0o600); err != nil {
		return err
	}
	return removeReplicaManifestPointer(directory)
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

// ownerPseudonym uses the cluster forwarding secret so low-entropy owner IDs
// cannot be recovered by enumerating unkeyed hashes from logs or manifests.
func ownerPseudonym(secret, ownerID string) string {
	if secret == "" || ownerID == "" {
		return "unavailable"
	}
	hash := hmac.New(sha256.New, []byte(secret))
	_, _ = hash.Write([]byte(ownerID))
	return hex.EncodeToString(hash.Sum(nil))
}

func (s *StorageReplica) ownerPseudonym(ownerID string) string {
	if s == nil || s.cfg == nil {
		return "unavailable"
	}
	return ownerPseudonym(s.cfg.Node.ForwardingSecret, ownerID)
}

func (s *StorageReplica) ownerLogPseudonym(ownerID string) string {
	value := s.ownerPseudonym(ownerID)
	if len(value) > 16 {
		return value[:16]
	}
	return value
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
