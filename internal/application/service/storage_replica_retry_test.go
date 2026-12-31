package service

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type retryInventory struct {
	memoryStorageReplicaOwners
	rows []repository.StorageReplicaAssignment
}

func (i *retryInventory) ListReplicaAssignments(context.Context, string, ...string) ([]repository.StorageReplicaAssignment, error) {
	return i.rows, nil
}

type retryTransport struct {
	down, ready          bool
	dials, probes, other int
}

func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	status, body := http.StatusServiceUnavailable, ""
	switch {
	case req.URL.Host == "other":
		t.other++
	case req.URL.Path == "/api/v1/public/health/readiness":
		t.probes++
		if t.ready {
			status, body = http.StatusOK, `{"status":"ready"}`
		}
	default:
		t.dials++
		if t.down {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		}
		// A reachable source can still reject an individual snapshot.
		status = http.StatusConflict
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestReplicaSourceBackoff(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	cfg := &config.Config{}
	cfg.Node.ID = "target"
	cfg.Node.ReplicaInterval = 10 * time.Second
	cfg.Node.ReplicaTimeout = time.Second
	inv := &retryInventory{}
	add := func(source string, i int) {
		inv.rows = append(inv.rows, repository.StorageReplicaAssignment{
			OwnerID:                fmt.Sprintf("owner-%d", i),
			StorageOwnerAssignment: repository.StorageOwnerAssignment{NodeID: source, ReplicaNodeID: "target"},
		})
	}
	for i := range 650 {
		add("source", i)
		if i == 1 {
			add("other", 650)
		}
	}
	now := time.Now()
	nodes := memoryClusterNodes{
		"source": {Role: "cluster", AdvertiseURL: "http://source", LastHeartbeatAt: now},
		"other":  {Role: "cluster", AdvertiseURL: "http://other", LastHeartbeatAt: now},
	}
	transport := &retryTransport{down: true}
	core, logs := observer.New(zap.InfoLevel)
	s := &StorageReplica{cfg: cfg, nodes: nodes, owners: inv, client: &http.Client{Transport: transport}, directory: dir, logger: zap.New(core)}
	state := map[string]replicaSourceRetry{}
	run := func(sec int) {
		t.Helper()
		s.syncReplicas(context.Background(), state, now.Add(time.Duration(sec)*time.Second))
	}
	run(0)
	warnings := logs.FilterMessage("replica source unavailable").All()
	if len(warnings) != 1 || warnings[0].ContextMap()["deferred_owners"] != int64(650) ||
		transport.dials != 1 || transport.other != 1 || len(state) != 1 {
		t.Fatalf("expected one failed connection and one unaffected source: %+v %v %v", transport, warnings, state)
	}
	run(10)
	run(20)
	if transport.probes != 1 || transport.dials != 1 || transport.other != 3 {
		t.Fatalf("unexpected requests during backoff: %+v", transport)
	}
	run(30)
	run(70)
	run(120)
	if transport.probes != 3 || state["source"].delay != time.Minute || transport.other != 6 {
		t.Fatalf("backoff did not cap at one minute: %+v %v", transport, state)
	}

	// Re-read the inventory after reassignment. An expired heartbeat
	// suppresses even the readiness probe.
	inv.rows = inv.rows[:3]
	nodes["source"].LastHeartbeatAt = now.Add(-time.Minute)
	run(130)
	if transport.probes != 3 || transport.other != 7 {
		t.Fatal("stale source was contacted or other source skipped")
	}
	nodes["source"].LastHeartbeatAt = time.Now()
	transport.ready = true
	run(190)
	if transport.dials != 2 || len(state) != 1 || logs.FilterMessage("replica source ready").Len() != 0 {
		t.Fatal("a failed connection following readiness incorrectly cleared backoff")
	}
	transport.down = false
	run(250)
	if len(state) != 0 || transport.dials != 4 || transport.other != 9 || logs.FilterMessage("replica source ready").Len() != 1 {
		t.Fatalf("expected both owners retried after recovery, despite HTTP conflicts: %+v %v", transport, state)
	}
	delete(nodes, "source")
	run(260)
	if len(state) != 1 {
		t.Fatal("missing source did not trigger backoff")
	}
	inv.rows = nil
	run(270)
	if len(state) != 0 {
		t.Fatal("retained backoff for removed source")
	}
}
