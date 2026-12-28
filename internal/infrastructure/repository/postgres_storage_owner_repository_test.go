package repository

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestPostgresStorageOwnerRepositoryPinUsesLockForRequestType(t *testing.T) {
	tests := []struct {
		name  string
		write bool
		lock  string
	}{
		{name: "read permits concurrent writes", lock: " FOR KEY SHARE OF owners NOWAIT"},
		{name: "write waits for exclusive owner access", write: true, lock: " FOR NO KEY UPDATE OF owners"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock.New: %v", err)
			}
			defer db.Close()

			query := storageOwnerQuery + test.lock
			mock.ExpectBegin()
			mock.ExpectQuery(regexp.QuoteMeta(query)).
				WithArgs("owner-1").
				WillReturnRows(sqlmock.NewRows([]string{"node_id", "epoch", "directory", "replica_node_id"}).
					AddRow("node-a", int64(3), "/data/owner-1", ""))
			mock.ExpectRollback()

			repo := NewPostgresStorageOwnerRepository(db, db)
			release, err := repo.Pin(context.Background(), "owner-1", StorageOwnerAssignment{
				NodeID: "node-a", Epoch: 3, Directory: "/data/owner-1",
			}, test.write)
			if err != nil {
				t.Fatalf("Pin: %v", err)
			}
			release()

			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet SQL expectations: %v", err)
			}
		})
	}
}

func TestPostgresStorageOwnerRepositoryWriteAdvancesReplicaSequence(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	query := storageOwnerQuery + ` FOR NO KEY UPDATE OF owners`
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(query)).WithArgs("owner-1").
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "epoch", "directory", "replica_node_id"}).
			AddRow("node-a", int64(3), "owner-dir", "node-b"))
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO cluster_storage_revisions(owner_user_id, revision, sequence)
			VALUES ($1, $2, 1) ON CONFLICT (owner_user_id) DO UPDATE
			SET revision = EXCLUDED.revision, sequence = cluster_storage_revisions.sequence + 1`)).
		WithArgs("owner-1", sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectRollback()

	repo := NewPostgresStorageOwnerRepository(db, db)
	release, err := repo.Pin(context.Background(), "owner-1", StorageOwnerAssignment{
		NodeID: "node-a", Epoch: 3, Directory: "owner-dir", ReplicaNodeID: "node-b",
	}, true)
	if err != nil {
		t.Fatalf("Pin: %v", err)
	}
	release()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestPostgresStorageOwnerRepositoryPromotionUsesLatestSequenceBeforePublishing(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	lockQuery := `SELECT owners.node_id, owners.epoch, owners.directory, COALESCE(owners.replica_node_id, ''), users.used_space
		FROM cluster_storage_owners AS owners JOIN users ON users.id = owners.owner_user_id
		WHERE owners.owner_user_id = $1 AND owners.directory = users.directory
		AND owners.node_id = $2 AND owners.replica_node_id = $3 AND owners.epoch = $4
		AND EXISTS (SELECT 1 FROM cluster_nodes WHERE node_id = $3 AND role = 'cluster')
		FOR UPDATE OF owners NOWAIT FOR SHARE OF users NOWAIT`
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(lockQuery)).WithArgs("owner-1", "node-a", "node-b", int64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "epoch", "directory", "replica_node_id", "used_space"}).
			AddRow("node-a", int64(7), "owner-dir", "node-b", int64(4096)))
	revisionQuery := `SELECT COALESCE((SELECT revision FROM cluster_storage_revisions WHERE owner_user_id = $1), ''),
		COALESCE((SELECT sequence FROM cluster_storage_revisions WHERE owner_user_id = $1), 0)`
	mock.ExpectQuery(regexp.QuoteMeta(revisionQuery)).WithArgs("owner-1").
		WillReturnRows(sqlmock.NewRows([]string{"revision", "sequence"}).AddRow("rev-44", int64(44)))
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE cluster_storage_owners
		SET node_id = $2, epoch = epoch + 1, replica_node_id = NULL, frozen = FALSE
		WHERE owner_user_id = $1`)).WithArgs("owner-1", "node-b").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	called := false
	ownerRepo := NewPostgresStorageOwnerRepository(db, db)
	err = ownerRepo.PromoteReplica(context.Background(), "owner-1", "node-a", "node-b", 7,
		func(assignment StorageOwnerAssignment, revision string, sequence, usedSpace int64) error {
			called = true
			if assignment.NodeID != "node-a" || assignment.ReplicaNodeID != "node-b" || assignment.Epoch != 7 ||
				revision != "rev-44" || sequence != 44 || usedSpace != 4096 {
				return errors.New("promotion callback did not receive the latest owner position")
			}
			return nil
		})
	if err != nil {
		t.Fatalf("PromoteReplica: %v", err)
	}
	if !called {
		t.Fatal("promotion callback was not called")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}
