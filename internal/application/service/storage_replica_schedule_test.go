package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/loginstate"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestReplicaIdleInventory(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	cfg := &config.Config{}
	cfg.Node.ID = "target"
	cfg.Node.ReplicaTimeout = time.Second
	cfg.Node.ForwardingSecret = "test-forwarding-secret"
	inv := &retryInventory{}
	transport := &retryTransport{}
	core, logs := observer.New(zap.InfoLevel)
	nodes := memoryClusterNodes{"source": {Role: "cluster", AdvertiseURL: "http://source", LastHeartbeatAt: time.Now()}}
	s := &StorageReplica{cfg: cfg, owners: inv, nodes: nodes, directory: dir, client: &http.Client{Transport: transport}, logger: zap.New(core)}
	for i := range 601 {
		id := fmt.Sprintf("owner-%d", i)
		a := repository.StorageOwnerAssignment{NodeID: "source", ReplicaNodeID: "target", Epoch: 1, Directory: id}
		row := repository.StorageReplicaAssignment{StorageOwnerAssignment: a, OwnerID: id}
		inv.rows = append(inv.rows, row)
		v := snapshotVersionV2(id, a, row.Position)
		path := filepath.Join(dir.Name(), snapshotHash([]byte(id)))
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		m := replicaManifest{Format: replicaManifestFormat, OwnerHash: s.ownerPseudonym(id), NodeID: a.NodeID, ReplicaNodeID: a.ReplicaNodeID, Epoch: a.Epoch, Directory: a.Directory, Version: v, BaseArchiveVersion: v,
			Entries: []replicaManifestEntry{{Path: "assets", Type: "dir", Storage: "dir"}, {Path: "recycle", Type: "dir", Storage: "dir"}}}
		data, sum, err := marshalSnapshotManifest(m)
		if err != nil {
			t.Fatal(err)
		}
		for name, data := range map[string]string{
			"current.v2": v, "current": v, v + ".tar": "baseline", v + ".sha256": hashBytes([]byte("baseline")),
			v + ".manifest.json": string(data), v + ".manifest.sha256": sum,
		} {
			if err := os.WriteFile(filepath.Join(path, name), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	now := time.Now()
	retries := map[string]replicaSourceRetry{}
	s.syncReplicas(t.Context(), retries, now)
	summary := logs.FilterMessage("replica reconciliation").All()
	if transport.dials != 0 || logs.Len() != 1 || len(summary) != 1 || summary[0].ContextMap()["current"] != int64(601) {
		t.Fatalf("unexpected idle scan: %d dials, %d logs", transport.dials, logs.Len())
	}
	t.Logf("601 idle replicas: %d HTTP requests, %d INFO records, %v", transport.dials, logs.Len(), time.Since(now))
	inv.rows[0].Position.Sequence++
	inv.rows[1].Epoch++
	inv.rows[2].Position.Revision = "new-revision"
	path := filepath.Join(dir.Name(), snapshotHash([]byte(inv.rows[3].OwnerID)))
	if err := os.Remove(filepath.Join(path, currentSnapshot(path)+".tar")); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(dir.Name(), snapshotHash([]byte(inv.rows[4].OwnerID)))
	if err := os.WriteFile(filepath.Join(path, currentSnapshot(path)+".manifest.json"), []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(dir.Name(), snapshotHash([]byte(inv.rows[5].OwnerID)))
	if err := os.Remove(filepath.Join(path, currentSnapshot(path)+".sha256")); err != nil {
		t.Fatal(err)
	}
	s.syncReplicas(t.Context(), retries, time.Now())
	if transport.dials != 6 {
		t.Fatalf("changed or damaged replicas: %d pulls, want 6", transport.dials)
	}
}

func TestReplicaHintDoesNotResetOtherSourceBackoff(t *testing.T) {
	s := &StorageReplica{cfg: &config.Config{}, owners: &retryInventory{}, logger: zap.NewNop()}
	state := map[string]replicaSourceRetry{"another": {next: time.Now().Add(time.Minute)}}
	s.syncReplicas(t.Context(), state, time.Now(), "reassigned")
	if len(state) != 1 {
		t.Fatal("targeted scan cleared backoff for unrelated source")
	}
	s.outgoing = make(chan replicaHint, 1)
	s.notifyWrite("target", "one")
	done := make(chan struct{})
	go func() { s.notifyWrite("target", "two"); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("full notification queue blocked owner release")
	}
}

func TestReplicaScheduledSyncPostgresRedis(t *testing.T) {
	url := os.Getenv("WAREHOUSE_TEST_REDIS_URL")
	if url == "" {
		t.Skip("set WAREHOUSE_TEST_REDIS_URL to a test Redis instance")
	}
	db := notificationTestDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := db.Exec(`
 INSERT INTO cluster_nodes(node_id,role,advertise_url,last_heartbeat_at) VALUES ('source','cluster','http://source',now()),('target','cluster','http://target',now());
 INSERT INTO users(id,username,directory) VALUES ('one','one','one'),('two','two','two'),('frozen','frozen','frozen');
 INSERT INTO cluster_storage_owners(owner_user_id,node_id,directory,replica_node_id,frozen)
 SELECT id,'source',directory,'target',id='frozen' FROM users;`)
	must(err)
	repo := repository.NewPostgresStorageOwnerRepository(db, db)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	redis, err := loginstate.NewRedis(url, fmt.Sprintf("schedule-test-%d", time.Now().UnixNano()))
	must(err)
	defer redis.Close()
	must(redis.Ping(ctx))
	rows, err := repo.ListReplicaAssignments(ctx, "target", "one", "frozen")
	must(err)
	if len(rows) != 1 || rows[0].OwnerID != "one" || rows[0].Position.Sequence != 0 {
		t.Fatalf("invalid initial inventory: %+v", rows)
	}
	root := t.TempDir()
	for _, id := range []string{"one", "two"} {
		must(os.Mkdir(filepath.Join(root, id), 0700))
	}
	nodes := memoryClusterNodes{"source": {NodeID: "source", Role: "cluster", LastHeartbeatAt: time.Now()}, "target": {NodeID: "target", Role: "cluster", LastHeartbeatAt: time.Now()}}
	open := func(id string) *StorageReplica {
		cfg := &config.Config{}
		cfg.WebDAV.Directory = root
		cfg.Node.ID = id
		cfg.Node.Role = "cluster"
		cfg.Node.ForwardingSecret = "schedule-test-with-long-forwarding-secret"
		cfg.Node.ReplicaTimeout = 5 * time.Second
		cfg.Node.ReplicaInterval = 6 * time.Second
		dir, err := os.Open(t.TempDir())
		must(err)
		t.Cleanup(func() { dir.Close() })
		return &StorageReplica{cfg: cfg, owners: repo, nodes: nodes, directory: dir, logger: zap.NewNop(), recycle: &RecycleService{config: cfg, recycleRepo: emptyManifestRecycleRepository{}}}
	}
	source, target := open("source"), open("target")
	server := httptest.NewServer(source.Handler())
	defer server.Close()
	nodes["source"].AdvertiseURL = server.URL
	capture := &captureReplicaTransport{base: http.DefaultTransport}
	target.client = &http.Client{Transport: capture}
	source.EnableSignals(redis, repo)
	target.EnableSignals(redis, repository.NewPostgresStorageOwnerRepository(db, db))
	done := make(chan struct{})
	go func() { target.Run(ctx); close(done) }()
	published := make(chan struct{})
	go func() { source.publishHints(ctx); close(published) }()
	defer func() { cancel(); <-done; <-published }()
	waitFor := func(id string, seq int64, timeout time.Duration) {
		t.Helper()
		path := filepath.Join(target.directory.Name(), snapshotHash([]byte(id)))
		for deadline := time.Now().Add(timeout); time.Now().Before(deadline); {
			m, v := replicaManifestCurrent(path)
			if v != "" && m.Sequence == seq {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("%s did not reach sequence %d: %v", id, seq, capture.snapshot())
	}
	waitFor("two", 0, 4*time.Second)
	write := func(id string, n int, writer *repository.PostgresStorageOwnerRepository) {
		t.Helper()
		a, err := writer.Find(ctx, id)
		must(err)
		release, err := writer.Pin(ctx, id, a, true)
		must(err)
		defer release()
		must(os.WriteFile(filepath.Join(root, id, "file"), []byte(fmt.Sprint(n)), 0600))
	}
	for n := 1; n <= 4; n++ {
		write("one", n, repo)
	}
	waitFor("one", 4, 4*time.Second)
	if got := capture.snapshot(); len(got) != 3 || got[2].mode != "delta" {
		t.Fatalf("expected two baselines and one coalesced delta, got %v", got)
	}
	// Simulate an old source or a lost notification. Only periodic reconciliation
	// can detect this write. A duplicate hint must not trigger another transfer.
	must(redis.PublishReplicaHint(ctx, "target", target.ownerPseudonym("one")))
	write("two", 1, repository.NewPostgresStorageOwnerRepository(db, db))
	waitFor("two", 1, 8*time.Second)
	if got := capture.snapshot(); len(got) != 4 || got[3].mode != "delta" {
		t.Fatalf("unexpected fallback traffic %v", got)
	}
}
