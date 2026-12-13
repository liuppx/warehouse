package service

import (
	"context"
	"errors"
)

// MutationRecorder is retained as a no-op extension point for file operations.
// Cluster replication tracks changes by owner snapshot revisions instead.
type MutationRecorder interface {
	EnsureDir(ctx context.Context, fullPath string) error
	UpsertFile(ctx context.Context, fullPath string) error
	MovePath(ctx context.Context, fromFullPath, toFullPath string, isDir bool) error
	CopyPath(ctx context.Context, fromFullPath, toFullPath string, isDir bool) error
	RemovePath(ctx context.Context, fullPath string, isDir bool) error
}

type noopMutationRecorder struct{}

func (noopMutationRecorder) EnsureDir(context.Context, string) error              { return nil }
func (noopMutationRecorder) UpsertFile(context.Context, string) error             { return nil }
func (noopMutationRecorder) MovePath(context.Context, string, string, bool) error { return nil }
func (noopMutationRecorder) CopyPath(context.Context, string, string, bool) error { return nil }
func (noopMutationRecorder) RemovePath(context.Context, string, bool) error       { return nil }

func NewNoopMutationRecorder() MutationRecorder { return noopMutationRecorder{} }

func isReplicationPeerUnavailable(err error) bool {
	return errors.Is(err, ErrReplicationPeerUnavailable)
}
