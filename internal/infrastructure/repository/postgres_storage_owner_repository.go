package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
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
	OwnerID  string
	Position StorageOwnerRevision
}

type StorageOwnerRevision struct {
	Revision string
	Sequence int64
}

type PostgresStorageOwnerRepository struct {
	db         *sql.DB
	lockDB     *sql.DB
	afterWrite func(target, ownerID string)
}

// SetReplicaNotifier is called at startup. The callback must not block.
func (r *PostgresStorageOwnerRepository) SetReplicaNotifier(notify func(target, ownerID string)) {
	r.afterWrite = notify
}

const storageOwnerColumns = `owners.node_id, owners.epoch, owners.directory, COALESCE(owners.replica_node_id, '')`
const storageOwnerFrom = `
	FROM cluster_storage_owners AS owners JOIN users ON users.id = owners.owner_user_id`
const storageOwnerWhere = ` WHERE NOT owners.frozen AND owners.directory = users.directory`
const storageOwnerScope = storageOwnerFrom + storageOwnerWhere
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

func (r *PostgresStorageOwnerRepository) ListReplicaAssignments(ctx context.Context, nodeID string, ownerIDs ...string) ([]StorageReplicaAssignment, error) {
	// The position is a scheduling hint only. Publication still pins the assignment
	// and checks the live revision after the transfer.
	query := `SELECT owners.owner_user_id, ` + storageOwnerColumns + `,
        COALESCE(r.revision, ''), COALESCE(r.sequence, 0)` + storageOwnerFrom +
		` LEFT JOIN cluster_storage_revisions r ON r.owner_user_id = owners.owner_user_id` +
		storageOwnerWhere + ` AND owners.replica_node_id = $1`
	args := []any{nodeID}
	if len(ownerIDs) > 0 {
		query += ` AND owners.owner_user_id = ANY($2)`
		args = append(args, pq.Array(ownerIDs))
	}
	rows, err := r.db.QueryContext(ctx, query+` ORDER BY owners.owner_user_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var assignments []StorageReplicaAssignment
	for rows.Next() {
		var a StorageReplicaAssignment
		if err := rows.Scan(&a.OwnerID, &a.NodeID, &a.Epoch, &a.Directory, &a.ReplicaNodeID, &a.Position.Revision, &a.Position.Sequence); err != nil {
			return nil, err
		}
		assignments = append(assignments, a)
	}
	return assignments, rows.Err()
}

// ReplicaPosition is read after pinning the assignment, so a writer cannot
// advance the generation or change files during snapshot generation.
func (r *PostgresStorageOwnerRepository) ReplicaPosition(ctx context.Context, ownerID string) (StorageOwnerRevision, error) {
	var position StorageOwnerRevision
	err := r.db.QueryRowContext(ctx, `SELECT revision, sequence FROM cluster_storage_revisions WHERE owner_user_id = $1`, ownerID).
		Scan(&position.Revision, &position.Sequence)
	if errors.Is(err, sql.ErrNoRows) {
		return StorageOwnerRevision{}, nil
	}
	return position, err
}

// ReplicaRevision is kept for callers that only need the legacy revision token.
func (r *PostgresStorageOwnerRepository) ReplicaRevision(ctx context.Context, ownerID string) (string, error) {
	position, err := r.ReplicaPosition(ctx, ownerID)
	return position.Revision, err
}

// PromoteReplica publishes the new assignment only after restore succeeds.
// The caller fences the source and runs restore on the offline target.
func (r *PostgresStorageOwnerRepository) PromoteReplica(ctx context.Context, ownerID, source, target string, epoch int64, restore func(StorageOwnerAssignment, string, int64, int64) error) error {
	tx, err := r.lockDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var assignment StorageOwnerAssignment
	var usedSpace int64
	var revision string
	var sequence int64
	err = tx.QueryRowContext(ctx, `SELECT `+storageOwnerColumns+`, users.used_space
		FROM cluster_storage_owners AS owners JOIN users ON users.id = owners.owner_user_id
		WHERE owners.owner_user_id = $1 AND owners.directory = users.directory
		AND owners.node_id = $2 AND owners.replica_node_id = $3 AND owners.epoch = $4
		AND EXISTS (SELECT 1 FROM cluster_nodes WHERE node_id = $3 AND role = 'cluster')
		FOR UPDATE OF owners NOWAIT FOR SHARE OF users NOWAIT`, ownerID, source, target, epoch).
		Scan(&assignment.NodeID, &assignment.Epoch, &assignment.Directory, &assignment.ReplicaNodeID, &usedSpace)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrStorageOwnerUnavailable
	}
	if err != nil {
		return err
	}
	// Read the revision in a fresh statement after acquiring the owner lock.
	// The revision is committed separately before each source write.
	err = tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT revision FROM cluster_storage_revisions WHERE owner_user_id = $1), ''),
		COALESCE((SELECT sequence FROM cluster_storage_revisions WHERE owner_user_id = $1), 0)`, ownerID).Scan(&revision, &sequence)
	if err != nil {
		return err
	}
	if err := restore(assignment, revision, sequence, usedSpace); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE cluster_storage_owners
		SET node_id = $2, epoch = epoch + 1, replica_node_id = NULL, frozen = FALSE
		WHERE owner_user_id = $1`, ownerID, target)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Pin holds the current assignment until the local request finishes.
func (r *PostgresStorageOwnerRepository) Pin(ctx context.Context, ownerID string, expected StorageOwnerAssignment, write bool) (func(), error) {
	return r.pin(ctx, ownerID, expected, write, write, !write)
}

// PinSnapshot excludes even directory initialization by WebDAV read requests.
func (r *PostgresStorageOwnerRepository) PinSnapshot(ctx context.Context, ownerID string, expected StorageOwnerAssignment) (func(), error) {
	return r.pin(ctx, ownerID, expected, true, false, true)
}

func (r *PostgresStorageOwnerRepository) pin(ctx context.Context, ownerID string, expected StorageOwnerAssignment, exclusive, write, nowait bool) (func(), error) {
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
	// Readers only need to prevent a promotion from moving this owner while
	// the request is in flight. KEY SHARE is compatible with ordinary writes,
	// whose NO KEY UPDATE lock protects snapshot consistency.
	lock := ` FOR KEY SHARE OF owners NOWAIT`
	if exclusive {
		lock = ` FOR NO KEY UPDATE OF owners`
		if nowait {
			lock += ` NOWAIT`
		}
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
		_, err := r.db.ExecContext(ctx, `INSERT INTO cluster_storage_revisions(owner_user_id, revision, sequence)
			VALUES ($1, $2, 1) ON CONFLICT (owner_user_id) DO UPDATE
			SET revision = EXCLUDED.revision, sequence = cluster_storage_revisions.sequence + 1`, ownerID, uuid.NewString())
		if err != nil {
			release()
			return nil, err
		}
		if notify := r.afterWrite; notify != nil {
			return func() {
				release()
				notify(current.ReplicaNodeID, ownerID)
			}, nil
		}
	}
	return release, nil
}

// ReplicaAuditEntry describes the published version expected on one target.
// Unavailable users must be counted even if the normal sync query omits them.
type ReplicaAuditEntry struct {
	StorageReplicaAssignment
	Revision string
	Sequence int64
}

func (r *PostgresStorageOwnerRepository) ReplicaAuditInventory(ctx context.Context, nodeID string) (map[string]ReplicaAuditEntry, int, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rows, err := r.db.QueryContext(ctx, `
		SELECT u.id, COALESCE(o.node_id, ''), COALESCE(o.epoch, 0), u.directory,
			COALESCE(o.replica_node_id, ''), COALESCE(r.revision, ''), COALESCE(r.sequence, 0),
			(o.replica_node_id IS NULL OR o.frozen OR o.directory <> u.directory)
		FROM users u
		LEFT JOIN cluster_storage_owners o ON o.owner_user_id = u.id
		LEFT JOIN cluster_storage_revisions r ON r.owner_user_id = u.id
		WHERE o.replica_node_id = $1 OR o.replica_node_id IS NULL OR o.frozen OR o.directory <> u.directory`, nodeID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	entries := make(map[string]ReplicaAuditEntry)
	unavailable := 0
	for rows.Next() {
		var entry ReplicaAuditEntry
		var invalid bool
		if err := rows.Scan(&entry.OwnerID, &entry.NodeID, &entry.Epoch, &entry.Directory, &entry.ReplicaNodeID, &entry.Revision, &entry.Sequence, &invalid); err != nil {
			return nil, 0, err
		}
		if invalid {
			unavailable++
			continue
		}
		entries[entry.OwnerID] = entry
	}
	return entries, unavailable, rows.Err()
}
