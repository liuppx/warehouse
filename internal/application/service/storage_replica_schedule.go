package service

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
)

// ReplicaSignals carries best-effort hints. Only the inventory read from
// PostgreSQL may select owners and versions for a transfer.
type ReplicaSignals interface {
	PublishReplicaHint(context.Context, string, string) error
	WatchReplicaHints(context.Context, string, chan<- string)
}

type replicaHint struct{ target, owner string }

const replicaHintCapacity = 1024

func (s *StorageReplica) EnableSignals(signals ReplicaSignals, owners *repository.PostgresStorageOwnerRepository) {
	s.signals = signals
	s.outgoing = make(chan replicaHint, replicaHintCapacity)
	owners.SetReplicaNotifier(s.notifyWrite)
}

func (s *StorageReplica) notifyWrite(target, ownerID string) {
	select {
	case s.outgoing <- replicaHint{target, ownerID}:
	default: // The next inventory scan covers dropped hints.
	}
}

func (s *StorageReplica) publishHints(ctx context.Context) {
	var warnAfter time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case h := <-s.outgoing:
			send, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			err := s.signals.PublishReplicaHint(send, h.target, s.ownerPseudonym(h.owner))
			cancel()
			if err != nil && ctx.Err() == nil && time.Now().After(warnAfter) {
				s.logger.Warn("replica notification failed, relying on reconciliation")
				warnAfter = time.Now().Add(time.Minute)
			}
		}
	}
}

// One consumer serializes scheduled and signalled work, including source backoff.
// The periodic ticker is never reset by traffic.
func (s *StorageReplica) Run(ctx context.Context) {
	var hints chan string
	if s.signals != nil {
		hints = make(chan string, replicaHintCapacity)
		var workers sync.WaitGroup
		workers.Add(2)
		go func() { defer workers.Done(); s.publishHints(ctx) }()
		go func() { defer workers.Done(); s.signals.WatchReplicaHints(ctx, s.cfg.Node.ID, hints) }()
		defer workers.Wait()
	}
	retries := make(map[string]replicaSourceRetry)
	ticker := time.NewTicker(s.cfg.Node.ReplicaInterval)
	defer ticker.Stop()
	ids := make(map[string]string)
	reconcile := func() {
		rows := s.syncReplicas(ctx, retries, time.Now())
		if hints != nil {
			clear(ids)
			for _, row := range rows {
				ids[s.ownerPseudonym(row.OwnerID)] = row.OwnerID
			}
		}
	}
	reconcile()
	pending := make(map[string]bool)
	var flush <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			clear(pending)
			flush = nil
			reconcile()
		case key := <-hints:
			if id, ok := ids[key]; ok && len(pending) < replicaHintCapacity {
				pending[id] = true
				if flush == nil {
					flush = time.After(time.Second)
				}
			}
		case <-flush:
			batch := make([]string, 0, len(pending))
			for id := range pending {
				batch = append(batch, id)
			}
			clear(pending)
			flush = nil
			s.syncReplicas(ctx, retries, time.Now(), batch...)
		}
	}
}

// Do not skip an owner based on database state or a Redis message alone.
// A missing or invalid pointer, manifest or baseline must still reach recovery.
func (s *StorageReplica) replicaCurrent(a repository.StorageReplicaAssignment) bool {
	dir := filepath.Join(s.directory.Name(), snapshotHash([]byte(a.OwnerID)))
	if !privateSnapshotDirectory(dir) {
		return false
	}
	version := auditSnapshotHash(filepath.Join(dir, "current.v2"))
	if version == "" || version != snapshotVersionV2(a.OwnerID, a.StorageOwnerAssignment, a.Position) {
		return false
	}
	m, err := readSnapshotManifest(dir, version)
	return err == nil && validateReplicaManifestPosition(s.cfg.Node.ForwardingSecret, a.OwnerID, a.StorageOwnerAssignment, a.Position, m) == nil &&
		currentSnapshot(dir) == m.BaseArchiveVersion && validReplicaBaseline(dir, m.BaseArchiveVersion)
}

// Check the archive and digest metadata only. The rate-limited checksum
// audit remains responsible for reading archive and blob contents.
func validReplicaBaseline(dir, version string) bool {
	if !validSnapshotHash(version) || auditSnapshotHash(filepath.Join(dir, version+".sha256")) == "" {
		return false
	}
	info, err := os.Lstat(filepath.Join(dir, version+".tar"))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}
