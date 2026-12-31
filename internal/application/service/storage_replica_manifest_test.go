package service

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/yeying-community/warehouse/internal/domain/cluster"
	"github.com/yeying-community/warehouse/internal/domain/recycle"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type memoryStorageReplicaOwners struct {
	mu         sync.Mutex
	assignment repository.StorageOwnerAssignment
	position   repository.StorageOwnerRevision
}

// Advance the shared generation between the source's first and final checks.
type advancingReplicaOwners struct {
	*memoryStorageReplicaOwners
	checks int
	next   repository.StorageOwnerRevision
}

func (r *advancingReplicaOwners) ReplicaPosition(ctx context.Context, id string) (repository.StorageOwnerRevision, error) {
	r.checks++
	if r.checks == 2 {
		r.setPosition(r.next)
	}
	return r.memoryStorageReplicaOwners.ReplicaPosition(ctx, id)
}

func (r *memoryStorageReplicaOwners) Find(_ context.Context, ownerID string) (repository.StorageOwnerAssignment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ownerID == "" {
		return repository.StorageOwnerAssignment{}, repository.ErrStorageOwnerUnavailable
	}
	return r.assignment, nil
}

func (r *memoryStorageReplicaOwners) ListReplicaAssignments(_ context.Context, nodeID string, _ ...string) ([]repository.StorageReplicaAssignment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return []repository.StorageReplicaAssignment{{OwnerID: "owner-1", StorageOwnerAssignment: r.assignment}}, nil
}

func (r *memoryStorageReplicaOwners) ReplicaPosition(context.Context, string) (repository.StorageOwnerRevision, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.position, nil
}

func (r *memoryStorageReplicaOwners) ReplicaRevision(ctx context.Context, ownerID string) (string, error) {
	position, err := r.ReplicaPosition(ctx, ownerID)
	return position.Revision, err
}

func (r *memoryStorageReplicaOwners) PinSnapshot(_ context.Context, _ string, expected repository.StorageOwnerAssignment) (func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if expected != r.assignment {
		return nil, repository.ErrStorageOwnerUnavailable
	}
	return func() {}, nil
}

func (r *memoryStorageReplicaOwners) setPosition(position repository.StorageOwnerRevision) {
	r.mu.Lock()
	r.position = position
	r.mu.Unlock()
}

type memoryClusterNodes map[string]*cluster.Node

func (n memoryClusterNodes) UpsertHeartbeat(context.Context, *cluster.Node) error { return nil }
func (n memoryClusterNodes) Get(_ context.Context, nodeID string) (*cluster.Node, error) {
	node := n[nodeID]
	if node == nil {
		return nil, cluster.ErrNodeNotFound
	}
	return node, nil
}
func (n memoryClusterNodes) ListByRole(context.Context, string) ([]*cluster.Node, error) {
	return nil, nil
}

type transferRecord struct {
	mode  string
	bytes int64
}

type captureReplicaTransport struct {
	base             http.RoundTripper
	mu               sync.Mutex
	records          []transferRecord
	corruptNextDelta bool
}

func (t *captureReplicaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	mode := resp.Header.Get(replicaModeHeader)
	corrupt := false
	t.mu.Lock()
	if mode == "delta" && t.corruptNextDelta {
		t.corruptNextDelta = false
		corrupt = true
	}
	t.mu.Unlock()
	if corrupt {
		payload, readErr := io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			return nil, err
		}
		if len(payload) == 0 {
			return nil, errors.New("cannot corrupt empty delta response")
		}
		payload[0] ^= 0xff
		resp.Body = io.NopCloser(bytes.NewReader(payload))
	}
	body := &captureReplicaBody{ReadCloser: resp.Body, mode: mode, done: func(mode string, bytes int64) {
		t.mu.Lock()
		t.records = append(t.records, transferRecord{mode: mode, bytes: bytes})
		t.mu.Unlock()
	}}
	resp.Body = body
	return resp, nil
}

func (t *captureReplicaTransport) snapshot() []transferRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]transferRecord(nil), t.records...)
}

func (t *captureReplicaTransport) corruptOneDelta() {
	t.mu.Lock()
	t.corruptNextDelta = true
	t.mu.Unlock()
}

type captureReplicaBody struct {
	io.ReadCloser
	mode  string
	bytes int64
	done  func(string, int64)
	once  sync.Once
}

func (b *captureReplicaBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.bytes += int64(n)
	return n, err
}

func (b *captureReplicaBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(func() { b.done(b.mode, b.bytes) })
	return err
}

type emptyManifestRecycleRepository struct{}

func (emptyManifestRecycleRepository) Create(context.Context, *recycle.RecycleItem) error { return nil }
func (emptyManifestRecycleRepository) GetByHash(context.Context, string) (*recycle.RecycleItem, error) {
	return nil, nil
}
func (emptyManifestRecycleRepository) GetByUserID(context.Context, string) ([]*recycle.RecycleItem, error) {
	return nil, nil
}
func (emptyManifestRecycleRepository) GetByUserIDPaged(context.Context, string, int, int, string) ([]*recycle.RecycleItem, int, error) {
	return nil, 0, nil
}
func (emptyManifestRecycleRepository) DeleteByHash(context.Context, string) error   { return nil }
func (emptyManifestRecycleRepository) DeleteByUserID(context.Context, string) error { return nil }
func (emptyManifestRecycleRepository) DeleteExpiredItems(context.Context, time.Duration) (int64, error) {
	return 0, nil
}

func TestBuildSnapshotManifestUsesChangedFilePayloads(t *testing.T) {
	root := t.TempDir()
	ownerDir := filepath.Join(root, "owner-dir")
	if err := os.Mkdir(ownerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"keep.txt": "shared bytes", "change.txt": "old", "delete.txt": "gone"} {
		if err := os.WriteFile(filepath.Join(ownerDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{}
	cfg.WebDAV.Directory = root
	cfg.Node.ForwardingSecret = "manifest-test-secret"
	service := &StorageReplica{cfg: cfg, recycle: &RecycleService{config: cfg, recycleRepo: emptyManifestRecycleRepository{}}}
	assignment := repository.StorageOwnerAssignment{NodeID: "node-1", ReplicaNodeID: "node-2", Directory: "owner-dir", Epoch: 4}
	base, payloads, err := service.buildSnapshotManifest(context.Background(), "owner-1", assignment,
		repository.StorageOwnerRevision{Revision: "r1", Sequence: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(payloads) != 0 {
		t.Fatalf("full snapshot unexpectedly generated delta blobs: %#v", payloads)
	}
	var originalModTime time.Time
	for _, entry := range base.Entries {
		if entry.Path == "assets/change.txt" {
			originalModTime = time.Unix(0, entry.ModTimeNS)
		}
	}
	if originalModTime.IsZero() {
		t.Fatal("base manifest omitted change.txt")
	}
	if err := os.WriteFile(filepath.Join(ownerDir, "change.txt"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(ownerDir, "change.txt"), originalModTime, originalModTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(ownerDir, "delete.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(ownerDir, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(ownerDir, "keep.txt"), filepath.Join(ownerDir, "nested", "keep.txt")); err != nil {
		t.Fatal(err)
	}
	next, payloads, err := service.buildSnapshotManifest(context.Background(), "owner-1", assignment,
		repository.StorageOwnerRevision{Revision: "r2", Sequence: 2}, &base)
	if err != nil {
		t.Fatal(err)
	}
	if got := payloads; len(got) != 1 || got[hashBytes([]byte("new"))] != "assets/change.txt" {
		t.Fatalf("delta transferred unchanged files or omitted changed file: %#v", got)
	}
	if next.BaseArchiveVersion != base.Version || next.ParentVersion != base.Version {
		t.Fatalf("wrong snapshot chain: base=%q parent=%q", next.BaseArchiveVersion, next.ParentVersion)
	}
	changes := make(map[string]string)
	for _, change := range next.Changes {
		changes[change.Operation+":"+change.Path] = change.SHA256
	}
	for _, want := range []string{"update:assets/change.txt", "delete:assets/delete.txt", "create:assets/nested", "create:assets/nested/keep.txt", "delete:assets/keep.txt"} {
		if _, ok := changes[want]; !ok {
			t.Errorf("missing manifest change %q in %#v", want, changes)
		}
	}
	if _, ok := nextEntry(next, "assets/nested/keep.txt"); !ok {
		t.Fatal("renamed content missing from target manifest")
	}
	for _, entry := range next.Entries {
		if entry.Path == "assets/nested/keep.txt" && entry.Storage != "base" {
			t.Fatalf("renamed unchanged content should reuse the base archive: %#v", entry)
		}
	}
}

func TestStorageReplicaHTTPBaselineThenDeltaTransfersOnlyChangedFile(t *testing.T) {
	sourceRoot := t.TempDir()
	ownerDirectory := filepath.Join(sourceRoot, "owner-dir")
	if err := os.Mkdir(ownerDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	unchanged := bytes.Repeat([]byte("unchanged-data-"), 128*1024)
	if err := os.WriteFile(filepath.Join(ownerDirectory, "large.bin"), unchanged, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ownerDirectory, "small.txt"), []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}

	assignment := repository.StorageOwnerAssignment{NodeID: "node-1", ReplicaNodeID: "node-2", Directory: "owner-dir", Epoch: 1}
	position := repository.StorageOwnerRevision{Revision: "r1", Sequence: 1}
	ownerID := "owner-1"
	const forwardingSecret = "replica-test-secret-with-enough-entropy"
	sourceOwners := &memoryStorageReplicaOwners{assignment: assignment, position: position}
	observedCore, observedSourceLogs := observer.New(zap.InfoLevel)
	sourceConfig := &config.Config{}
	sourceConfig.Node.ID = assignment.NodeID
	sourceConfig.Node.Role = "cluster"
	sourceConfig.Node.ForwardingSecret = forwardingSecret
	sourceConfig.Node.ReplicaTimeout = 10 * time.Second
	sourceConfig.WebDAV.Directory = sourceRoot
	sourceReplicaRoot := t.TempDir()
	sourceDirectory, err := os.Open(sourceReplicaRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer sourceDirectory.Close()
	source := &StorageReplica{
		cfg: sourceConfig, owners: sourceOwners,
		nodes:     memoryClusterNodes{"node-2": {NodeID: "node-2", Role: "cluster"}},
		recycle:   &RecycleService{config: sourceConfig, recycleRepo: emptyManifestRecycleRepository{}},
		directory: sourceDirectory, logger: zap.New(observedCore),
	}
	server := httptest.NewServer(source.Handler())
	defer server.Close()

	replicaRoot := t.TempDir()
	replicaDirectory, err := os.Open(replicaRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer replicaDirectory.Close()
	replicaOwners := &memoryStorageReplicaOwners{assignment: assignment, position: position}
	capture := &captureReplicaTransport{base: http.DefaultTransport}
	replicaConfig := &config.Config{}
	replicaConfig.Node.ID = assignment.ReplicaNodeID
	replicaConfig.Node.Role = "cluster"
	replicaConfig.Node.ForwardingSecret = forwardingSecret
	replicaConfig.Node.ReplicaTimeout = 10 * time.Second
	replica := &StorageReplica{
		cfg: replicaConfig, owners: replicaOwners,
		nodes:     memoryClusterNodes{assignment.NodeID: {NodeID: assignment.NodeID, Role: "cluster", AdvertiseURL: server.URL, LastHeartbeatAt: time.Now()}},
		directory: replicaDirectory, logger: zap.NewNop(),
		client: &http.Client{Transport: capture, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }},
	}
	replicaAssignment := repository.StorageReplicaAssignment{OwnerID: ownerID, StorageOwnerAssignment: assignment}
	if err := replica.pullSnapshot(context.Background(), replicaAssignment); err != nil {
		t.Fatalf("pull full baseline through authenticated HTTP endpoint: %v", err)
	}

	ownerReplicaDirectory := filepath.Join(replicaRoot, snapshotHash([]byte(ownerID)))
	base, baseVersion := replicaManifestCurrent(ownerReplicaDirectory)
	if baseVersion == "" || base.Sequence != position.Sequence {
		t.Fatalf("full baseline was not published: version=%q manifest=%+v", baseVersion, base)
	}
	if _, err := os.Stat(filepath.Join(ownerReplicaDirectory, base.BaseArchiveVersion+".tar")); err != nil {
		t.Fatalf("full baseline archive missing: %v", err)
	}

	if err := os.WriteFile(filepath.Join(ownerDirectory, "small.txt"), []byte("after!"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The source may merge generations that the replica never observed.
	position = repository.StorageOwnerRevision{Revision: "r3", Sequence: 3}
	sourceOwners.setPosition(position)
	replicaOwners.setPosition(position)
	if err := replica.pullSnapshot(context.Background(), replicaAssignment); err != nil {
		t.Fatalf("pull file-level delta through authenticated HTTP endpoint: %v", err)
	}

	transfers := capture.snapshot()
	if len(transfers) != 2 || transfers[0].mode != "full" || transfers[1].mode != "delta" {
		t.Fatalf("unexpected HTTP replica transfers: %+v", transfers)
	}
	if transfers[1].bytes >= 64<<10 {
		t.Fatalf("small file update transferred %d bytes, likely resent unchanged archive content", transfers[1].bytes)
	}
	current, version := replicaManifestCurrent(ownerReplicaDirectory)
	if version == "" || current.Sequence != position.Sequence {
		t.Fatalf("delta waterline was not published: version=%q manifest=%+v", version, current)
	}
	entry, ok := nextEntry(current, "assets/small.txt")
	if !ok || entry.SHA256 != hashBytes([]byte("after!")) || entry.Size != int64(len("after!")) {
		t.Fatalf("published target manifest omitted updated file content: %+v", entry)
	}
	if current.Sequence != 3 {
		t.Fatalf("published sequence=%d, want merged target sequence 3", current.Sequence)
	}
	streamed := observedSourceLogs.FilterMessage("owner replica generation streamed").All()
	if len(streamed) != 2 {
		t.Fatalf("stream logs = %d, want full baseline and delta", len(streamed))
	}
	streamFields := make(map[string]map[string]interface{}, len(streamed))
	for _, record := range streamed {
		fields := record.ContextMap()
		if fields["owner_hash"] == ownerID {
			t.Fatalf("stream log exposed raw owner ID: %#v", fields)
		}
		bytesValue, bytesOK := fields["bytes"].(int64)
		durationValue, durationOK := fields["duration"].(time.Duration)
		mode, modeOK := fields["mode"].(string)
		if fields["source_node"] != assignment.NodeID || fields["target_node"] != assignment.ReplicaNodeID ||
			!bytesOK || bytesValue <= 0 || !durationOK || durationValue < 0 || !modeOK || fields["result"] != "streamed" {
			t.Fatalf("stream log omitted required transfer fields: %#v", fields)
		}
		streamFields[mode] = fields
	}
	if full := streamFields["full"]; full == nil || full["base_sequence"] != int64(0) || full["sequence"] != int64(1) {
		t.Fatalf("full baseline log has wrong generation watermarks: %#v", full)
	}
	if delta := streamFields["delta"]; delta == nil || delta["base_sequence"] != int64(1) || delta["sequence"] != int64(3) {
		t.Fatalf("delta log has wrong generation watermarks: %#v", delta)
	}

	if err := os.WriteFile(filepath.Join(ownerDirectory, "small.txt"), []byte("third!"), 0o600); err != nil {
		t.Fatal(err)
	}
	position = repository.StorageOwnerRevision{Revision: "r4", Sequence: 4}
	sourceOwners.setPosition(position)
	replicaOwners.setPosition(position)
	// Even a malformed response must not force a rebuild if the shared
	// position has already advanced beyond that response.
	replicaOwners.setPosition(repository.StorageOwnerRevision{Revision: "superseded", Sequence: 5})
	capture.corruptOneDelta()
	if err := replica.pullSnapshot(t.Context(), replicaAssignment); !errors.Is(err, errDeltaDeferred) {
		t.Fatalf("expected superseded delta to be deferred, got %v", err)
	}
	if _, got := replicaManifestCurrent(ownerReplicaDirectory); got != version || len(capture.snapshot()) != 3 {
		t.Fatal("superseded delta changed the published pointer or triggered a rebuild")
	}
	replicaOwners.setPosition(position)
	capture.corruptOneDelta()
	if err := replica.pullSnapshot(context.Background(), replicaAssignment); err != nil {
		t.Fatalf("corrupt delta did not recover through a full baseline: %v", err)
	}
	transfers = capture.snapshot()
	if len(transfers) != 5 || transfers[3].mode != "delta" || transfers[4].mode != "full" {
		t.Fatalf("invalid delta did not trigger full snapshot recovery: %+v", transfers)
	}
	current, version = replicaManifestCurrent(ownerReplicaDirectory)
	if version == "" || current.Sequence != position.Sequence {
		t.Fatalf("full recovery waterline was not published: version=%q manifest=%+v", version, current)
	}
	entry, ok = nextEntry(current, "assets/small.txt")
	if !ok || entry.SHA256 != hashBytes([]byte("third!")) {
		t.Fatalf("full recovery did not publish latest file content: %+v", entry)
	}

	t.Run("concurrent write retains base and retries delta", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(ownerDirectory, "small.txt"), []byte("concurrent"), 0o600); err != nil {
			t.Fatal(err)
		}
		sourceOwners.setPosition(repository.StorageOwnerRevision{Revision: "r4a", Sequence: 5})
		next := repository.StorageOwnerRevision{Revision: "r4b", Sequence: 6}
		original := source.owners
		source.owners = &advancingReplicaOwners{memoryStorageReplicaOwners: sourceOwners, next: next}
		replica.owners = sourceOwners
		defer func() { source.owners = original; replica.owners = replicaOwners }()
		before := len(capture.snapshot())
		if err := replica.pullSnapshot(t.Context(), replicaAssignment); !errors.Is(err, errDeltaUnconfirmed) {
			t.Fatalf("expected discarded delta, got %v", err)
		}
		if _, got := replicaManifestCurrent(ownerReplicaDirectory); got != version {
			t.Fatal("discarded delta changed the published pointer")
		}
		if err := replica.pullSnapshot(t.Context(), replicaAssignment); err != nil {
			t.Fatal(err)
		}
		got := capture.snapshot()[before:]
		final, _ := replicaManifestCurrent(ownerReplicaDirectory)
		if len(got) != 2 || got[0].mode != "delta" || got[1].mode != "delta" || final.Sequence != next.Sequence {
			t.Fatalf("expected two deltas and no full rebuild, got %v sequence=%d", got, final.Sequence)
		}
	})

	t.Run("resume after source restart", func(t *testing.T) {
		server.Close()
		replicaConfig.Node.ReplicaInterval = 10 * time.Second
		retries := make(map[string]replicaSourceRetry)
		now := time.Now()
		replica.syncReplicas(t.Context(), retries, now)
		if len(retries) != 1 {
			t.Fatal("connection refused did not pause this source")
		}
		if err := os.WriteFile(filepath.Join(ownerDirectory, "small.txt"), []byte("after restart"), 0o600); err != nil {
			t.Fatal(err)
		}
		position := repository.StorageOwnerRevision{Revision: "r7", Sequence: 7}
		sourceOwners.setPosition(position)
		replicaOwners.setPosition(position)
		mux := http.NewServeMux()
		mux.HandleFunc("/api/v1/public/health/readiness", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"status":"ready"}`)
		})
		mux.Handle(StorageReplicaPath, source.Handler())
		restarted := httptest.NewServer(mux)
		defer restarted.Close()
		peer := replica.nodes.(memoryClusterNodes)[assignment.NodeID]
		peer.AdvertiseURL = restarted.URL
		peer.LastHeartbeatAt = time.Now()
		replica.syncReplicas(t.Context(), retries, now.Add(10*time.Second))
		recovered, _ := replicaManifestCurrent(ownerReplicaDirectory)
		file, ok := nextEntry(recovered, "assets/small.txt")
		records := capture.snapshot()
		if len(retries) != 0 || recovered.Sequence != position.Sequence || !ok || file.SHA256 != hashBytes([]byte("after restart")) ||
			records[len(records)-1].mode != "delta" {
			t.Fatalf("failed to resume delta after recovery: sequence=%d transfers=%v", recovered.Sequence, records)
		}
	})
}

func TestOwnerPseudonymRequiresClusterSecret(t *testing.T) {
	ownerID := "user-123"
	if got := ownerPseudonym("", ownerID); got == snapshotHash([]byte(ownerID)) || got != "unavailable" {
		t.Fatalf("owner hash without a secret is not privacy-safe: %q", got)
	}
	withoutSecret := &StorageReplica{cfg: &config.Config{}}
	if got := withoutSecret.ownerLogPseudonym(ownerID); got != "unavailable" {
		t.Fatalf("owner log hash without a secret = %q", got)
	}
	first := ownerPseudonym("secret-one", ownerID)
	if first == ownerPseudonym("secret-two", ownerID) || first == snapshotHash([]byte(ownerID)) {
		t.Fatalf("owner log hash is not keyed: %q", first)
	}
}

func TestReplicaManifestRejectsUnsafeOrUnorderedEntries(t *testing.T) {
	manifest := replicaManifest{
		Format: replicaManifestFormat, OwnerHash: ownerPseudonym("test-secret", "owner"), NodeID: "node-1", ReplicaNodeID: "node-2",
		Directory: "owner-dir", Epoch: 1, Revision: "r", Sequence: 2, Version: snapshotHash([]byte("version")),
		BaseArchiveVersion: snapshotHash([]byte("base")), Entries: []replicaManifestEntry{
			{Path: "assets", Type: "dir", Mode: 0o700, Storage: "dir"},
			{Path: "assets/../outside", Type: "file", Mode: 0o600, Size: 1, SHA256: snapshotHash([]byte("x")), Storage: "blob"},
			{Path: "recycle", Type: "dir", Mode: 0o700, Storage: "dir"},
		},
	}
	if err := validateSnapshotManifest(manifest); err == nil {
		t.Fatal("unsafe manifest path was accepted")
	}
	manifest.Entries = []replicaManifestEntry{
		{Path: "assets", Type: "dir", Mode: 0o700, Storage: "dir"},
		{Path: "recycle", Type: "dir", Mode: 0o700, Storage: "dir"},
	}
	if err := validateSnapshotManifest(manifest); err != nil {
		t.Fatalf("valid empty manifest rejected: %v", err)
	}
	manifest.ParentVersion = strings.Repeat("z", 64)
	if err := validateSnapshotManifest(manifest); err == nil {
		t.Fatal("invalid parent version was accepted")
	}
}

func TestReplicaManifestMustMatchLatestPromotionPosition(t *testing.T) {
	const secret = "promotion-test-secret"
	ownerID := "owner-1"
	assignment := repository.StorageOwnerAssignment{NodeID: "node-1", ReplicaNodeID: "node-2", Directory: "owner-dir", Epoch: 8}
	position := repository.StorageOwnerRevision{Revision: "revision-12", Sequence: 12}
	manifest := replicaManifest{
		OwnerHash: ownerPseudonym(secret, ownerID), NodeID: assignment.NodeID, ReplicaNodeID: assignment.ReplicaNodeID,
		Directory: assignment.Directory, Epoch: assignment.Epoch, Revision: position.Revision, Sequence: position.Sequence,
		Version: snapshotVersionV2(ownerID, assignment, position),
	}
	if err := validateReplicaManifestPosition(secret, ownerID, assignment, position, manifest); err != nil {
		t.Fatalf("valid latest manifest rejected: %v", err)
	}
	tests := map[string]func(*replicaManifest){
		"owner":     func(m *replicaManifest) { m.OwnerHash = snapshotHash([]byte(ownerID)) },
		"source":    func(m *replicaManifest) { m.NodeID = "node-3" },
		"replica":   func(m *replicaManifest) { m.ReplicaNodeID = "node-3" },
		"directory": func(m *replicaManifest) { m.Directory = "other-dir" },
		"epoch":     func(m *replicaManifest) { m.Epoch-- },
		"revision":  func(m *replicaManifest) { m.Revision = "older" },
		"sequence":  func(m *replicaManifest) { m.Sequence-- },
		"version":   func(m *replicaManifest) { m.Version = snapshotHash([]byte("other-version")) },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			candidate := manifest
			change(&candidate)
			if err := validateReplicaManifestPosition(secret, ownerID, assignment, position, candidate); err == nil {
				t.Fatal("mismatched manifest accepted for promotion")
			}
		})
	}
}

func TestStorageReplicaDeltaAppliesAndRestoresChangedOwnerState(t *testing.T) {
	sourceRoot := t.TempDir()
	ownerDir := filepath.Join(sourceRoot, "owner-dir")
	if err := os.Mkdir(ownerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"keep.txt": "shared bytes", "change.txt": "old", "delete.txt": "gone"} {
		if err := os.WriteFile(filepath.Join(ownerDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{}
	cfg.WebDAV.Directory = sourceRoot
	cfg.Node.ForwardingSecret = "manifest-test-secret"
	server := &StorageReplica{cfg: cfg, recycle: &RecycleService{config: cfg, recycleRepo: emptyManifestRecycleRepository{}}}
	assignment := repository.StorageOwnerAssignment{NodeID: "node-1", ReplicaNodeID: "node-2", Directory: "owner-dir", Epoch: 4}
	ownerID := "owner-1"
	basePosition := repository.StorageOwnerRevision{Revision: "r1", Sequence: 1}
	base, _, err := server.buildSnapshotManifest(context.Background(), ownerID, assignment, basePosition, nil)
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := server.writeSnapshot(context.Background(), &archive, ownerID, assignment.Directory); err != nil {
		t.Fatal(err)
	}
	baseDigest := hashBytes(archive.Bytes())
	replicaDir := t.TempDir()
	if err := os.Chmod(replicaDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(replicaDir, base.Version+".tar"), archive.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(replicaDir, base.Version+".sha256"), []byte(baseDigest+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeSnapshotManifest(replicaDir, base); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(replicaDir, "current"), []byte(base.Version+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(replicaDir, "current.v2"), []byte(base.Version+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(ownerDir, "change.txt"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(ownerDir, "delete.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(ownerDir, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(ownerDir, "keep.txt"), filepath.Join(ownerDir, "nested", "keep.txt")); err != nil {
		t.Fatal(err)
	}
	metadataTime := time.Unix(1_700_000_000, 123_456_789)
	if err := os.Chmod(filepath.Join(ownerDir, "change.txt"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(ownerDir, "change.txt"), metadataTime, metadataTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(ownerDir, "nested"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(ownerDir, "nested"), metadataTime, metadataTime); err != nil {
		t.Fatal(err)
	}
	nextPosition := repository.StorageOwnerRevision{Revision: "r2", Sequence: 2}
	next, payloads, err := server.buildSnapshotManifest(context.Background(), ownerID, assignment, nextPosition, &base)
	if err != nil {
		t.Fatal(err)
	}
	var delta bytes.Buffer
	if err := server.writeSnapshotDelta(context.Background(), &delta, assignment, next, payloads); err != nil {
		t.Fatal(err)
	}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	lockQuery := `SELECT owners.node_id, owners.epoch, owners.directory, COALESCE(owners.replica_node_id, '')
	FROM cluster_storage_owners AS owners JOIN users ON users.id = owners.owner_user_id
	WHERE NOT owners.frozen AND owners.directory = users.directory AND owners.owner_user_id = $1 FOR NO KEY UPDATE OF owners NOWAIT`
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(lockQuery)).WithArgs(ownerID).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "epoch", "directory", "replica_node_id"}).
			AddRow(assignment.NodeID, assignment.Epoch, assignment.Directory, assignment.ReplicaNodeID))
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT revision, sequence FROM cluster_storage_revisions WHERE owner_user_id = $1`)).
		WithArgs(ownerID).WillReturnRows(sqlmock.NewRows([]string{"revision", "sequence"}).AddRow(nextPosition.Revision, nextPosition.Sequence))
	mock.ExpectRollback()
	receiver := &StorageReplica{owners: repository.NewPostgresStorageOwnerRepository(db, db)}
	transferDigest := sha256.Sum256(delta.Bytes())
	response := &http.Response{Body: io.NopCloser(bytes.NewReader(delta.Bytes())), Trailer: http.Header{
		http.CanonicalHeaderKey(snapshotDigestHeader): {hex.EncodeToString(transferDigest[:])},
	}}
	if err := receiver.receiveDeltaSnapshotV2(context.Background(), response,
		repository.StorageReplicaAssignment{OwnerID: ownerID, StorageOwnerAssignment: assignment}, replicaDir, base.Version, next.Version); err != nil {
		t.Fatalf("receive delta: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
	if got := readPointer(filepath.Join(replicaDir, "current")); got != base.Version {
		t.Fatalf("legacy full-snapshot pointer changed after delta: %q", got)
	}
	if got := readPointer(filepath.Join(replicaDir, "current.v2")); got != next.Version {
		t.Fatalf("v2 pointer = %q, want %q", got, next.Version)
	}

	var used int64
	for _, entry := range next.Entries {
		if entry.Type == "file" && strings.HasPrefix(entry.Path, "assets/") {
			used += entry.Size
		}
	}
	targetRoot := t.TempDir()
	targetCfg := &config.Config{}
	targetCfg.WebDAV.Directory = targetRoot
	if err := restoreStorageManifestSnapshot(context.Background(), targetCfg, assignment.Directory, replicaDir, next, used, nil); err != nil {
		t.Fatalf("restore delta snapshot: %v", err)
	}
	for name, want := range map[string]string{"change.txt": "new", "nested/keep.txt": "shared bytes"} {
		got, err := os.ReadFile(filepath.Join(targetRoot, assignment.Directory, filepath.FromSlash(name)))
		if err != nil || string(got) != want {
			t.Errorf("restored %s = %q, %v, want %q", name, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(targetRoot, assignment.Directory, "delete.txt")); !os.IsNotExist(err) {
		t.Fatalf("deleted file was restored: %v", err)
	}
	restoredFile, err := os.Stat(filepath.Join(targetRoot, assignment.Directory, "change.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if restoredFile.Mode().Perm() != 0o640 || restoredFile.ModTime().UnixNano() != metadataTime.UnixNano() {
		t.Fatalf("restored file metadata = mode %o, mtime %d, want mode 640 and mtime %d",
			restoredFile.Mode().Perm(), restoredFile.ModTime().UnixNano(), metadataTime.UnixNano())
	}
	restoredDirectory, err := os.Stat(filepath.Join(targetRoot, assignment.Directory, "nested"))
	if err != nil {
		t.Fatal(err)
	}
	if restoredDirectory.Mode().Perm() != 0o750 || restoredDirectory.ModTime().UnixNano() != metadataTime.UnixNano() {
		t.Fatalf("restored directory metadata = mode %o, mtime %d, want mode 750 and mtime %d",
			restoredDirectory.Mode().Perm(), restoredDirectory.ModTime().UnixNano(), metadataTime.UnixNano())
	}
}

func TestStorageReplicaDeltaRejectsBadTransferWithoutPublishingPointer(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "blobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	baseVersion := snapshotHash([]byte("base"))
	baseContent := []byte("previously verified blob")
	baseDigest := hashBytes(baseContent)
	if err := os.WriteFile(filepath.Join(dir, "blobs", baseDigest), baseContent, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "current.v2"), []byte(baseVersion+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := replicaManifest{
		Format: replicaManifestFormat, OwnerHash: ownerPseudonym("test-secret", "owner"), NodeID: "node-1", ReplicaNodeID: "node-2",
		Directory: "owner-dir", Epoch: 1, Revision: "r1", Sequence: 1, Version: baseVersion, BaseArchiveVersion: baseVersion,
		Entries: []replicaManifestEntry{
			{Path: "assets", Type: "dir", Mode: 0o700, Storage: "dir"},
			{Path: "assets/old.txt", Type: "file", Mode: 0o600, Size: int64(len(baseContent)), SHA256: baseDigest, Storage: "blob"},
			{Path: "recycle", Type: "dir", Mode: 0o700, Storage: "dir"},
		},
	}
	if err := writeSnapshotManifest(dir, base); err != nil {
		t.Fatal(err)
	}
	assignment := repository.StorageOwnerAssignment{NodeID: base.NodeID, ReplicaNodeID: base.ReplicaNodeID, Directory: base.Directory, Epoch: base.Epoch}
	nextPosition := repository.StorageOwnerRevision{Revision: "r2", Sequence: 2}
	next := replicaManifest{
		Format: replicaManifestFormat, OwnerHash: base.OwnerHash, NodeID: base.NodeID, ReplicaNodeID: base.ReplicaNodeID,
		Directory: base.Directory, Epoch: base.Epoch, Revision: nextPosition.Revision, Sequence: nextPosition.Sequence,
		Version: snapshotVersionV2("owner", assignment, nextPosition), ParentVersion: base.Version, BaseArchiveVersion: base.BaseArchiveVersion,
		Entries: []replicaManifestEntry{
			{Path: "assets", Type: "dir", Mode: 0o700, Storage: "dir"},
			{Path: "assets/new.txt", Type: "file", Mode: 0o600, Size: int64(len("unverified new blob")), SHA256: hashBytes([]byte("unverified new blob")), Storage: "blob"},
			{Path: "assets/old.txt", Type: "file", Mode: 0o600, Size: int64(len(baseContent)), SHA256: baseDigest, Storage: "blob"},
			{Path: "recycle", Type: "dir", Mode: 0o700, Storage: "dir"},
		},
	}
	data, _, err := marshalSnapshotManifest(next)
	if err != nil {
		t.Fatal(err)
	}
	var payload bytes.Buffer
	writer := tar.NewWriter(&payload)
	if err := writer.WriteHeader(&tar.Header{Name: replicaDeltaManifestPath, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(data); err != nil {
		t.Fatal(err)
	}
	newBlob := []byte("unverified new blob")
	newDigest := hashBytes(newBlob)
	if err := writer.WriteHeader(&tar.Header{Name: replicaDeltaBlobPrefix + newDigest, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(newBlob))}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(newBlob); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	receiver := &StorageReplica{owners: repository.NewPostgresStorageOwnerRepository(db, db)}
	response := &http.Response{Body: io.NopCloser(bytes.NewReader(payload.Bytes())), Trailer: http.Header{
		http.CanonicalHeaderKey(snapshotDigestHeader): {snapshotHash([]byte("wrong payload"))},
	}}
	if err := receiver.receiveDeltaSnapshotV2(context.Background(), response,
		repository.StorageReplicaAssignment{OwnerID: "owner", StorageOwnerAssignment: assignment}, dir, base.Version, next.Version); err == nil {
		t.Fatal("invalid delta checksum was accepted")
	}
	if got := readPointer(filepath.Join(dir, "current.v2")); got != base.Version {
		t.Fatalf("invalid delta changed current pointer to %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "blobs", newDigest)); !os.IsNotExist(err) {
		t.Fatalf("unreferenced blob survived rejected delta: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "blobs", baseDigest)); err != nil || !bytes.Equal(got, baseContent) {
		t.Fatalf("rejected delta removed or changed a blob referenced by the base: %q, %v", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected database calls: %v", err)
	}
}

func TestCleanupReplicaBlobsRejectsSymlinkedBlobDirectory(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	blob := snapshotHash([]byte("must remain untouched"))
	outsideFile := filepath.Join(outside, blob)
	if err := os.WriteFile(outsideFile, []byte("must remain untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "blobs")); err != nil {
		t.Skipf("symlink unavailable in this environment: %v", err)
	}
	manifest := replicaManifest{Entries: []replicaManifestEntry{{Path: "assets", Type: "dir", Storage: "dir"}}}
	if err := cleanupReplicaBlobs(root, manifest); err == nil {
		t.Fatal("cleanup accepted a symlinked blob directory")
	}
	if data, err := os.ReadFile(outsideFile); err != nil || string(data) != "must remain untouched" {
		t.Fatalf("cleanup modified a file outside the replica directory: data=%q err=%v", data, err)
	}
}

func nextEntry(manifest replicaManifest, name string) (replicaManifestEntry, bool) {
	for _, entry := range manifest.Entries {
		if entry.Path == name {
			return entry, true
		}
	}
	return replicaManifestEntry{}, false
}
