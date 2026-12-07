package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yeying-community/warehouse/internal/application/service"
	"github.com/yeying-community/warehouse/internal/domain/cluster"
	"github.com/yeying-community/warehouse/internal/domain/replication"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/interface/http/middleware"
	"go.uber.org/zap"
)

type fakeHandlerPeerResolver struct {
	target          *service.ResolvedReplicationPeer
	targets         []*service.ResolvedReplicationPeer
	dispatch        *service.ResolvedReplicationPeer
	dispatchTargets []*service.ResolvedReplicationPeer
}

type fakeReplicationOutboxReader struct {
	expectedSource     string
	expectedTarget     string
	expectedGeneration *int64
	summary            *replication.OutboxStatus
	nextOutboxID       int64
}

func (r fakeReplicationOutboxReader) GetStatusSummary(_ context.Context, sourceNodeID, targetNodeID string, assignmentGeneration *int64) (*replication.OutboxStatus, error) {
	if sourceNodeID != r.expectedSource || targetNodeID != r.expectedTarget {
		return nil, fmt.Errorf("unexpected pair %s -> %s", sourceNodeID, targetNodeID)
	}
	if r.expectedGeneration != nil {
		if assignmentGeneration == nil || *assignmentGeneration != *r.expectedGeneration {
			return nil, fmt.Errorf("unexpected generation %#v", assignmentGeneration)
		}
	}
	return r.summary, nil
}

func (r fakeReplicationOutboxReader) GetNextOutboxID(_ context.Context, sourceNodeID, targetNodeID string, generation, afterID int64) (int64, error) {
	if sourceNodeID != r.expectedSource || targetNodeID != r.expectedTarget ||
		r.expectedGeneration == nil || generation != *r.expectedGeneration {
		return 0, fmt.Errorf("unexpected outbox stream %s -> %s generation %d", sourceNodeID, targetNodeID, generation)
	}
	if r.nextOutboxID <= afterID {
		return 0, replication.ErrOutboxEventNotFound
	}
	return r.nextOutboxID, nil
}

type fakeReplicationOffsetReader struct {
	expectedSource string
	expectedTarget string
	offset         *replication.Offset
	err            error
}

func (r fakeReplicationOffsetReader) Get(_ context.Context, sourceNodeID, targetNodeID string) (*replication.Offset, error) {
	if sourceNodeID != r.expectedSource || targetNodeID != r.expectedTarget {
		return nil, fmt.Errorf("unexpected pair %s -> %s", sourceNodeID, targetNodeID)
	}
	return r.offset, r.err
}

func (r fakeReplicationOffsetReader) Upsert(_ context.Context, _ *replication.Offset) error {
	return nil
}

type fakeReconcileStore struct {
	mu        sync.Mutex
	latestJob *replication.ReconcileJob
	items     []*replication.ReconcileItem
	jobs      []*replication.ReconcileJob
}

func (s *fakeReconcileStore) CreateJob(_ context.Context, job *replication.ReconcileJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	job.ID = int64(len(s.jobs) + 1)
	now := time.Now()
	job.CreatedAt = now
	job.UpdatedAt = now
	s.latestJob = &replication.ReconcileJob{
		ID:                   job.ID,
		SourceNodeID:         job.SourceNodeID,
		TargetNodeID:         job.TargetNodeID,
		AssignmentGeneration: job.AssignmentGeneration,
		WatermarkOutboxID:    job.WatermarkOutboxID,
		Status:               job.Status,
		ScannedItems:         job.ScannedItems,
		PendingItems:         job.PendingItems,
		StartedAt:            job.StartedAt,
		CreatedAt:            job.CreatedAt,
		UpdatedAt:            job.UpdatedAt,
	}
	s.jobs = append(s.jobs, s.latestJob)
	return nil
}

func (s *fakeReconcileStore) ReplaceItems(_ context.Context, _ int64, items []*replication.ReconcileItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.items = append([]*replication.ReconcileItem(nil), items...)
	return nil
}

func (s *fakeReconcileStore) UpdateJobResult(_ context.Context, jobID int64, status string, scannedItems, pendingItems int64, completedAt *time.Time, lastError *string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var target *replication.ReconcileJob
	for _, job := range s.jobs {
		if job != nil && job.ID == jobID {
			target = job
			break
		}
	}
	if target == nil {
		return replication.ErrReconcileJobNotFound
	}
	target.Status = status
	target.ScannedItems = scannedItems
	target.PendingItems = pendingItems
	target.CompletedAt = completedAt
	target.LastError = lastError
	s.latestJob = target
	return nil
}

func (s *fakeReconcileStore) GetLatestJob(_ context.Context, sourceNodeID, targetNodeID string) (*replication.ReconcileJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.latestJob == nil {
		return nil, replication.ErrReconcileJobNotFound
	}
	if s.latestJob.SourceNodeID != sourceNodeID || s.latestJob.TargetNodeID != targetNodeID {
		return nil, fmt.Errorf("unexpected pair %s -> %s", sourceNodeID, targetNodeID)
	}
	return s.latestJob, nil
}

func (s *fakeReconcileStore) GetLatestUnfinishedJob(_ context.Context, sourceNodeID, targetNodeID string, assignmentGeneration *int64) (*replication.ReconcileJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := len(s.jobs) - 1; i >= 0; i-- {
		job := s.jobs[i]
		if job == nil {
			continue
		}
		if job.SourceNodeID != sourceNodeID || job.TargetNodeID != targetNodeID {
			continue
		}
		if job.Status != replication.ReconcileJobStatusRunning {
			continue
		}
		if !sameOptionalInt64(job.AssignmentGeneration, assignmentGeneration) {
			continue
		}
		return job, nil
	}
	return nil, replication.ErrReconcileJobNotFound
}

func (s *fakeReconcileStore) ListPendingItems(_ context.Context, _ int64, limit int) ([]*replication.ReconcileItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.items) == 0 {
		return nil, nil
	}
	if limit <= 0 || limit > len(s.items) {
		limit = len(s.items)
	}
	pending := make([]*replication.ReconcileItem, 0, limit)
	for _, item := range s.items {
		if item.State == "" || item.State == replication.ReconcileItemStatePending {
			pending = append(pending, item)
		}
		if len(pending) >= limit {
			break
		}
	}
	return pending, nil
}

func (s *fakeReconcileStore) UpdateItemsState(_ context.Context, itemIDs []int64, state string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(itemIDs) == 0 {
		return nil
	}
	idSet := make(map[int64]struct{}, len(itemIDs))
	for _, id := range itemIDs {
		idSet[id] = struct{}{}
	}
	for _, item := range s.items {
		if _, ok := idSet[item.ID]; ok {
			item.State = state
		}
	}
	return nil
}

func (s *fakeReconcileStore) CountPendingItems(_ context.Context, _ int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var count int64
	for _, item := range s.items {
		if item.State == "" || item.State == replication.ReconcileItemStatePending {
			count++
		}
	}
	return count, nil
}

func sameOptionalInt64(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

type fakeReconcileScanner struct {
	items []*replication.ReconcileItem
	err   error
}

func (s fakeReconcileScanner) Scan(_ context.Context) ([]*replication.ReconcileItem, error) {
	if s.err != nil {
		return nil, s.err
	}
	return append([]*replication.ReconcileItem(nil), s.items...), nil
}

type observedReconcileScanner struct {
	delay     time.Duration
	mu        sync.Mutex
	active    int
	maxActive int
}

func (s *observedReconcileScanner) Scan(ctx context.Context) ([]*replication.ReconcileItem, error) {
	s.mu.Lock()
	s.active++
	if s.active > s.maxActive {
		s.maxActive = s.active
	}
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.active--
		s.mu.Unlock()
	}()

	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, nil
	}
}

func (s *observedReconcileScanner) MaxActive() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxActive
}

func (r fakeHandlerPeerResolver) ResolveTarget(context.Context) (*service.ResolvedReplicationPeer, error) {
	peers, _ := r.ResolveTargets(context.Background())
	if len(peers) == 0 {
		return nil, nil
	}
	return peers[0], nil
}

func (r fakeHandlerPeerResolver) ResolveDispatchTarget(context.Context) (*service.ResolvedReplicationPeer, error) {
	peers, _ := r.ResolveDispatchTargets(context.Background())
	if len(peers) == 0 {
		return nil, nil
	}
	return peers[0], nil
}

func (r fakeHandlerPeerResolver) ResolveTargets(context.Context) ([]*service.ResolvedReplicationPeer, error) {
	if len(r.targets) > 0 {
		return append([]*service.ResolvedReplicationPeer(nil), r.targets...), nil
	}
	if r.target == nil {
		return nil, nil
	}
	return []*service.ResolvedReplicationPeer{r.target}, nil
}

func (r fakeHandlerPeerResolver) ResolveDispatchTargets(context.Context) ([]*service.ResolvedReplicationPeer, error) {
	if len(r.dispatchTargets) > 0 {
		return append([]*service.ResolvedReplicationPeer(nil), r.dispatchTargets...), nil
	}
	if r.dispatch != nil {
		return []*service.ResolvedReplicationPeer{r.dispatch}, nil
	}
	return r.ResolveTargets(context.Background())
}

func (r fakeHandlerPeerResolver) ResolveByNodeID(_ context.Context, nodeID string, _ bool) (*service.ResolvedReplicationPeer, error) {
	nodeID = strings.TrimSpace(nodeID)
	for _, peer := range r.dispatchTargets {
		if peer != nil && strings.EqualFold(strings.TrimSpace(peer.NodeID), nodeID) {
			return peer, nil
		}
	}
	if r.dispatch != nil && strings.EqualFold(strings.TrimSpace(r.dispatch.NodeID), nodeID) {
		return r.dispatch, nil
	}
	for _, peer := range r.targets {
		if peer != nil && strings.EqualFold(strings.TrimSpace(peer.NodeID), nodeID) {
			return peer, nil
		}
	}
	if r.target != nil && strings.EqualFold(strings.TrimSpace(r.target.NodeID), nodeID) {
		return r.target, nil
	}
	if strings.TrimSpace(nodeID) == "" {
		return nil, nil
	}
	return &service.ResolvedReplicationPeer{NodeID: nodeID, Source: "explicit"}, nil
}

func TestInternalReplicationHandleStatusActive(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-a"
	cfg.Node.Role = "active"
	cfg.Replication.Enabled = true

	lastOutboxID := int64(12)
	lastDispatched := int64(11)
	lastApplied := int64(9)
	lastFailed := int64(10)
	lastFailureAttempt := 3
	oldestPending := time.Now().Add(-2 * time.Minute)
	nextRetryAt := time.Now().Add(30 * time.Second)
	lastError := "peer returned 500"
	generation := int64(60)
	assignmentLastJobID := int64(77)
	assignmentFailureCount := 2
	assignmentNextRetryAt := time.Now().Add(45 * time.Second)
	assignmentLastError := "scan failed"
	assignmentLeaseUntil := time.Now().Add(time.Minute)
	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		fakeReplicationOutboxReader{
			expectedSource:     "node-a",
			expectedTarget:     "node-b",
			expectedGeneration: &generation,
			summary: &replication.OutboxStatus{
				PendingEvents:          3,
				FailedEvents:           1,
				LastOutboxID:           &lastOutboxID,
				LastDispatchedOutboxID: &lastDispatched,
				OldestPendingCreatedAt: &oldestPending,
				LastFailedOutboxID:     &lastFailed,
				LastFailureAttempt:     &lastFailureAttempt,
				NextRetryAt:            &nextRetryAt,
				LastError:              &lastError,
			},
		},
		fakeReplicationOffsetReader{
			expectedSource: "node-a",
			expectedTarget: "node-b",
			offset: &replication.Offset{
				SourceNodeID:        "node-a",
				TargetNodeID:        "node-b",
				LastAppliedOutboxID: lastApplied,
			},
		},
		nil,
		nil,
		fakeHandlerPeerResolver{
			target: &service.ResolvedReplicationPeer{
				NodeID:               "node-b",
				BaseURL:              "https://standby.internal",
				Source:               "assignment+registry",
				AssignmentGeneration: &generation,
				Healthy:              true,
				LastHeartbeatAt:      timePointer(time.Now()),
			},
		},
		&fakeHandlerAssignmentRepository{
			pairAssignments: map[string]*cluster.ReplicationAssignment{
				"node-a->node-b": {
					ActiveNodeID:       "node-a",
					StandbyNodeID:      "node-b",
					State:              cluster.AssignmentStateReconciling,
					Generation:         generation,
					LeaseExpiresAt:     &assignmentLeaseUntil,
					LastReconcileJobID: &assignmentLastJobID,
					LastError:          &assignmentLastError,
					FailureCount:       assignmentFailureCount,
					NextRetryAt:        &assignmentNextRetryAt,
				},
			},
		},
	)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/replication/status", nil)
	recorder := httptest.NewRecorder()

	handler.HandleStatus(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", recorder.Code)
	}

	var resp internalReplicationStatusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Node.ID != "node-a" || resp.Node.Role != "active" {
		t.Fatalf("unexpected node payload: %#v", resp.Node)
	}
	if resp.Replication.State != "retrying" {
		t.Fatalf("unexpected replication state: %#v", resp.Replication)
	}
	if !resp.Replication.WorkerEnabled {
		t.Fatalf("expected worker to be enabled: %#v", resp.Replication)
	}
	if resp.Replication.ResolvedPeerNodeID != "node-b" || resp.Replication.ResolvedPeerBaseURL != "https://standby.internal" {
		t.Fatalf("unexpected resolved peer payload: %#v", resp.Replication)
	}
	if resp.Replication.LastOutboxID == nil || *resp.Replication.LastOutboxID != lastOutboxID {
		t.Fatalf("unexpected last outbox id: %#v", resp.Replication.LastOutboxID)
	}
	if resp.Replication.PendingEvents == nil || *resp.Replication.PendingEvents != 3 {
		t.Fatalf("unexpected pending events: %#v", resp.Replication.PendingEvents)
	}
	if resp.Replication.FailedEvents == nil || *resp.Replication.FailedEvents != 1 {
		t.Fatalf("unexpected failed events: %#v", resp.Replication.FailedEvents)
	}
	if resp.Replication.LastDispatchedOutboxID == nil || *resp.Replication.LastDispatchedOutboxID != lastDispatched {
		t.Fatalf("unexpected last dispatched id: %#v", resp.Replication.LastDispatchedOutboxID)
	}
	if resp.Replication.LastAppliedOutboxID == nil || *resp.Replication.LastAppliedOutboxID != lastApplied {
		t.Fatalf("unexpected last applied id: %#v", resp.Replication.LastAppliedOutboxID)
	}
	if resp.Replication.LastFailedOutboxID == nil || *resp.Replication.LastFailedOutboxID != lastFailed {
		t.Fatalf("unexpected last failed id: %#v", resp.Replication.LastFailedOutboxID)
	}
	if resp.Replication.LastFailureAttempt == nil || *resp.Replication.LastFailureAttempt != lastFailureAttempt {
		t.Fatalf("unexpected last failure attempt: %#v", resp.Replication.LastFailureAttempt)
	}
	if resp.Replication.NextRetryAt == nil || !resp.Replication.NextRetryAt.Equal(nextRetryAt) {
		t.Fatalf("unexpected next retry at: %#v", resp.Replication.NextRetryAt)
	}
	if resp.Replication.LastError == nil || *resp.Replication.LastError != lastError {
		t.Fatalf("unexpected last error: %#v", resp.Replication.LastError)
	}
	if resp.Replication.AssignmentState != cluster.AssignmentStateReconciling {
		t.Fatalf("unexpected assignment state: %#v", resp.Replication.AssignmentState)
	}
	if resp.Replication.AssignmentGeneration == nil || *resp.Replication.AssignmentGeneration != generation {
		t.Fatalf("unexpected assignment generation: %#v", resp.Replication.AssignmentGeneration)
	}
	if resp.Replication.AssignmentLeaseUntil == nil || !resp.Replication.AssignmentLeaseUntil.Equal(assignmentLeaseUntil) {
		t.Fatalf("unexpected assignment lease: %#v", resp.Replication.AssignmentLeaseUntil)
	}
	if resp.Replication.AssignmentLastJobID == nil || *resp.Replication.AssignmentLastJobID != assignmentLastJobID {
		t.Fatalf("unexpected assignment last job id: %#v", resp.Replication.AssignmentLastJobID)
	}
	if resp.Replication.AssignmentFailureCount == nil || *resp.Replication.AssignmentFailureCount != assignmentFailureCount {
		t.Fatalf("unexpected assignment failure count: %#v", resp.Replication.AssignmentFailureCount)
	}
	if resp.Replication.AssignmentNextRetryAt == nil || !resp.Replication.AssignmentNextRetryAt.Equal(assignmentNextRetryAt) {
		t.Fatalf("unexpected assignment next retry: %#v", resp.Replication.AssignmentNextRetryAt)
	}
	if resp.Replication.AssignmentLastError == nil || *resp.Replication.AssignmentLastError != assignmentLastError {
		t.Fatalf("unexpected assignment last error: %#v", resp.Replication.AssignmentLastError)
	}
	if resp.Replication.LagSeconds == nil || *resp.Replication.LagSeconds < 60 {
		t.Fatalf("expected positive lag seconds, got %#v", resp.Replication.LagSeconds)
	}
	if !containsNote(resp.Replication.Notes, "assignment is reconciling") {
		t.Fatalf("expected reconciling note, got %#v", resp.Replication.Notes)
	}
}

func TestInternalReplicationHandleStatusStandbyUsesReversePair(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-b"
	cfg.Node.Role = "standby"
	cfg.Replication.Enabled = true

	lastOutboxID := int64(42)
	lastDispatched := int64(42)
	lastApplied := int64(42)
	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		fakeReplicationOutboxReader{
			expectedSource: "node-a",
			expectedTarget: "node-b",
			summary: &replication.OutboxStatus{
				PendingEvents:          0,
				FailedEvents:           0,
				LastOutboxID:           &lastOutboxID,
				LastDispatchedOutboxID: &lastDispatched,
			},
		},
		fakeReplicationOffsetReader{
			expectedSource: "node-a",
			expectedTarget: "node-b",
			offset: &replication.Offset{
				SourceNodeID:        "node-a",
				TargetNodeID:        "node-b",
				LastAppliedOutboxID: lastApplied,
			},
		},
		nil,
		nil,
		fakeHandlerPeerResolver{
			target: &service.ResolvedReplicationPeer{
				NodeID:          "node-a",
				BaseURL:         "https://active.internal",
				Source:          "assignment+registry",
				Healthy:         true,
				LastHeartbeatAt: timePointer(time.Now()),
			},
		},
	)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/replication/status", nil)
	recorder := httptest.NewRecorder()

	handler.HandleStatus(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", recorder.Code)
	}

	var resp internalReplicationStatusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Replication.State != "caught_up" {
		t.Fatalf("unexpected replication state: %#v", resp.Replication)
	}
	if resp.Replication.LastAppliedOutboxID == nil || *resp.Replication.LastAppliedOutboxID != lastApplied {
		t.Fatalf("unexpected last applied id: %#v", resp.Replication.LastAppliedOutboxID)
	}
	if resp.Replication.LastOutboxID == nil || *resp.Replication.LastOutboxID != lastOutboxID {
		t.Fatalf("unexpected last outbox id: %#v", resp.Replication.LastOutboxID)
	}
	if resp.Replication.WorkerEnabled {
		t.Fatalf("standby should not report worker enabled: %#v", resp.Replication)
	}
}

func TestInternalReplicationHandleStatusActiveUsesRequestedTargetNodeID(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-a"
	cfg.Node.Role = "active"
	cfg.Replication.Enabled = true

	lastOutboxID := int64(22)
	lastApplied := int64(20)
	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		fakeReplicationOutboxReader{
			expectedSource: "node-a",
			expectedTarget: "node-c",
			summary: &replication.OutboxStatus{
				PendingEvents: 0,
				FailedEvents:  0,
				LastOutboxID:  &lastOutboxID,
			},
		},
		fakeReplicationOffsetReader{
			expectedSource: "node-a",
			expectedTarget: "node-c",
			offset: &replication.Offset{
				SourceNodeID:        "node-a",
				TargetNodeID:        "node-c",
				LastAppliedOutboxID: lastApplied,
			},
		},
		nil,
		nil,
		fakeHandlerPeerResolver{
			targets: []*service.ResolvedReplicationPeer{
				{
					NodeID:               "node-b",
					BaseURL:              "https://standby-b.internal",
					Source:               "assignment+registry",
					AssignmentGeneration: int64Pointer(3),
				},
				{
					NodeID:               "node-c",
					BaseURL:              "https://standby-c.internal",
					Source:               "assignment+registry",
					AssignmentGeneration: int64Pointer(4),
				},
			},
		},
	)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/replication/status?targetNodeId=node-c", nil)
	recorder := httptest.NewRecorder()

	handler.HandleStatus(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", recorder.Code)
	}

	var resp internalReplicationStatusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Replication.ResolvedPeerNodeID != "node-c" {
		t.Fatalf("expected requested target node-c, got %#v", resp.Replication)
	}
	if resp.Replication.ResolvedGeneration == nil || *resp.Replication.ResolvedGeneration != 4 {
		t.Fatalf("expected generation 4, got %#v", resp.Replication.ResolvedGeneration)
	}
	if resp.Replication.LastAppliedOutboxID == nil || *resp.Replication.LastAppliedOutboxID != lastApplied {
		t.Fatalf("unexpected last applied id: %#v", resp.Replication.LastAppliedOutboxID)
	}
}

func TestInternalReplicationHandleStatusStandbyBootstrapRequired(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-b"
	cfg.Node.Role = "standby"
	cfg.Replication.Enabled = true

	lastOutboxID := int64(5)
	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		fakeReplicationOutboxReader{
			expectedSource: "node-a",
			expectedTarget: "node-b",
			summary: &replication.OutboxStatus{
				PendingEvents: 1,
				FailedEvents:  0,
				LastOutboxID:  &lastOutboxID,
			},
		},
		fakeReplicationOffsetReader{
			expectedSource: "node-a",
			expectedTarget: "node-b",
			err:            replication.ErrOffsetNotFound,
		},
		nil,
		nil,
		fakeHandlerPeerResolver{
			target: &service.ResolvedReplicationPeer{
				NodeID:          "node-a",
				BaseURL:         "https://active.internal",
				Source:          "assignment+registry",
				Healthy:         true,
				LastHeartbeatAt: timePointer(time.Now()),
			},
		},
	)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/replication/status", nil)
	recorder := httptest.NewRecorder()

	handler.HandleStatus(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", recorder.Code)
	}

	var resp internalReplicationStatusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Replication.State != "bootstrap_required" {
		t.Fatalf("unexpected replication state: %#v", resp.Replication)
	}
	if resp.Replication.LastAppliedOutboxID != nil {
		t.Fatalf("expected no applied offset yet: %#v", resp.Replication.LastAppliedOutboxID)
	}
}

func TestInternalReplicationHandleBootstrapMarkWithExplicitOutboxID(t *testing.T) {
	offsets := newMemoryReplicationOffsetStore()
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-b"
	cfg.Node.Role = "standby"
	cfg.Replication.Enabled = true

	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		fakeReplicationOutboxReader{
			expectedSource: "node-a",
			expectedTarget: "node-b",
			summary:        &replication.OutboxStatus{},
		},
		offsets,
		nil,
		nil,
		nil,
	)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/replication/bootstrap/mark", bytes.NewBufferString(`{"outboxId":7}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Warehouse-Node-Id", "node-a")
	req.Header.Set("X-Warehouse-Assignment-Generation", "1")
	recorder := httptest.NewRecorder()

	handler.HandleBootstrapMark(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", recorder.Code, recorder.Body.String())
	}

	var resp internalReplicationBootstrapMarkResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !resp.Success || resp.LastAppliedOutboxID != 7 || resp.UsedCurrentOutboxID {
		t.Fatalf("unexpected bootstrap response: %#v", resp)
	}

	offset, err := offsets.Get(context.Background(), "node-a", "node-b")
	if err != nil {
		t.Fatalf("expected offset to exist: %v", err)
	}
	if offset.LastAppliedOutboxID != 7 {
		t.Fatalf("unexpected offset: %#v", offset)
	}
}

func TestInternalReplicationHandleBootstrapMarkUsesCurrentLastOutboxID(t *testing.T) {
	offsets := newMemoryReplicationOffsetStore()
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-b"
	cfg.Node.Role = "standby"
	cfg.Replication.Enabled = true

	lastOutboxID := int64(11)
	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		fakeReplicationOutboxReader{
			expectedSource: "node-a",
			expectedTarget: "node-b",
			summary: &replication.OutboxStatus{
				LastOutboxID: &lastOutboxID,
			},
		},
		offsets,
		nil,
		nil,
		nil,
	)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/replication/bootstrap/mark", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Warehouse-Node-Id", "node-a")
	req.Header.Set("X-Warehouse-Assignment-Generation", "1")
	recorder := httptest.NewRecorder()

	handler.HandleBootstrapMark(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", recorder.Code, recorder.Body.String())
	}

	var resp internalReplicationBootstrapMarkResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !resp.UsedCurrentOutboxID || resp.LastAppliedOutboxID != 11 {
		t.Fatalf("unexpected bootstrap response: %#v", resp)
	}
}

func TestInternalReplicationHandleBootstrapMarkRejectsBackwardOffset(t *testing.T) {
	offsets := newMemoryReplicationOffsetStore()
	offsets.offsets["node-a->node-b"] = &replication.Offset{
		SourceNodeID:        "node-a",
		TargetNodeID:        "node-b",
		LastAppliedOutboxID: 9,
		LastAppliedAt:       time.Now(),
		UpdatedAt:           time.Now(),
	}
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-b"
	cfg.Node.Role = "standby"
	cfg.Replication.Enabled = true

	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		fakeReplicationOutboxReader{
			expectedSource: "node-a",
			expectedTarget: "node-b",
			summary:        &replication.OutboxStatus{},
		},
		offsets,
		nil,
		nil,
		nil,
	)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/replication/bootstrap/mark", bytes.NewBufferString(`{"outboxId":8}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Warehouse-Node-Id", "node-a")
	req.Header.Set("X-Warehouse-Assignment-Generation", "1")
	recorder := httptest.NewRecorder()

	handler.HandleBootstrapMark(recorder, req)

	if recorder.Code != http.StatusConflict {
		t.Fatalf("expected status 409, got %d: %s", recorder.Code, recorder.Body.String())
	}

	offset, err := offsets.Get(context.Background(), "node-a", "node-b")
	if err != nil {
		t.Fatalf("expected offset to still exist: %v", err)
	}
	if offset.LastAppliedOutboxID != 9 {
		t.Fatalf("offset should not move backwards: %#v", offset)
	}
}

func TestInternalReplicationHandleBootstrapMarkAllowsGenerationFenceReset(t *testing.T) {
	offsetGeneration := int64(1)
	offsets := newMemoryReplicationOffsetStore()
	offsets.offsets["node-a->node-b"] = &replication.Offset{
		SourceNodeID:         "node-a",
		TargetNodeID:         "node-b",
		AssignmentGeneration: &offsetGeneration,
		LastAppliedOutboxID:  9,
		LastAppliedAt:        time.Now(),
		UpdatedAt:            time.Now(),
	}
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-b"
	cfg.Node.Role = "standby"
	cfg.Replication.Enabled = true

	assignmentGeneration := int64(2)
	assignments := &fakeHandlerAssignmentRepository{
		standbyAssignments: map[string]*cluster.ReplicationAssignment{
			"node-b": {
				ActiveNodeID:   "node-a",
				StandbyNodeID:  "node-b",
				State:          cluster.AssignmentStateReplicating,
				Generation:     assignmentGeneration,
				LeaseExpiresAt: timePointer(time.Now().UTC().Add(time.Minute)),
			},
		},
	}

	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		fakeReplicationOutboxReader{
			expectedSource: "node-a",
			expectedTarget: "node-b",
			summary:        &replication.OutboxStatus{},
		},
		offsets,
		nil,
		nil,
		nil,
		assignments,
	)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/replication/bootstrap/mark", bytes.NewBufferString(`{"outboxId":12}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Warehouse-Node-Id", "node-a")
	req.Header.Set("X-Warehouse-Assignment-Generation", "2")
	recorder := httptest.NewRecorder()

	handler.HandleBootstrapMark(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", recorder.Code, recorder.Body.String())
	}

	offset, err := offsets.Get(context.Background(), "node-a", "node-b")
	if err != nil {
		t.Fatalf("expected offset to exist: %v", err)
	}
	if offset.AssignmentGeneration == nil || *offset.AssignmentGeneration != 2 {
		t.Fatalf("expected offset generation to advance, got %#v", offset.AssignmentGeneration)
	}
	if offset.LastAppliedOutboxID != 12 {
		t.Fatalf("expected offset to be re-based to 12, got %#v", offset)
	}
}

func TestInternalReplicationHandleReconcileStart(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-a"
	cfg.Node.Role = "active"
	cfg.Replication.Enabled = true

	lastOutboxID := int64(15)
	generation := int64(6)
	reconcileStore := &fakeReconcileStore{}
	assignments := &fakeHandlerAssignmentRepository{
		pairAssignments: map[string]*cluster.ReplicationAssignment{
			"node-a->node-b": {
				ActiveNodeID:   "node-a",
				StandbyNodeID:  "node-b",
				State:          cluster.AssignmentStatePending,
				Generation:     generation,
				LeaseExpiresAt: timePointer(time.Now().UTC().Add(time.Minute)),
			},
		},
	}
	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		fakeReplicationOutboxReader{
			expectedSource: "node-a",
			expectedTarget: "node-b",
			summary: &replication.OutboxStatus{
				LastOutboxID: &lastOutboxID,
			},
		},
		nil,
		reconcileStore,
		fakeReconcileScanner{
			items: []*replication.ReconcileItem{
				{Path: "/history", IsDir: true, State: replication.ReconcileItemStatePending},
				{Path: "/history/a.txt", IsDir: false, State: replication.ReconcileItemStatePending},
			},
		},
		fakeHandlerPeerResolver{
			target: &service.ResolvedReplicationPeer{
				NodeID:               "node-b",
				AssignmentGeneration: &generation,
			},
		},
		assignments,
	)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/replication/reconcile/start", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.HandleReconcileStart(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", recorder.Code, recorder.Body.String())
	}

	var startResp internalReconcileStartResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &startResp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !startResp.Success || startResp.Status != replication.ReconcileJobStatusReady {
		t.Fatalf("unexpected start response: %#v", startResp)
	}
	if startResp.WatermarkOutboxID != 15 || startResp.ScannedItems != 2 || startResp.PendingItems != 2 {
		t.Fatalf("unexpected reconcile counters: %#v", startResp)
	}
	if len(reconcileStore.items) != 2 {
		t.Fatalf("expected 2 reconcile items, got %d", len(reconcileStore.items))
	}
	if len(assignments.updateCalls) != 2 {
		t.Fatalf("expected 2 assignment state updates, got %d", len(assignments.updateCalls))
	}
	if assignments.updateCalls[0].State != cluster.AssignmentStateReconciling {
		t.Fatalf("expected first assignment update to be reconciling, got %#v", assignments.updateCalls[0])
	}
	if assignments.updateCalls[1].State != cluster.AssignmentStateReplicating {
		t.Fatalf("expected final assignment update to be replicating, got %#v", assignments.updateCalls[1])
	}
	assignment := assignments.pairAssignments["node-a->node-b"]
	if assignment == nil {
		t.Fatalf("expected assignment to be persisted")
	}
	if assignment.State != cluster.AssignmentStateReplicating {
		t.Fatalf("unexpected final assignment state: %#v", assignment)
	}
	if assignment.LastReconcileJobID == nil || *assignment.LastReconcileJobID != 1 {
		t.Fatalf("unexpected final assignment reconcile job: %#v", assignment.LastReconcileJobID)
	}
	if assignment.LastError != nil {
		t.Fatalf("expected final assignment error to be cleared, got %#v", assignment.LastError)
	}

	statusReq := httptest.NewRequest(http.MethodGet, "/api/v1/internal/replication/status", nil)
	statusRecorder := httptest.NewRecorder()
	handler.HandleStatus(statusRecorder, statusReq)
	if statusRecorder.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", statusRecorder.Code, statusRecorder.Body.String())
	}

	var statusResp internalReplicationStatusResponse
	if err := json.Unmarshal(statusRecorder.Body.Bytes(), &statusResp); err != nil {
		t.Fatalf("unmarshal status response: %v", err)
	}
	if statusResp.Reconcile == nil || statusResp.Reconcile.Status != replication.ReconcileJobStatusReady {
		t.Fatalf("expected reconcile status ready, got %#v", statusResp.Reconcile)
	}
}

func TestInternalReplicationHandleReconcileStartAutoBootstrapsWatermark(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-a"
	cfg.Node.Role = "active"
	cfg.Replication.Enabled = true
	cfg.WebDAV.Directory = t.TempDir()

	lastOutboxID := int64(15)
	generation := int64(6)
	reconcileStore := &fakeReconcileStore{}
	assignments := &fakeHandlerAssignmentRepository{
		pairAssignments: map[string]*cluster.ReplicationAssignment{
			"node-a->node-b": {
				ActiveNodeID:   "node-a",
				StandbyNodeID:  "node-b",
				State:          cluster.AssignmentStatePending,
				Generation:     generation,
				LeaseExpiresAt: timePointer(time.Now().UTC().Add(time.Minute)),
			},
		},
	}

	var reconcileRequests int
	var bootstrapRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/internal/replication/reconcile/apply-batch":
			reconcileRequests++
			if got := r.Header.Get(middleware.InternalAssignmentGenerationHeader); got != "6" {
				t.Fatalf("unexpected reconcile generation header: %q", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"applied":1}`))
		case "/api/v1/internal/replication/bootstrap/mark":
			bootstrapRequests++
			if got := r.Header.Get(middleware.InternalAssignmentGenerationHeader); got != "6" {
				t.Fatalf("unexpected bootstrap generation header: %q", got)
			}
			var req internalReplicationBootstrapMarkRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode bootstrap request: %v", err)
			}
			if req.OutboxID == nil || *req.OutboxID != 15 {
				t.Fatalf("unexpected bootstrap outbox id: %#v", req.OutboxID)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"lastAppliedOutboxId":15}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		fakeReplicationOutboxReader{
			expectedSource: "node-a",
			expectedTarget: "node-b",
			summary: &replication.OutboxStatus{
				LastOutboxID: &lastOutboxID,
			},
		},
		nil,
		reconcileStore,
		fakeReconcileScanner{
			items: []*replication.ReconcileItem{
				{ID: 1, Path: "/history", IsDir: true, State: replication.ReconcileItemStatePending},
			},
		},
		fakeHandlerPeerResolver{
			target: &service.ResolvedReplicationPeer{
				NodeID:               "node-b",
				AssignmentGeneration: &generation,
			},
			dispatch: &service.ResolvedReplicationPeer{
				NodeID:               "node-b",
				BaseURL:              server.URL,
				AssignmentGeneration: &generation,
			},
		},
		assignments,
	)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/replication/reconcile/start", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.HandleReconcileStart(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", recorder.Code, recorder.Body.String())
	}
	if reconcileRequests != 1 {
		t.Fatalf("expected 1 reconcile apply request, got %d", reconcileRequests)
	}
	if bootstrapRequests != 1 {
		t.Fatalf("expected 1 bootstrap mark request, got %d", bootstrapRequests)
	}
	if len(assignments.updateCalls) != 2 {
		t.Fatalf("expected 2 assignment updates, got %d", len(assignments.updateCalls))
	}
	if assignments.updateCalls[1].State != cluster.AssignmentStateReplicating {
		t.Fatalf("expected final assignment state to be replicating, got %#v", assignments.updateCalls[1])
	}
}

func TestInternalReplicationHandleReconcileStartPersistsAssignmentError(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-a"
	cfg.Node.Role = "active"
	cfg.Replication.Enabled = true

	lastOutboxID := int64(15)
	generation := int64(6)
	reconcileStore := &fakeReconcileStore{}
	assignments := &fakeHandlerAssignmentRepository{
		pairAssignments: map[string]*cluster.ReplicationAssignment{
			"node-a->node-b": {
				ActiveNodeID:   "node-a",
				StandbyNodeID:  "node-b",
				State:          cluster.AssignmentStatePending,
				Generation:     generation,
				LeaseExpiresAt: timePointer(time.Now().UTC().Add(time.Minute)),
			},
		},
	}
	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		fakeReplicationOutboxReader{
			expectedSource: "node-a",
			expectedTarget: "node-b",
			summary: &replication.OutboxStatus{
				LastOutboxID: &lastOutboxID,
			},
		},
		nil,
		reconcileStore,
		fakeReconcileScanner{
			err: fmt.Errorf("scan failed"),
		},
		fakeHandlerPeerResolver{
			target: &service.ResolvedReplicationPeer{
				NodeID:               "node-b",
				AssignmentGeneration: &generation,
			},
		},
		assignments,
	)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/replication/reconcile/start", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.HandleReconcileStart(recorder, req)

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("expected status 500, got %d: %s", recorder.Code, recorder.Body.String())
	}
	if reconcileStore.latestJob == nil || reconcileStore.latestJob.Status != replication.ReconcileJobStatusFailed {
		t.Fatalf("expected failed reconcile job, got %#v", reconcileStore.latestJob)
	}
	if len(assignments.updateCalls) != 2 {
		t.Fatalf("expected 2 assignment updates, got %d", len(assignments.updateCalls))
	}
	assignment := assignments.pairAssignments["node-a->node-b"]
	if assignment == nil {
		t.Fatalf("expected assignment to exist")
	}
	if assignment.State != cluster.AssignmentStateError {
		t.Fatalf("expected assignment to move to error on failure, got %#v", assignment)
	}
	if assignment.LastReconcileJobID == nil || *assignment.LastReconcileJobID != 1 {
		t.Fatalf("unexpected assignment reconcile job id: %#v", assignment.LastReconcileJobID)
	}
	if assignment.LastError == nil || !strings.Contains(*assignment.LastError, "scan failed") {
		t.Fatalf("expected assignment last error to be persisted, got %#v", assignment.LastError)
	}
	if assignment.FailureCount != 1 {
		t.Fatalf("expected assignment failure count to increment, got %#v", assignment.FailureCount)
	}
	if assignment.NextRetryAt == nil {
		t.Fatalf("expected assignment next retry to be persisted")
	}
}

func TestStartReconcileAutoPausesAssignmentAfterRepeatedFailures(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-a"
	cfg.Node.Role = "active"
	cfg.Replication.Enabled = true
	cfg.Replication.ReconcileAutoPauseFailures = 2

	lastOutboxID := int64(7)
	generation := int64(5)
	reconcileStore := &fakeReconcileStore{}
	assignments := &fakeHandlerAssignmentRepository{
		pairAssignments: map[string]*cluster.ReplicationAssignment{
			"node-a->node-b": {
				ActiveNodeID:   "node-a",
				StandbyNodeID:  "node-b",
				State:          cluster.AssignmentStatePending,
				Generation:     generation,
				LeaseExpiresAt: timePointer(time.Now().UTC().Add(time.Minute)),
			},
		},
	}
	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		fakeReplicationOutboxReader{
			expectedSource: "node-a",
			expectedTarget: "node-b",
			summary: &replication.OutboxStatus{
				LastOutboxID: &lastOutboxID,
			},
		},
		nil,
		reconcileStore,
		fakeReconcileScanner{
			err: fmt.Errorf("scan failed"),
		},
		fakeHandlerPeerResolver{
			target: &service.ResolvedReplicationPeer{
				NodeID:               "node-b",
				AssignmentGeneration: &generation,
			},
		},
		assignments,
	)

	for i := 0; i < 2; i++ {
		_, err := handler.startReconcile(context.Background(), "node-b")
		if err == nil {
			t.Fatalf("expected reconcile failure on attempt %d", i+1)
		}
	}

	assignment := assignments.pairAssignments["node-a->node-b"]
	if assignment == nil {
		t.Fatalf("expected assignment to exist")
	}
	if assignment.State != cluster.AssignmentStatePaused {
		t.Fatalf("expected assignment to auto-pause after repeated failures, got %#v", assignment)
	}
	if assignment.FailureCount != 2 {
		t.Fatalf("expected assignment failure count to reach threshold, got %#v", assignment.FailureCount)
	}
	if assignment.NextRetryAt != nil {
		t.Fatalf("expected paused assignment to clear next retry, got %#v", assignment.NextRetryAt)
	}
	if assignment.LastError == nil || !strings.Contains(*assignment.LastError, "auto-paused") {
		t.Fatalf("expected assignment last error to explain auto-pause, got %#v", assignment.LastError)
	}
}

func TestStartReconcileReturnsAssignmentUnavailableWhenNoEffectiveAssignment(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-a"
	cfg.Node.Role = "active"
	cfg.Replication.Enabled = true

	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		nil,
		nil,
		&fakeReconcileStore{},
		fakeReconcileScanner{},
		fakeHandlerPeerResolver{},
		&fakeHandlerAssignmentRepository{},
	)

	_, err := handler.startReconcile(context.Background(), "")
	if !errors.Is(err, service.ErrReplicationAssignmentUnavailable) {
		t.Fatalf("expected assignment unavailable error, got %v", err)
	}
}

func TestRunStartupReconcileFansOutToAllTargets(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-a"
	cfg.Node.Role = "active"
	cfg.Replication.Enabled = true
	cfg.Replication.FileVersionDirectory = t.TempDir()

	reconcileStore := &fakeReconcileStore{}
	assignments := &fakeHandlerAssignmentRepository{
		pairAssignments: map[string]*cluster.ReplicationAssignment{
			"node-a->node-b": {
				ActiveNodeID:   "node-a",
				StandbyNodeID:  "node-b",
				State:          cluster.AssignmentStatePending,
				Generation:     6,
				LeaseExpiresAt: timePointer(time.Now().UTC().Add(time.Minute)),
			},
			"node-a->node-c": {
				ActiveNodeID:   "node-a",
				StandbyNodeID:  "node-c",
				State:          cluster.AssignmentStatePending,
				Generation:     7,
				LeaseExpiresAt: timePointer(time.Now().UTC().Add(time.Minute)),
			},
		},
	}

	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		nil,
		nil,
		reconcileStore,
		fakeReconcileScanner{},
		fakeHandlerPeerResolver{
			targets: []*service.ResolvedReplicationPeer{
				{NodeID: "node-b", AssignmentGeneration: int64Pointer(6)},
				{NodeID: "node-c", AssignmentGeneration: int64Pointer(7)},
			},
		},
		assignments,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handler.RunStartupReconcile(ctx)

	if len(reconcileStore.jobs) != 2 {
		t.Fatalf("expected 2 reconcile jobs, got %d", len(reconcileStore.jobs))
	}
	if reconcileStore.jobs[0].TargetNodeID != "node-b" || reconcileStore.jobs[1].TargetNodeID != "node-c" {
		t.Fatalf("unexpected reconcile fan-out targets: %#v", reconcileStore.jobs)
	}
}

func TestRunStartupReconcileResumesRunningJob(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-a"
	cfg.Node.Role = "active"
	cfg.Replication.Enabled = true
	cfg.Replication.FileVersionDirectory = t.TempDir()
	cfg.Replication.SharedSecret = "shared-secret"
	cfg.Replication.RequestTimeout = 5 * time.Second

	generation := int64(6)
	reconcileStore := &fakeReconcileStore{
		items: []*replication.ReconcileItem{
			{ID: 11, JobID: 9, Path: "/history", IsDir: true, State: replication.ReconcileItemStatePending},
		},
		jobs: []*replication.ReconcileJob{
			{
				ID:                   9,
				SourceNodeID:         "node-a",
				TargetNodeID:         "node-b",
				AssignmentGeneration: &generation,
				WatermarkOutboxID:    17,
				Status:               replication.ReconcileJobStatusRunning,
				ScannedItems:         1,
				PendingItems:         1,
				StartedAt:            time.Now().Add(-time.Minute),
			},
		},
	}
	reconcileStore.latestJob = reconcileStore.jobs[0]

	assignments := &fakeHandlerAssignmentRepository{
		pairAssignments: map[string]*cluster.ReplicationAssignment{
			"node-a->node-b": {
				ActiveNodeID:       "node-a",
				StandbyNodeID:      "node-b",
				State:              cluster.AssignmentStateReconciling,
				Generation:         generation,
				LastReconcileJobID: int64Pointer(9),
				LeaseExpiresAt:     timePointer(time.Now().UTC().Add(time.Minute)),
			},
		},
	}

	var reconcileRequests int
	var bootstrapRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/internal/replication/reconcile/apply-batch":
			reconcileRequests++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"applied":1}`))
		case "/api/v1/internal/replication/bootstrap/mark":
			bootstrapRequests++
			var req internalReplicationBootstrapMarkRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode bootstrap request: %v", err)
			}
			if req.OutboxID == nil || *req.OutboxID != 17 {
				t.Fatalf("unexpected bootstrap outbox id: %#v", req.OutboxID)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"lastAppliedOutboxId":17}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		nil,
		nil,
		reconcileStore,
		fakeReconcileScanner{
			err: fmt.Errorf("startup resume should not rescan local data"),
		},
		fakeHandlerPeerResolver{
			targets: []*service.ResolvedReplicationPeer{
				{NodeID: "node-b", AssignmentGeneration: &generation},
			},
			dispatchTargets: []*service.ResolvedReplicationPeer{
				{
					NodeID:               "node-b",
					BaseURL:              server.URL,
					Healthy:              true,
					AssignmentGeneration: &generation,
				},
			},
		},
		assignments,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handler.RunStartupReconcile(ctx)

	if len(reconcileStore.jobs) != 1 {
		t.Fatalf("expected startup resume to reuse existing job, got %d jobs", len(reconcileStore.jobs))
	}
	if reconcileRequests != 1 {
		t.Fatalf("expected 1 reconcile apply request, got %d", reconcileRequests)
	}
	if bootstrapRequests != 1 {
		t.Fatalf("expected 1 bootstrap mark request, got %d", bootstrapRequests)
	}
	if reconcileStore.latestJob.Status != replication.ReconcileJobStatusReady {
		t.Fatalf("expected resumed job to be ready, got %#v", reconcileStore.latestJob)
	}
	if reconcileStore.latestJob.PendingItems != 0 {
		t.Fatalf("expected resumed job pending count to be 0, got %d", reconcileStore.latestJob.PendingItems)
	}
	assignment := assignments.pairAssignments["node-a->node-b"]
	if assignment == nil || assignment.State != cluster.AssignmentStateReplicating {
		t.Fatalf("expected resumed assignment to advance to replicating, got %#v", assignment)
	}
}

func TestRunPeriodicReconcileOnceTriggersPendingTarget(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-a"
	cfg.Node.Role = "active"
	cfg.Replication.Enabled = true
	cfg.Replication.SharedSecret = "shared-secret"
	cfg.Replication.RequestTimeout = 5 * time.Second

	generation := int64(6)
	reconcileStore := &fakeReconcileStore{}
	assignments := &fakeHandlerAssignmentRepository{
		pairAssignments: map[string]*cluster.ReplicationAssignment{
			"node-a->node-b": {
				ActiveNodeID:   "node-a",
				StandbyNodeID:  "node-b",
				State:          cluster.AssignmentStatePending,
				Generation:     generation,
				LeaseExpiresAt: timePointer(time.Now().UTC().Add(time.Minute)),
			},
		},
	}

	var bootstrapRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/internal/replication/bootstrap/mark":
			bootstrapRequests++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"lastAppliedOutboxId":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		nil,
		nil,
		reconcileStore,
		fakeReconcileScanner{},
		fakeHandlerPeerResolver{
			dispatchTargets: []*service.ResolvedReplicationPeer{
				{
					NodeID:               "node-b",
					BaseURL:              server.URL,
					Healthy:              true,
					AssignmentGeneration: &generation,
				},
			},
		},
		assignments,
	)

	if err := handler.runPeriodicReconcileOnce(context.Background()); err != nil {
		t.Fatalf("runPeriodicReconcileOnce: %v", err)
	}
	if len(reconcileStore.jobs) != 1 {
		t.Fatalf("expected 1 reconcile job, got %d", len(reconcileStore.jobs))
	}
	if bootstrapRequests != 1 {
		t.Fatalf("expected 1 bootstrap mark request, got %d", bootstrapRequests)
	}
	assignment := assignments.pairAssignments["node-a->node-b"]
	if assignment == nil || assignment.State != cluster.AssignmentStateReplicating {
		t.Fatalf("expected pending assignment to advance to replicating, got %#v", assignment)
	}
}

func TestRunPeriodicReconcileOnceHonorsReconcileMaxConcurrency(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-a"
	cfg.Node.Role = "active"
	cfg.Replication.Enabled = true
	cfg.Replication.SharedSecret = "shared-secret"
	cfg.Replication.RequestTimeout = 5 * time.Second
	cfg.Replication.ReconcileMaxConcurrency = 1

	generation := int64(6)
	reconcileStore := &fakeReconcileStore{}
	assignments := &fakeHandlerAssignmentRepository{
		pairAssignments: map[string]*cluster.ReplicationAssignment{
			"node-a->node-b": {
				ActiveNodeID:   "node-a",
				StandbyNodeID:  "node-b",
				State:          cluster.AssignmentStatePending,
				Generation:     generation,
				LeaseExpiresAt: timePointer(time.Now().UTC().Add(time.Minute)),
			},
			"node-a->node-c": {
				ActiveNodeID:   "node-a",
				StandbyNodeID:  "node-c",
				State:          cluster.AssignmentStatePending,
				Generation:     generation,
				LeaseExpiresAt: timePointer(time.Now().UTC().Add(time.Minute)),
			},
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/internal/replication/bootstrap/mark":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"lastAppliedOutboxId":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	scanner := &observedReconcileScanner{delay: 30 * time.Millisecond}
	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		nil,
		nil,
		reconcileStore,
		scanner,
		fakeHandlerPeerResolver{
			targets: []*service.ResolvedReplicationPeer{
				{NodeID: "node-b", AssignmentGeneration: &generation},
				{NodeID: "node-c", AssignmentGeneration: &generation},
			},
			dispatchTargets: []*service.ResolvedReplicationPeer{
				{NodeID: "node-b", BaseURL: server.URL, Healthy: true, AssignmentGeneration: &generation},
				{NodeID: "node-c", BaseURL: server.URL, Healthy: true, AssignmentGeneration: &generation},
			},
		},
		assignments,
	)

	if err := handler.runPeriodicReconcileOnce(context.Background()); err != nil {
		t.Fatalf("runPeriodicReconcileOnce: %v", err)
	}
	if scanner.MaxActive() != 1 {
		t.Fatalf("expected reconcile scans to stay serial, got max active %d", scanner.MaxActive())
	}
	if len(reconcileStore.jobs) != 2 {
		t.Fatalf("expected 2 reconcile jobs, got %d", len(reconcileStore.jobs))
	}
}

func TestAutomaticReconcileSkipsReplicatingTargetWithCurrentBaseline(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Node.ID = "node-a"
	cfg.Node.Role = "active"
	cfg.Replication.Enabled = true
	cfg.Replication.FileVersionDirectory = t.TempDir()

	generation := int64(6)
	now := time.Now()
	offsets := newMemoryReplicationOffsetStore()
	offsets.offsets["node-a->node-b"] = &replication.Offset{
		SourceNodeID:         "node-a",
		TargetNodeID:         "node-b",
		AssignmentGeneration: &generation,
		LastAppliedOutboxID:  12,
		LastAppliedAt:        now,
		UpdatedAt:            now,
	}
	reconcileStore := &fakeReconcileStore{}
	assignments := &fakeHandlerAssignmentRepository{
		pairAssignments: map[string]*cluster.ReplicationAssignment{
			"node-a->node-b": {
				ActiveNodeID:   "node-a",
				StandbyNodeID:  "node-b",
				State:          cluster.AssignmentStateReplicating,
				Generation:     generation,
				LeaseExpiresAt: timePointer(now.Add(time.Minute)),
			},
		},
	}

	handler := NewInternalReplicationHandler(
		cfg,
		zap.NewNop(),
		nil,
		offsets,
		reconcileStore,
		fakeReconcileScanner{},
		fakeHandlerPeerResolver{
			targets: []*service.ResolvedReplicationPeer{
				{NodeID: "node-b", AssignmentGeneration: &generation},
			},
			dispatchTargets: []*service.ResolvedReplicationPeer{
				{
					NodeID:               "node-b",
					BaseURL:              "http://127.0.0.1:6066",
					Healthy:              true,
					AssignmentGeneration: &generation,
				},
			},
		},
		assignments,
	)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	handler.RunStartupReconcile(ctx)
	if len(reconcileStore.jobs) != 0 {
		t.Fatalf("expected startup to preserve the baseline, got %#v", reconcileStore.jobs)
	}
	if err := handler.runPeriodicReconcileOnce(ctx); err != nil {
		t.Fatalf("runPeriodicReconcileOnce: %v", err)
	}
	if len(reconcileStore.jobs) != 0 {
		t.Fatalf("expected no reconcile job, got %#v", reconcileStore.jobs)
	}
	assignment := assignments.pairAssignments["node-a->node-b"]
	if assignment == nil || assignment.State != cluster.AssignmentStateReplicating {
		t.Fatalf("expected assignment to remain replicating, got %#v", assignment)
	}
}

func containsNote(notes []string, fragment string) bool {
	for _, note := range notes {
		if strings.Contains(note, fragment) {
			return true
		}
	}
	return false
}
