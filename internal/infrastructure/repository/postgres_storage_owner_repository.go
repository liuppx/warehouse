package repository

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

var ErrStorageOwnerUnavailable = errors.New("storage owner assignment is unavailable")

type StorageOwnerAssignment struct {
	NodeID        string
	Epoch         int64
	Directory     string
	ReplicaNodeID string
}

type StorageReplicaAssignment struct {
	StorageOwnerAssignment
	OwnerID string
}

type PostgresStorageOwnerRepository struct {
	db     *sql.DB
	lockDB *sql.DB
}

const storageOwnerColumns = `owners.node_id, owners.epoch, owners.directory, COALESCE(owners.replica_node_id, '')`
const storageOwnerScope = `
	FROM cluster_storage_owners AS owners JOIN users ON users.id = owners.owner_user_id
	WHERE NOT owners.frozen AND owners.directory = users.directory`
const storageOwnerQuery = `SELECT ` + storageOwnerColumns + storageOwnerScope + ` AND owners.owner_user_id = $1`

func NewPostgresStorageOwnerRepository(db, lockDB *sql.DB) *PostgresStorageOwnerRepository {
	return &PostgresStorageOwnerRepository{db: db, lockDB: lockDB}
}

func (r *PostgresStorageOwnerRepository) Find(ctx context.Context, ownerID string) (StorageOwnerAssignment, error) {
	var assignment StorageOwnerAssignment
	err := r.db.QueryRowContext(ctx, storageOwnerQuery, ownerID).
		Scan(&assignment.NodeID, &assignment.Epoch, &assignment.Directory, &assignment.ReplicaNodeID)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrStorageOwnerUnavailable
	}
	return assignment, err
}

func (r *PostgresStorageOwnerRepository) ListReplicaAssignments(ctx context.Context, nodeID string) ([]StorageReplicaAssignment, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT owners.owner_user_id, `+storageOwnerColumns+storageOwnerScope+
		` AND owners.replica_node_id = $1 ORDER BY owners.owner_user_id`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var assignments []StorageReplicaAssignment
	for rows.Next() {
		var a StorageReplicaAssignment
		if err := rows.Scan(&a.OwnerID, &a.NodeID, &a.Epoch, &a.Directory, &a.ReplicaNodeID); err != nil {
			return nil, err
		}
		assignments = append(assignments, a)
	}
	return assignments, rows.Err()
}

// ReplicaRevision is read after pinning the assignment, so a writer cannot
// advance the revision or change files during snapshot generation.
func (r *PostgresStorageOwnerRepository) ReplicaRevision(ctx context.Context, ownerID string) (string, error) {
	var revision string
	err := r.db.QueryRowContext(ctx, `SELECT revision FROM cluster_storage_revisions WHERE owner_user_id = $1`, ownerID).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return revision, err
}

// Pin holds the current assignment until the local request finishes.
func (r *PostgresStorageOwnerRepository) Pin(ctx context.Context, ownerID string, expected StorageOwnerAssignment, write bool) (func(), error) {
	return r.pin(ctx, ownerID, expected, write, write)
}

// PinSnapshot excludes even directory initialization by WebDAV read requests.
func (r *PostgresStorageOwnerRepository) PinSnapshot(ctx context.Context, ownerID string, expected StorageOwnerAssignment) (func(), error) {
	return r.pin(ctx, ownerID, expected, true, false)
}

func (r *PostgresStorageOwnerRepository) pin(ctx context.Context, ownerID string, expected StorageOwnerAssignment, exclusive, write bool) (func(), error) {
	conn, err := r.lockDB.Conn(ctx)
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
	if exclusive {
		lock = ` FOR NO KEY UPDATE OF owners NOWAIT`
	}
	var current StorageOwnerAssignment
	err = tx.QueryRowContext(ctx, storageOwnerQuery+lock, ownerID).
		Scan(&current.NodeID, &current.Epoch, &current.Directory, &current.ReplicaNodeID)
	if err != nil || current != expected {
		release()
		if err == nil || errors.Is(err, sql.ErrNoRows) {
			err = ErrStorageOwnerUnavailable
		}
		return nil, err
	}
	if write && current.ReplicaNodeID != "" {
		// Persist the change marker before any filesystem mutation. A crash or
		// a failed handler can leave a newer marker, but cannot hide a change.
		_, err := r.db.ExecContext(ctx, `INSERT INTO cluster_storage_revisions(owner_user_id, revision)
			VALUES ($1, $2) ON CONFLICT (owner_user_id) DO UPDATE SET revision = EXCLUDED.revision`, ownerID, uuid.NewString())
		if err != nil {
			release()
			return nil, err
		}
	}
	return release, nil
}
