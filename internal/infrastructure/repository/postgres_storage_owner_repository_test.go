package repository

import (
	"context"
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
