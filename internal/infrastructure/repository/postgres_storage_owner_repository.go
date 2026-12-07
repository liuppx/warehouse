package repository

import (
	"context"
	"database/sql"
	"errors"
)

var ErrStorageOwnerUnavailable = errors.New("storage owner assignment is unavailable")

type StorageOwnerAssignment struct {
	NodeID string
	Epoch  int64
}

type PostgresStorageOwnerRepository struct {
	db *sql.DB
}

const storageOwnerQuery = `SELECT owners.node_id, owners.epoch
	FROM cluster_storage_owners AS owners JOIN users ON users.id = owners.owner_user_id
	WHERE owners.owner_user_id = $1 AND NOT owners.frozen AND owners.directory = users.directory`

func NewPostgresStorageOwnerRepository(db *sql.DB) *PostgresStorageOwnerRepository {
	return &PostgresStorageOwnerRepository{db: db}
}

func (r *PostgresStorageOwnerRepository) Find(ctx context.Context, ownerID string) (StorageOwnerAssignment, error) {
	var assignment StorageOwnerAssignment
	err := r.db.QueryRowContext(ctx, storageOwnerQuery, ownerID).
		Scan(&assignment.NodeID, &assignment.Epoch)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrStorageOwnerUnavailable
	}
	return assignment, err
}

// Pin waits for the current assignment and holds it until the local request finishes.
func (r *PostgresStorageOwnerRepository) Pin(ctx context.Context, ownerID string, expected StorageOwnerAssignment, write bool) (func(), error) {
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	// Hold the lock through handler cleanup even when the client disconnects.
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	release := func() {
		_ = tx.Rollback()
		_ = conn.Close()
	}
	lock := ` FOR SHARE OF owners NOWAIT`
	if write {
		lock = ` FOR UPDATE OF owners NOWAIT`
	}
	var current StorageOwnerAssignment
	err = tx.QueryRowContext(ctx, storageOwnerQuery+lock, ownerID).
		Scan(&current.NodeID, &current.Epoch)
	if err != nil || current != expected {
		release()
		if err == nil || errors.Is(err, sql.ErrNoRows) {
			err = ErrStorageOwnerUnavailable
		}
		return nil, err
	}
	return release, nil
}
