package repository

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yeying-community/warehouse/internal/domain/s3credential"
	"github.com/yeying-community/warehouse/internal/infrastructure/crypto"
)

type S3CredentialRepository interface {
	Create(ctx context.Context, credential *s3credential.Credential) error
	ListByOwner(ctx context.Context, ownerUserID string) ([]*s3credential.Credential, error)
	FindByAccessKeyID(ctx context.Context, accessKeyID string) (*s3credential.Credential, error)
	RevokeByID(ctx context.Context, ownerUserID, id string) error
	DeleteRevokedByID(ctx context.Context, ownerUserID, id string) error
	TouchByID(ctx context.Context, id string, usedAt time.Time) error
}

type PostgresS3CredentialRepository struct {
	db        *sql.DB
	secretBox *crypto.SecretBox
}

func NewPostgresS3CredentialRepository(db *sql.DB, secretBox *crypto.SecretBox) *PostgresS3CredentialRepository {
	return &PostgresS3CredentialRepository{db: db, secretBox: secretBox}
}

func (r *PostgresS3CredentialRepository) Create(ctx context.Context, credential *s3credential.Credential) error {
	if credential == nil || strings.TrimSpace(credential.Secret) == "" {
		return s3credential.ErrInvalidCredential
	}
	if r.secretBox == nil {
		return crypto.ErrInvalidMasterKey
	}
	ciphertext, err := r.secretBox.Seal(credential.Secret)
	if err != nil {
		return fmt.Errorf("encrypt s3 secret: %w", err)
	}
	if credential.ID == "" {
		credential.ID = uuid.NewString()
	}
	if credential.CreatedAt.IsZero() {
		credential.CreatedAt = time.Now()
	}
	if credential.UpdatedAt.IsZero() {
		credential.UpdatedAt = credential.CreatedAt
	}
	if credential.Status == "" {
		credential.Status = s3credential.StatusActive
	}
	if credential.SecretKeyVersion == 0 {
		credential.SecretKeyVersion = 1
	}
	_, err = r.db.ExecContext(ctx, `
		INSERT INTO s3_credentials (
			id, owner_user_id, name, access_key_id, secret_ciphertext,
			secret_key_version, root_path, permissions, status, expires_at, last_used_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
	`, credential.ID, credential.OwnerUserID, credential.Name, credential.AccessKeyID,
		ciphertext, credential.SecretKeyVersion, credential.RootPath, credential.Permissions, credential.Status,
		credential.ExpiresAt, credential.LastUsedAt, credential.CreatedAt, credential.UpdatedAt)
	if err != nil {
		return fmt.Errorf("create s3 credential: %w", err)
	}
	return nil
}

const s3CredentialMetadata = `id, owner_user_id, name, access_key_id, secret_key_version, root_path,
    permissions, status, expires_at, last_used_at, created_at, updated_at`

// ListByOwner must remain usable for revocation even when an old secret can no longer be opened.
func (r *PostgresS3CredentialRepository) ListByOwner(ctx context.Context, ownerUserID string) ([]*s3credential.Credential, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT `+s3CredentialMetadata+`
		FROM s3_credentials WHERE owner_user_id = $1 ORDER BY created_at DESC
	`, ownerUserID)
	if err != nil {
		return nil, fmt.Errorf("list s3 credentials: %w", err)
	}
	defer rows.Close()
	items := make([]*s3credential.Credential, 0)
	for rows.Next() {
		item, err := scanS3Credential(rows, nil)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate s3 credentials: %w", err)
	}
	return items, nil
}

func (r *PostgresS3CredentialRepository) FindByAccessKeyID(ctx context.Context, accessKeyID string) (*s3credential.Credential, error) {
	row := r.db.QueryRowContext(ctx, `
		SELECT `+s3CredentialMetadata+`, secret_ciphertext
		FROM s3_credentials WHERE access_key_id = $1
	`, accessKeyID)
	var ciphertext string
	credential, err := scanS3Credential(row, &ciphertext)
	if err == sql.ErrNoRows {
		return nil, s3credential.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("find s3 credential: %w", err)
	}
	if r.secretBox == nil {
		return nil, crypto.ErrInvalidMasterKey
	}
	secret, err := r.secretBox.Open(ciphertext)
	if err != nil {
		return nil, fmt.Errorf("decrypt s3 secret: %w", err)
	}
	credential.Secret = secret
	return credential, nil
}

func (r *PostgresS3CredentialRepository) RevokeByID(ctx context.Context, ownerUserID, id string) error {
	result, err := r.db.ExecContext(ctx, `
		UPDATE s3_credentials SET status = $1, updated_at = NOW()
		WHERE owner_user_id = $2 AND id = $3
	`, s3credential.StatusRevoked, ownerUserID, id)
	if err != nil {
		return fmt.Errorf("revoke s3 credential: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check revoked s3 credential: %w", err)
	}
	if count == 0 {
		return s3credential.ErrNotFound
	}
	return nil
}

func (r *PostgresS3CredentialRepository) DeleteRevokedByID(ctx context.Context, ownerUserID, id string) error {
	result, err := r.db.ExecContext(ctx, `
		DELETE FROM s3_credentials
		WHERE owner_user_id = $1 AND id = $2 AND status = $3
	`, ownerUserID, id, s3credential.StatusRevoked)
	if err != nil {
		return fmt.Errorf("delete revoked s3 credential: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check deleted s3 credential rows: %w", err)
	}
	if count > 0 {
		return nil
	}

	var status string
	err = r.db.QueryRowContext(ctx, `
		SELECT status FROM s3_credentials
		WHERE owner_user_id = $1 AND id = $2
	`, ownerUserID, id).Scan(&status)
	if err == sql.ErrNoRows {
		return s3credential.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("check s3 credential status before delete: %w", err)
	}
	return s3credential.ErrDeleteActive
}

func (r *PostgresS3CredentialRepository) TouchByID(ctx context.Context, id string, usedAt time.Time) error {
	_, err := r.db.ExecContext(ctx, `UPDATE s3_credentials SET last_used_at = $1, updated_at = NOW() WHERE id = $2`, usedAt, id)
	if err != nil {
		return fmt.Errorf("touch s3 credential: %w", err)
	}
	return nil
}

type s3CredentialScanner interface {
	Scan(dest ...any) error
}

func scanS3Credential(scanner s3CredentialScanner, ciphertext *string) (*s3credential.Credential, error) {
	var expiresAt, lastUsedAt sql.NullTime
	item := &s3credential.Credential{}
	fields := []any{&item.ID, &item.OwnerUserID, &item.Name, &item.AccessKeyID,
		&item.SecretKeyVersion, &item.RootPath, &item.Permissions, &item.Status, &expiresAt, &lastUsedAt,
		&item.CreatedAt, &item.UpdatedAt}
	if ciphertext != nil {
		fields = append(fields, ciphertext)
	}
	if err := scanner.Scan(fields...); err != nil {
		return nil, err
	}
	if expiresAt.Valid {
		item.ExpiresAt = &expiresAt.Time
	}
	if lastUsedAt.Valid {
		item.LastUsedAt = &lastUsedAt.Time
	}
	return item, nil
}

// CheckActiveSecrets is an explicit operator check, never part of list or readiness.
func (r *PostgresS3CredentialRepository) CheckActiveSecrets(ctx context.Context) (checked, failed int, err error) {
	if r.secretBox == nil {
		return 0, 0, crypto.ErrInvalidMasterKey
	}
	rows, err := r.db.QueryContext(ctx, `SELECT secret_ciphertext FROM s3_credentials
		WHERE status = $1 AND (expires_at IS NULL OR expires_at > NOW())`, s3credential.StatusActive)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var ciphertext string
		if err := rows.Scan(&ciphertext); err != nil {
			return 0, 0, err
		}
		checked++
		if _, err := r.secretBox.Open(ciphertext); err != nil {
			failed++
		}
	}
	return checked, failed, rows.Err()
}
