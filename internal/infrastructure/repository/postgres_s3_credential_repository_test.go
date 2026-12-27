package repository

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/yeying-community/warehouse/internal/infrastructure/crypto"
)

func TestS3CredentialListDoesNotResolveSecrets(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	ctx := context.Background()
	columns := strings.Split("id owner_user_id name access_key_id secret_key_version root_path permissions status expires_at last_used_at created_at updated_at", " ")
	metadata := strings.Join(columns, ", ")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + metadata + " FROM s3_credentials WHERE owner_user_id = $1 ORDER BY created_at DESC")).WithArgs("owner").
		WillReturnRows(sqlmock.NewRows(columns).
			AddRow("1", "owner", "first", "a", 1, "/personal", "read", "active", nil, now, now, now).
			AddRow("2", "owner", "second", "b", 1, "/apps", "read", "revoked", now, nil, now, now))
	repo := NewPostgresS3CredentialRepository(db, nil)
	items, err := repo.ListByOwner(ctx, "owner")
	if err != nil || len(items) != 2 || items[0].LastUsedAt == nil || items[1].ExpiresAt == nil ||
		items[0].Secret != "" || items[1].Secret != "" || items[1].Status != "revoked" {
		t.Fatalf("metadata list failed: %v", err)
	}

	box, err := crypto.NewSecretBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := box.Seal("test-only")
	if err != nil {
		t.Fatal(err)
	}
	repo.secretBox = box
	mock.ExpectQuery(regexp.QuoteMeta("SELECT secret_ciphertext FROM s3_credentials WHERE status = $1 AND (expires_at IS NULL OR expires_at > NOW())")).
		WithArgs("active").WillReturnRows(sqlmock.NewRows([]string{"secret_ciphertext"}).AddRow(sealed).AddRow("invalid"))
	if checked, failed, err := repo.CheckActiveSecrets(ctx); err != nil || checked != 2 || failed != 1 {
		t.Fatalf("check: %d/%d %v", failed, checked, err)
	}
	for _, valid := range []bool{true, false} {
		if !valid {
			key := make([]byte, 32)
			key[0] = 1
			repo.secretBox, err = crypto.NewSecretBox(key)
			if err != nil {
				t.Fatal(err)
			}
		}
		mock.ExpectQuery(regexp.QuoteMeta("SELECT " + metadata + ", secret_ciphertext FROM s3_credentials WHERE access_key_id = $1")).WithArgs("a").
			WillReturnRows(sqlmock.NewRows(append(columns, "secret_ciphertext")).
				AddRow("1", "owner", "first", "a", 1, "/personal", "read", "active", nil, now, now, now, sealed))
		item, err := repo.FindByAccessKeyID(ctx, "a")
		if valid && (err != nil || item == nil || item.Secret != "test-only") || !valid && (item != nil || err == nil) {
			t.Fatal("authentication must require the correct master key")
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
