package repository

import (
	"context"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/yeying-community/warehouse/internal/domain/user"
)

func TestAssignNewUserStorageRequiresHealthyReplica(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(`
		INSERT INTO cluster_storage_owners (owner_user_id, node_id, directory, replica_node_id)
		SELECT $1, $2, $3, nodes.node_id
		FROM cluster_nodes AS nodes
		WHERE nodes.role = 'cluster'
		  AND nodes.node_id <> $2
		  AND nodes.last_heartbeat_at >= TIMEZONE('UTC', NOW()) - INTERVAL '15 seconds'
		ORDER BY (
			SELECT COUNT(*)
			FROM cluster_storage_owners AS owners
			WHERE owners.replica_node_id = nodes.node_id
		), nodes.node_id
		LIMIT 1
	`)).WithArgs("user-1", "warehouse-node-0001", "user-1-dir").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectRollback()

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	repo := &PostgresUserRepository{newUserNode: "warehouse-node-0001"}
	if err := repo.assignNewUserStorage(context.Background(), tx, &user.User{ID: "user-1", Directory: "user-1-dir"}); err != nil {
		t.Fatalf("assignNewUserStorage: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestAssignNewUserStorageFailsWhenNoHealthyReplicaExists(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(`
		INSERT INTO cluster_storage_owners (owner_user_id, node_id, directory, replica_node_id)
		SELECT $1, $2, $3, nodes.node_id
		FROM cluster_nodes AS nodes
		WHERE nodes.role = 'cluster'
		  AND nodes.node_id <> $2
		  AND nodes.last_heartbeat_at >= TIMEZONE('UTC', NOW()) - INTERVAL '15 seconds'
		ORDER BY (
			SELECT COUNT(*)
			FROM cluster_storage_owners AS owners
			WHERE owners.replica_node_id = nodes.node_id
		), nodes.node_id
		LIMIT 1
	`)).WithArgs("user-1", "warehouse-node-0001", "user-1-dir").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	repo := &PostgresUserRepository{newUserNode: "warehouse-node-0001"}
	err = repo.assignNewUserStorage(context.Background(), tx, &user.User{ID: "user-1", Directory: "user-1-dir"})
	if err == nil {
		t.Fatal("expected user creation to require a healthy replica node")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}
