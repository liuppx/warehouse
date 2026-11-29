package repository

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"fmt"
	"path"
	"strings"

	"github.com/yeying-community/warehouse/internal/domain/shareuser"
	"github.com/yeying-community/warehouse/internal/infrastructure/database"
)

type UserShareAudience struct {
	AudienceType    string
	TargetUserID    string
	TargetWallet    string
	SourceGroupID   string
	SourceGroupName string
}

// UserShareRepository 定向分享仓储接口
type UserShareRepository interface {
	CreateWithAudiences(ctx context.Context, item *shareuser.ShareUserItem, audiences []UserShareAudience) error
	GetByID(ctx context.Context, id string) (*shareuser.ShareUserItem, error)
	GetByOwnerID(ctx context.Context, ownerID string) ([]*shareuser.ShareUserItem, error)
	GetByTargetID(ctx context.Context, targetID string) ([]*shareuser.ShareUserItem, error)
	UpdatePathsForOwnerMove(ctx context.Context, ownerID, fromPath, toPath string) error
	DeleteByID(ctx context.Context, id string) error
	ListAudiencesByShareID(ctx context.Context, shareID string) ([]UserShareAudience, error)
}

type UserShareReferenceRepository interface {
	UpdatePathsForOwnerMove(ctx context.Context, ownerID, fromPath, toPath string) error
	DeletePathsForOwner(ctx context.Context, ownerID, rootPath string) error
}

func (r *PostgresUserShareRepository) DeletePathsForOwner(ctx context.Context, ownerID, rootPath string) error {
	pathFilter := `(path = $2 OR LEFT(path, CHAR_LENGTH($2) + 1) = $2 || '/')`
	resourceFilter := `(normalized_path = $2 OR LEFT(normalized_path, CHAR_LENGTH($2) + 1) = $2 || '/')`
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin share reference cleanup: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM internal_share_grants WHERE legacy_share_id IN (SELECT id FROM internal_share_items WHERE owner_user_id=$1 AND `+pathFilter+`)`, ownerID, rootPath); err != nil {
		return fmt.Errorf("failed to delete grants for owner path: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM internal_share_items WHERE owner_user_id=$1 AND `+pathFilter, ownerID, rootPath); err != nil {
		return fmt.Errorf("failed to delete share references for owner path: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM internal_shared_resources r WHERE r.owner_user_id=$1 AND `+resourceFilter+` AND NOT EXISTS (SELECT 1 FROM internal_share_grants g WHERE g.resource_id=r.id)`, ownerID, rootPath); err != nil {
		return fmt.Errorf("failed to delete ungranted resources for owner path: %w", err)
	}
	return tx.Commit()
}

// PostgresUserShareRepository PostgreSQL 实现
type PostgresUserShareRepository struct {
	db *sql.DB
}

// NewPostgresUserShareRepository 创建 PostgreSQL 定向分享仓储
func NewPostgresUserShareRepository(db *sql.DB) *PostgresUserShareRepository {
	return &PostgresUserShareRepository{db: db}
}

func (r *PostgresUserShareRepository) CreateWithAudiences(ctx context.Context, item *shareuser.ShareUserItem, audiences []UserShareAudience) error {
	if item == nil {
		return fmt.Errorf("share item is required")
	}
	normalizedAudiences := normalizeAudiences(audiences)
	if len(normalizedAudiences) == 0 {
		return fmt.Errorf("at least one audience is required")
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	insertItemQuery := `
		INSERT INTO internal_share_items (
			id, owner_user_id, owner_username, name, path, is_dir, permissions, expires_at, status, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'active',$9,$9)
	`
	if _, err := tx.ExecContext(ctx, insertItemQuery,
		item.ID,
		item.OwnerUserID,
		item.OwnerUsername,
		item.Name,
		item.Path,
		item.IsDir,
		item.Permissions,
		item.ExpiresAt,
		item.CreatedAt,
	); err != nil {
		return fmt.Errorf("failed to create internal share item: %w", err)
	}

	if err := database.ProjectShareGrant(ctx, tx, database.LegacyShareGrant{
		ID: item.ID, OwnerUserID: item.OwnerUserID, Path: item.Path, IsDir: item.IsDir,
		Permissions: item.Permissions, ExpiresAt: item.ExpiresAt, Status: "active",
		CreatedAt: item.CreatedAt, UpdatedAt: item.CreatedAt,
	}); err != nil {
		return fmt.Errorf("project directed share: %w", err)
	}

	insertAudienceQuery := `
		INSERT INTO internal_share_audiences (
			id, share_id, grant_id, audience_type, target_user_id, target_wallet_address, source_group_id, created_at
		) VALUES ($1,$2,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (id) DO NOTHING
	`
	for _, aud := range normalizedAudiences {
		audienceID := makeAudienceID(item.ID, aud)
		var targetUserID any
		var targetWallet any
		var sourceGroupID any
		if strings.TrimSpace(aud.TargetUserID) != "" {
			targetUserID = aud.TargetUserID
		}
		if strings.TrimSpace(aud.TargetWallet) != "" {
			targetWallet = aud.TargetWallet
		}
		if strings.TrimSpace(aud.SourceGroupID) != "" {
			sourceGroupID = aud.SourceGroupID
		}
		if _, err := tx.ExecContext(ctx, insertAudienceQuery,
			audienceID,
			item.ID,
			aud.AudienceType,
			targetUserID,
			targetWallet,
			sourceGroupID,
			item.CreatedAt,
		); err != nil {
			return fmt.Errorf("failed to create share audience: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	return nil
}

func (r *PostgresUserShareRepository) GetByID(ctx context.Context, id string) (*shareuser.ShareUserItem, error) {
	query := `
		WITH audience_stats AS (
			SELECT
				share_id,
				COUNT(*)::INT AS audience_count,
				COUNT(*) FILTER (WHERE audience_type = 'user' AND source_group_id IS NULL)::INT AS target_count,
				COUNT(DISTINCT source_group_id) FILTER (WHERE source_group_id IS NOT NULL)::INT AS group_count,
				BOOL_OR(audience_type = 'all_users') AS all_users,
				BOOL_OR(audience_type = 'group' OR source_group_id IS NOT NULL) AS has_group_source,
				MIN(target_user_id) FILTER (WHERE audience_type = 'user' AND source_group_id IS NULL) AS sample_target_user_id,
				MIN(target_wallet_address) FILTER (WHERE audience_type = 'user' AND source_group_id IS NULL) AS sample_target_wallet
			FROM internal_share_audiences
			WHERE share_id = $1
			GROUP BY share_id
		)
		SELECT
			i.id, i.owner_user_id, i.owner_username, i.name, i.path, i.is_dir, i.permissions, i.expires_at, i.created_at,
			COALESCE(CASE WHEN COALESCE(s.has_group_source, FALSE) THEN s.group_count ELSE s.audience_count END, 0),
			COALESCE(CASE WHEN COALESCE(s.has_group_source, FALSE) THEN s.group_count ELSE s.target_count END, 0),
			COALESCE(s.all_users, FALSE),
			COALESCE(s.has_group_source, FALSE),
			COALESCE(s.sample_target_user_id, ''),
			COALESCE(s.sample_target_wallet, '')
		FROM internal_share_items i
		LEFT JOIN audience_stats s ON s.share_id = i.id
		WHERE i.id = $1 AND i.status = 'active'
	`

	item := &shareuser.ShareUserItem{}
	var expiresAt sql.NullTime
	var audienceCount int
	var targetCount int
	var allUsers bool
	var hasGroupSource bool
	var sampleTargetUserID string
	var sampleTargetWallet string
	err := r.db.QueryRowContext(ctx, query, id).Scan(
		&item.ID,
		&item.OwnerUserID,
		&item.OwnerUsername,
		&item.Name,
		&item.Path,
		&item.IsDir,
		&item.Permissions,
		&expiresAt,
		&item.CreatedAt,
		&audienceCount,
		&targetCount,
		&allUsers,
		&hasGroupSource,
		&sampleTargetUserID,
		&sampleTargetWallet,
	)
	if err == sql.ErrNoRows {
		return nil, shareuser.ErrShareNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get share item: %w", err)
	}
	if expiresAt.Valid {
		item.ExpiresAt = &expiresAt.Time
	}
	item.AudienceCount = audienceCount
	item.TargetCount = targetCount
	item.AllUsers = allUsers
	item.TargetUserID = sampleTargetUserID
	item.TargetWalletAddress = sampleTargetWallet
	item.AudienceType = resolveTargetType(allUsers, targetCount, hasGroupSource)
	return item, nil
}

func (r *PostgresUserShareRepository) GetByOwnerID(ctx context.Context, ownerID string) ([]*shareuser.ShareUserItem, error) {
	query := `
		WITH audience_stats AS (
			SELECT
				share_id,
				COUNT(*)::INT AS audience_count,
				COUNT(*) FILTER (WHERE audience_type = 'user' AND source_group_id IS NULL)::INT AS target_count,
				COUNT(DISTINCT source_group_id) FILTER (WHERE source_group_id IS NOT NULL)::INT AS group_count,
				BOOL_OR(audience_type = 'all_users') AS all_users,
				BOOL_OR(audience_type = 'group' OR source_group_id IS NOT NULL) AS has_group_source,
				MIN(target_user_id) FILTER (WHERE audience_type = 'user' AND source_group_id IS NULL) AS sample_target_user_id,
				MIN(target_wallet_address) FILTER (WHERE audience_type = 'user' AND source_group_id IS NULL) AS sample_target_wallet
			FROM internal_share_audiences
			GROUP BY share_id
		)
		SELECT
			i.id, i.owner_user_id, i.owner_username, i.name, i.path, i.is_dir, i.permissions, i.expires_at, i.created_at,
			COALESCE(CASE WHEN COALESCE(s.has_group_source, FALSE) THEN s.group_count ELSE s.audience_count END, 0),
			COALESCE(CASE WHEN COALESCE(s.has_group_source, FALSE) THEN s.group_count ELSE s.target_count END, 0),
			COALESCE(s.all_users, FALSE),
			COALESCE(s.has_group_source, FALSE),
			COALESCE(s.sample_target_user_id, ''),
			COALESCE(s.sample_target_wallet, '')
		FROM internal_share_items i
		LEFT JOIN audience_stats s ON s.share_id = i.id
		WHERE i.owner_user_id = $1 AND i.status = 'active'
		ORDER BY i.created_at DESC
	`

	rows, err := r.db.QueryContext(ctx, query, ownerID)
	if err != nil {
		return nil, fmt.Errorf("failed to query share items: %w", err)
	}
	defer rows.Close()

	return scanShareItems(rows)
}

func (r *PostgresUserShareRepository) GetByTargetID(ctx context.Context, targetID string) ([]*shareuser.ShareUserItem, error) {
	query := `
		WITH target_user AS (
			SELECT id, wallet_address
			FROM users
			WHERE id = $1
		),
		accessible_shares AS (
			SELECT DISTINCT a.share_id
			FROM internal_share_audiences a
			CROSS JOIN target_user t
			LEFT JOIN group_members gm
				ON a.source_group_id IS NOT NULL
				AND gm.group_id = a.source_group_id
				AND gm.status = 'active'
				AND TRIM(COALESCE(t.wallet_address, '')) <> ''
				AND LOWER(gm.wallet_address) = LOWER(t.wallet_address)
			WHERE (a.audience_type = 'user' AND a.source_group_id IS NULL AND a.target_user_id = t.id)
			   OR a.audience_type = 'all_users'
			   OR gm.id IS NOT NULL
		),
		audience_stats AS (
			SELECT
				share_id,
				COUNT(*)::INT AS audience_count,
				COUNT(*) FILTER (WHERE audience_type = 'user' AND source_group_id IS NULL)::INT AS target_count,
				COUNT(DISTINCT source_group_id) FILTER (WHERE source_group_id IS NOT NULL)::INT AS group_count,
				BOOL_OR(audience_type = 'all_users') AS all_users,
				BOOL_OR(audience_type = 'group' OR source_group_id IS NOT NULL) AS has_group_source,
				MIN(target_user_id) FILTER (WHERE audience_type = 'user' AND source_group_id IS NULL) AS sample_target_user_id,
				MIN(target_wallet_address) FILTER (WHERE audience_type = 'user' AND source_group_id IS NULL) AS sample_target_wallet
			FROM internal_share_audiences
			GROUP BY share_id
		)
		SELECT
			i.id, i.owner_user_id, i.owner_username, i.name, i.path, i.is_dir, i.permissions, i.expires_at, i.created_at,
			COALESCE(CASE WHEN COALESCE(s.has_group_source, FALSE) THEN s.group_count ELSE s.audience_count END, 0),
			COALESCE(CASE WHEN COALESCE(s.has_group_source, FALSE) THEN s.group_count ELSE s.target_count END, 0),
			COALESCE(s.all_users, FALSE),
			COALESCE(s.has_group_source, FALSE),
			COALESCE(s.sample_target_user_id, ''),
			COALESCE(s.sample_target_wallet, '')
		FROM internal_share_items i
		INNER JOIN accessible_shares ac ON ac.share_id = i.id
		LEFT JOIN audience_stats s ON s.share_id = i.id
		WHERE i.status = 'active'
		  AND i.owner_user_id <> $1
		ORDER BY i.created_at DESC
	`

	rows, err := r.db.QueryContext(ctx, query, targetID)
	if err != nil {
		return nil, fmt.Errorf("failed to query received share items: %w", err)
	}
	defer rows.Close()

	return scanShareItems(rows)
}

func (r *PostgresUserShareRepository) UpdatePathsForOwnerMove(ctx context.Context, ownerID, fromPath, toPath string) error {
	fromPath = strings.TrimSpace(fromPath)
	toPath = strings.TrimSpace(toPath)
	if ownerID == "" || fromPath == "" || toPath == "" || fromPath == toPath {
		return nil
	}

	query := `
		UPDATE internal_share_items
		SET
			path = CASE
				WHEN path = $2 THEN $3
				ELSE $3 || SUBSTRING(path FROM CHAR_LENGTH($2) + 1)
			END,
			name = CASE
				WHEN path = $2 THEN $4
				ELSE name
			END,
			updated_at = NOW()
		WHERE owner_user_id = $1
		  AND status = 'active'
		  AND (path = $2 OR LEFT(path, CHAR_LENGTH($2) + 1) = $2 || '/')
	`
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE internal_shared_resources SET normalized_path=$3||substr(normalized_path,length($2)+1),updated_at=NOW() WHERE owner_user_id=$1 AND (normalized_path=$2 OR left(normalized_path,length($2)+1)=$2||'/')`, ownerID, fromPath, toPath); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, query, ownerID, fromPath, toPath, path.Base(toPath)); err != nil {
		return fmt.Errorf("failed to update share paths for owner move: %w", err)
	}
	return tx.Commit()
}

func (r *PostgresUserShareRepository) DeleteByID(ctx context.Context, id string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin share deletion transaction: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM internal_share_grants WHERE legacy_share_id = $1`, id); err != nil {
		return fmt.Errorf("failed to delete share grant: %w", err)
	}

	result, err := tx.ExecContext(ctx, `DELETE FROM internal_share_items WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("failed to delete share item: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get affected rows: %w", err)
	}
	if rows == 0 {
		return shareuser.ErrShareNotFound
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit share deletion transaction: %w", err)
	}
	return nil
}

func (r *PostgresUserShareRepository) ListAudiencesByShareID(ctx context.Context, shareID string) ([]UserShareAudience, error) {
	query := `
		SELECT a.audience_type, a.target_user_id, a.target_wallet_address, a.source_group_id, COALESCE(g.name, '')
		FROM internal_share_audiences a
		LEFT JOIN address_groups g ON g.id = a.source_group_id
		WHERE a.share_id = $1
		ORDER BY a.created_at ASC, a.id ASC
	`

	rows, err := r.db.QueryContext(ctx, query, shareID)
	if err != nil {
		return nil, fmt.Errorf("failed to query share audiences: %w", err)
	}
	defer rows.Close()

	items := make([]UserShareAudience, 0)
	for rows.Next() {
		var audienceType string
		var targetUserID sql.NullString
		var targetWallet sql.NullString
		var sourceGroupID sql.NullString
		var sourceGroupName string
		if err := rows.Scan(&audienceType, &targetUserID, &targetWallet, &sourceGroupID, &sourceGroupName); err != nil {
			return nil, fmt.Errorf("failed to scan share audience: %w", err)
		}
		aud := UserShareAudience{
			AudienceType: strings.TrimSpace(audienceType),
		}
		if targetUserID.Valid {
			aud.TargetUserID = targetUserID.String
		}
		if targetWallet.Valid {
			aud.TargetWallet = targetWallet.String
		}
		if sourceGroupID.Valid {
			aud.SourceGroupID = sourceGroupID.String
		}
		aud.SourceGroupName = strings.TrimSpace(sourceGroupName)
		items = append(items, aud)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate share audiences: %w", err)
	}
	return items, nil
}

func scanShareItems(rows *sql.Rows) ([]*shareuser.ShareUserItem, error) {
	items := make([]*shareuser.ShareUserItem, 0)
	for rows.Next() {
		item := &shareuser.ShareUserItem{}
		var expiresAt sql.NullTime
		var audienceCount int
		var targetCount int
		var allUsers bool
		var hasGroupSource bool
		var sampleTargetUserID string
		var sampleTargetWallet string
		if err := rows.Scan(
			&item.ID,
			&item.OwnerUserID,
			&item.OwnerUsername,
			&item.Name,
			&item.Path,
			&item.IsDir,
			&item.Permissions,
			&expiresAt,
			&item.CreatedAt,
			&audienceCount,
			&targetCount,
			&allUsers,
			&hasGroupSource,
			&sampleTargetUserID,
			&sampleTargetWallet,
		); err != nil {
			return nil, fmt.Errorf("failed to scan share item: %w", err)
		}
		if expiresAt.Valid {
			item.ExpiresAt = &expiresAt.Time
		}
		item.AudienceCount = audienceCount
		item.TargetCount = targetCount
		item.AllUsers = allUsers
		item.TargetUserID = sampleTargetUserID
		item.TargetWalletAddress = sampleTargetWallet
		item.AudienceType = resolveTargetType(allUsers, targetCount, hasGroupSource)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate share items: %w", err)
	}
	return items, nil
}

func normalizeAudiences(input []UserShareAudience) []UserShareAudience {
	if len(input) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	items := make([]UserShareAudience, 0, len(input))
	for _, raw := range input {
		aud := UserShareAudience{
			AudienceType:  strings.TrimSpace(strings.ToLower(raw.AudienceType)),
			TargetUserID:  strings.TrimSpace(raw.TargetUserID),
			TargetWallet:  strings.TrimSpace(strings.ToLower(raw.TargetWallet)),
			SourceGroupID: strings.TrimSpace(raw.SourceGroupID),
		}
		if aud.AudienceType == "" {
			aud.AudienceType = shareuser.AudienceTypeUser
		}
		switch aud.AudienceType {
		case shareuser.AudienceTypeAllUsers:
			aud.TargetUserID = ""
			aud.TargetWallet = ""
			aud.SourceGroupID = ""
		case shareuser.AudienceTypeGroup:
			if aud.SourceGroupID == "" {
				continue
			}
			aud.TargetUserID = ""
			aud.TargetWallet = ""
		case shareuser.AudienceTypeUser:
			if aud.TargetUserID == "" {
				continue
			}
		default:
			continue
		}
		key := aud.AudienceType + "|" + aud.TargetUserID + "|" + aud.TargetWallet + "|" + aud.SourceGroupID
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		items = append(items, aud)
	}
	return items
}

func makeAudienceID(shareID string, aud UserShareAudience) string {
	h := sha1.New()
	_, _ = h.Write([]byte(shareID))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write([]byte(aud.AudienceType))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write([]byte(aud.TargetUserID))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write([]byte(aud.TargetWallet))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write([]byte(aud.SourceGroupID))
	sum := hex.EncodeToString(h.Sum(nil))
	return "aud_" + sum
}

func resolveTargetType(allUsers bool, targetCount int, hasGroupSource bool) string {
	if allUsers {
		return shareuser.AudienceTypeAllUsers
	}
	if hasGroupSource {
		return "groups"
	}
	if targetCount >= 1 {
		return "addresses"
	}
	return "addresses"
}
