package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
)

func TestInitOwnersRejectsSymlinkBeforeInserting(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := config.DefaultConfig()
	cfg.Node.ID, cfg.Node.Role, cfg.Node.AdvertiseURL = "warehouse-node-0001", "cluster", "http://a:6065"
	cfg.WebDAV.Directory = t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(cfg.WebDAV.Directory, "linked")); err != nil {
		t.Fatal(err)
	}
	mock.ExpectBegin()
	mock.ExpectExec("LOCK TABLE").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT role, advertise_url").WithArgs("warehouse-node-0001").WillReturnRows(
		sqlmock.NewRows([]string{"role", "advertise_url"}).AddRow("cluster", cfg.Node.AdvertiseURL))
	mock.ExpectQuery("SELECT u.id,u.directory").WillReturnRows(sqlmock.NewRows([]string{"id", "directory", "assigned"}).AddRow("u", "linked", nil))
	mock.ExpectRollback()
	if _, err := initializeStorageOwners(t.Context(), db, cfg, true); err == nil {
		t.Fatal("accepted symlink on source")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
