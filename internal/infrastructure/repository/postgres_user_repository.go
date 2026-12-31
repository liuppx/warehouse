package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/yeying-community/warehouse/internal/domain/user"
	"github.com/yeying-community/warehouse/internal/infrastructure/database"
)

// PostgresUserRepository PostgreSQL 用户仓储
type PostgresUserRepository struct {
	db           *database.PostgresDB
	activity     activityThrottle
	newUserNode  string
	quotaChanged func(string)
}

// NewPostgresUserRepository 创建 PostgreSQL 用户仓储
func NewPostgresUserRepository(db *database.PostgresDB) (*PostgresUserRepository, error) {
	return &PostgresUserRepository{db: db}, nil
}

func (r *PostgresUserRepository) SetNewUserStorageNode(node string) { r.newUserNode = node }

// FindByUsername 根据用户名查找用户
func (r *PostgresUserRepository) FindByUsername(ctx context.Context, username string) (*user.User, error) {
	query := `
		SELECT id, username, password, identity_did, wallet_address, email, directory, permissions,
		       quota, used_space, created_at, updated_at, COALESCE(a.status,'active'),
		       a.disabled_at, a.last_login_at, a.last_activity_at, a.last_storage_write_at
		FROM users LEFT JOIN user_activity a ON a.user_id=users.id
		WHERE username = $1
	`

	u := &user.User{}
	var walletAddress sql.NullString
	var identityDID sql.NullString
	var password sql.NullString
	var email sql.NullString
	var permissionsStr string

	err := r.db.DB.QueryRowContext(ctx, query, username).Scan(
		&u.ID,
		&u.Username,
		&password,
		&identityDID,
		&walletAddress,
		&email,
		&u.Directory,
		&permissionsStr,
		&u.Quota,
		&u.UsedSpace,
		&u.CreatedAt,
		&u.UpdatedAt, &u.AccountStatus, &u.DisabledAt, &u.LastLoginAt, &u.LastActivityAt, &u.LastStorageWriteAt,
	)

	if err == sql.ErrNoRows {
		return nil, user.ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query user: %w", err)
	}

	u.Password = password.String
	u.IdentityDID = identityDID.String
	u.WalletAddress = walletAddress.String
	u.Email = email.String
	u.Permissions = user.ParsePermissions(permissionsStr)

	// 加载用户规则
	rules, err := r.loadUserRules(ctx, u.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to load user rules: %w", err)
	}
	u.Rules = rules

	return u, nil
}

// FindByWalletAddress 根据钱包地址查找用户
func (r *PostgresUserRepository) FindByWalletAddress(ctx context.Context, address string) (*user.User, error) {
	query := `
		SELECT id, username, password, identity_did, wallet_address, email, directory, permissions,
		       quota, used_space, created_at, updated_at, COALESCE(a.status,'active'),
		       a.disabled_at, a.last_login_at, a.last_activity_at, a.last_storage_write_at
		FROM users LEFT JOIN user_activity a ON a.user_id=users.id
		WHERE LOWER(wallet_address) = LOWER($1)
	`

	u := &user.User{}
	var walletAddress sql.NullString
	var identityDID sql.NullString
	var password sql.NullString
	var email sql.NullString
	var permissionsStr string

	err := r.db.DB.QueryRowContext(ctx, query, address).Scan(
		&u.ID,
		&u.Username,
		&password,
		&identityDID,
		&walletAddress,
		&email,
		&u.Directory,
		&permissionsStr,
		&u.Quota,
		&u.UsedSpace,
		&u.CreatedAt,
		&u.UpdatedAt, &u.AccountStatus, &u.DisabledAt, &u.LastLoginAt, &u.LastActivityAt, &u.LastStorageWriteAt,
	)

	if err == sql.ErrNoRows {
		return nil, user.ErrUserNotFound
	}

	if err != nil {
		return nil, fmt.Errorf("failed to query user: %w", err)
	}

	u.Password = password.String
	u.IdentityDID = identityDID.String
	u.WalletAddress = walletAddress.String
	u.Email = email.String
	u.Permissions = user.ParsePermissions(permissionsStr)

	// 加载用户规则
	rules, err := r.loadUserRules(ctx, u.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to load user rules: %w", err)
	}
	u.Rules = rules

	return u, nil
}

// FindByEmail 根据邮箱查找用户
func (r *PostgresUserRepository) FindByEmail(ctx context.Context, emailAddress string) (*user.User, error) {
	query := `
		SELECT id, username, password, identity_did, wallet_address, email, directory, permissions,
		       quota, used_space, created_at, updated_at, COALESCE(a.status,'active'),
		       a.disabled_at, a.last_login_at, a.last_activity_at, a.last_storage_write_at
		FROM users LEFT JOIN user_activity a ON a.user_id=users.id
		WHERE LOWER(email) = LOWER($1)
	`

	u := &user.User{}
	var walletAddress sql.NullString
	var identityDID sql.NullString
	var password sql.NullString
	var email sql.NullString
	var permissionsStr string

	err := r.db.DB.QueryRowContext(ctx, query, emailAddress).Scan(
		&u.ID,
		&u.Username,
		&password,
		&identityDID,
		&walletAddress,
		&email,
		&u.Directory,
		&permissionsStr,
		&u.Quota,
		&u.UsedSpace,
		&u.CreatedAt,
		&u.UpdatedAt, &u.AccountStatus, &u.DisabledAt, &u.LastLoginAt, &u.LastActivityAt, &u.LastStorageWriteAt,
	)

	if err == sql.ErrNoRows {
		return nil, user.ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query user: %w", err)
	}

	u.Password = password.String
	u.IdentityDID = identityDID.String
	u.WalletAddress = walletAddress.String
	u.Email = email.String
	u.Permissions = user.ParsePermissions(permissionsStr)

	rules, err := r.loadUserRules(ctx, u.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to load user rules: %w", err)
	}
	u.Rules = rules

	return u, nil
}

// FindByID 根据ID查找用户
func (r *PostgresUserRepository) FindByID(ctx context.Context, id string) (*user.User, error) {
	query := `
		SELECT id, username, password, identity_did, wallet_address, email, directory, permissions,
		       quota, used_space, created_at, updated_at, COALESCE(a.status,'active'),
		       a.disabled_at, a.last_login_at, a.last_activity_at, a.last_storage_write_at
		FROM users LEFT JOIN user_activity a ON a.user_id=users.id
		WHERE id = $1
	`

	u := &user.User{}
	var walletAddress sql.NullString
	var identityDID sql.NullString
	var password sql.NullString
	var email sql.NullString
	var permissionsStr string

	err := r.db.DB.QueryRowContext(ctx, query, id).Scan(
		&u.ID,
		&u.Username,
		&password,
		&identityDID,
		&walletAddress,
		&email,
		&u.Directory,
		&permissionsStr,
		&u.Quota,
		&u.UsedSpace,
		&u.CreatedAt,
		&u.UpdatedAt, &u.AccountStatus, &u.DisabledAt, &u.LastLoginAt, &u.LastActivityAt, &u.LastStorageWriteAt,
	)

	if err == sql.ErrNoRows {
		return nil, user.ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query user: %w", err)
	}

	u.Password = password.String
	u.IdentityDID = identityDID.String
	u.WalletAddress = walletAddress.String
	u.Email = email.String
	u.Permissions = user.ParsePermissions(permissionsStr)

	// 加载用户规则
	rules, err := r.loadUserRules(ctx, u.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to load user rules: %w", err)
	}
	u.Rules = rules

	return u, nil
}

// Save 保存用户
func (r *PostgresUserRepository) Save(ctx context.Context, u *user.User) error {
	tx, err := r.db.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	// 检查用户是否存在
	var exists bool
	err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM users WHERE id = $1)", u.ID).Scan(&exists)
	if err != nil {
		return fmt.Errorf("failed to check user existence: %w", err)
	}

	var walletAddress *string
	if u.WalletAddress != "" {
		walletAddress = &u.WalletAddress
	}

	var identityDID *string
	if u.IdentityDID != "" {
		identityDID = &u.IdentityDID
	}

	var email *string
	if u.Email != "" {
		email = &u.Email
	}

	var password *string
	if u.Password != "" {
		password = &u.Password
	}

	if exists {
		// 更新用户
		query := `
			UPDATE users
			SET username = $1, password = $2, identity_did = $3, wallet_address = $4, email = $5, directory = $6,
			    permissions = $7, quota = $8, used_space = $9
			WHERE id = $10
		`
		_, err = tx.ExecContext(ctx, query,
			u.Username,
			password,
			identityDID,
			walletAddress,
			email,
			u.Directory,
			u.Permissions.String(),
			u.Quota,
			u.UsedSpace,
			u.ID,
		)
	} else {
		// 插入新用户
		query := `
			INSERT INTO users (id, username, password, identity_did, wallet_address, email, directory, permissions, quota, used_space, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		`
		_, err = tx.ExecContext(ctx, query,
			u.ID,
			u.Username,
			password,
			identityDID,
			walletAddress,
			email,
			u.Directory,
			u.Permissions.String(),
			u.Quota,
			u.UsedSpace,
			u.CreatedAt,
			u.UpdatedAt,
		)
	}

	if err != nil {
		if strings.Contains(err.Error(), "unique") {
			if strings.Contains(err.Error(), "username") {
				return user.ErrDuplicateUsername
			}
			if strings.Contains(err.Error(), "wallet_address") {
				return user.ErrDuplicateAddress
			}
			if strings.Contains(err.Error(), "email") {
				return user.ErrDuplicateEmail
			}
		}
		return fmt.Errorf("failed to save user: %w", err)
	}

	if !exists && r.newUserNode != "" {
		if err := r.assignNewUserStorage(ctx, tx, u); err != nil {
			return err
		}
	}
	// 删除旧规则
	_, err = tx.ExecContext(ctx, "DELETE FROM user_rules WHERE user_id = $1", u.ID)
	if err != nil {
		return fmt.Errorf("failed to delete old rules: %w", err)
	}

	// 插入新规则
	if len(u.Rules) > 0 {
		for _, rule := range u.Rules {
			query := `
				INSERT INTO user_rules (user_id, path, permissions, regex)
				VALUES ($1, $2, $3, $4)
			`
			_, err = tx.ExecContext(ctx, query, u.ID, rule.Path, rule.Permissions.String(), rule.Regex)
			if err != nil {
				return fmt.Errorf("failed to insert rule: %w", err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	r.NotifyQuotaChanged(u.Username)
	return nil
}

func (r *PostgresUserRepository) assignNewUserStorage(ctx context.Context, tx *sql.Tx, u *user.User) error {
	const query = `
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
	`
	result, err := tx.ExecContext(ctx, query, u.ID, r.newUserNode, u.Directory)
	if err != nil {
		return fmt.Errorf("assign new user storage and replica: %w", err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("verify new user storage assignment: %w", err)
	}
	if inserted != 1 {
		return errors.New("cannot create user storage without a healthy replica node")
	}
	return nil
}

// Delete 删除用户
func (r *PostgresUserRepository) Delete(ctx context.Context, username string) error {
	query := "DELETE FROM users WHERE username = $1"
	result, err := r.db.DB.ExecContext(ctx, query, username)
	if err != nil {
		return fmt.Errorf("failed to delete user: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get affected rows: %w", err)
	}

	if rows == 0 {
		return user.ErrUserNotFound
	}

	return nil
}

// List 列出所有用户
func (r *PostgresUserRepository) List(ctx context.Context) ([]*user.User, error) {
	query := `
		SELECT id, username, password, identity_did, wallet_address, email, directory, permissions,
		       quota, used_space, created_at, updated_at, COALESCE(a.status,'active'),
		       a.disabled_at, a.last_login_at, a.last_activity_at, a.last_storage_write_at
		FROM users LEFT JOIN user_activity a ON a.user_id=users.id
		ORDER BY created_at DESC
	`

	rows, err := r.db.DB.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to query users: %w", err)
	}
	defer rows.Close()

	var users []*user.User

	for rows.Next() {
		u := &user.User{}
		var walletAddress sql.NullString
		var identityDID sql.NullString
		var password sql.NullString
		var email sql.NullString
		var permissionsStr string

		err := rows.Scan(
			&u.ID,
			&u.Username,
			&password,
			&identityDID,
			&walletAddress,
			&email,
			&u.Directory,
			&permissionsStr,
			&u.Quota,
			&u.UsedSpace,
			&u.CreatedAt,
			&u.UpdatedAt, &u.AccountStatus, &u.DisabledAt, &u.LastLoginAt, &u.LastActivityAt, &u.LastStorageWriteAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan user: %w", err)
		}

		u.Password = password.String
		u.IdentityDID = identityDID.String
		u.WalletAddress = walletAddress.String
		u.Email = email.String
		u.Permissions = user.ParsePermissions(permissionsStr)

		// 加载用户规则
		rules, err := r.loadUserRules(ctx, u.ID)
		if err != nil {
			return nil, fmt.Errorf("failed to load user rules: %w", err)
		}
		u.Rules = rules

		users = append(users, u)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate rows: %w", err)
	}

	return users, nil
}

func (r *PostgresUserRepository) SetQuotaChanged(fn func(string)) { r.quotaChanged = fn }

func (r *PostgresUserRepository) NotifyQuotaChanged(username string) {
	if r.quotaChanged != nil {
		r.quotaChanged(username)
	}
}

// UpdateUsedSpace 更新用户已使用空间
func (r *PostgresUserRepository) UpdateUsedSpace(ctx context.Context, username string, usedSpace int64) error {
	query := "UPDATE users SET used_space = $1 WHERE username = $2"
	result, err := r.db.DB.ExecContext(ctx, query, usedSpace, username)
	if err != nil {
		return fmt.Errorf("failed to update used space: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get affected rows: %w", err)
	}

	if rows == 0 {
		return user.ErrUserNotFound
	}

	r.NotifyQuotaChanged(username)
	return nil
}

// UpdateUsedSpaceDelta 按增量更新用户已使用空间，并返回更新后的值
func (r *PostgresUserRepository) UpdateUsedSpaceDelta(ctx context.Context, username string, delta int64) (int64, error) {
	query := `
		UPDATE users
		SET used_space = GREATEST(used_space + $1, 0)
		WHERE username = $2
		RETURNING used_space
	`

	var usedSpace int64
	if err := r.db.DB.QueryRowContext(ctx, query, delta, username).Scan(&usedSpace); err != nil {
		if err == sql.ErrNoRows {
			return 0, user.ErrUserNotFound
		}
		return 0, fmt.Errorf("failed to update used space delta: %w", err)
	}

	r.NotifyQuotaChanged(username)
	return usedSpace, nil
}

// ReserveUsedSpaceDelta atomically applies a quota-checked delta.
func (r *PostgresUserRepository) ReserveUsedSpaceDelta(ctx context.Context, username string, delta int64) (int64, error) {
	query := `
		UPDATE users
		SET used_space = used_space + $1
		WHERE username = $2 AND used_space + $1 >= 0
		  AND (quota = 0 OR used_space + $1 <= quota)
		RETURNING used_space
	`
	var usedSpace int64
	if err := r.db.DB.QueryRowContext(ctx, query, delta, username).Scan(&usedSpace); err != nil {
		if err == sql.ErrNoRows {
			return 0, user.ErrQuotaExceeded
		}
		return 0, fmt.Errorf("failed to reserve used space delta: %w", err)
	}
	return usedSpace, nil
}

func (r *PostgresUserRepository) ReleaseUsedSpaceDelta(ctx context.Context, username string, delta int64) error {
	_, err := r.UpdateUsedSpaceDelta(ctx, username, -delta)
	return err
}

// UpdateQuota 更新用户配额
func (r *PostgresUserRepository) UpdateQuota(ctx context.Context, username string, quota int64) error {
	query := "UPDATE users SET quota = $1 WHERE username = $2"
	result, err := r.db.DB.ExecContext(ctx, query, quota, username)
	if err != nil {
		return fmt.Errorf("failed to update quota: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get affected rows: %w", err)
	}

	if rows == 0 {
		return user.ErrUserNotFound
	}

	r.NotifyQuotaChanged(username)
	return nil
}

// loadUserRules 加载用户规则
func (r *PostgresUserRepository) loadUserRules(ctx context.Context, userID string) ([]*user.Rule, error) {
	query := "SELECT path, permissions, regex FROM user_rules WHERE user_id = $1 ORDER BY id"

	rows, err := r.db.DB.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("failed to query user rules: %w", err)
	}
	defer rows.Close()

	var rules []*user.Rule
	for rows.Next() {
		rule := &user.Rule{}
		var permissionsStr string

		err := rows.Scan(&rule.Path, &permissionsStr, &rule.Regex)
		if err != nil {
			return nil, fmt.Errorf("failed to scan rule: %w", err)
		}

		rule.Permissions = user.ParsePermissions(permissionsStr)
		rules = append(rules, rule)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate rules: %w", err)
	}

	return rules, nil
}
