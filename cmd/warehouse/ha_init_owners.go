package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"

	"github.com/spf13/pflag"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/database"
)

func runHAInitOwners(args []string) error {
	flags := pflag.NewFlagSet("ha init-owners", pflag.ContinueOnError)
	flags.StringP("config", "c", "", "Original active node configuration")
	apply := flags.Bool("apply", false, "Insert missing owners after rechecking all user directories")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments to init-owners")
	}
	cfg, err := loadHAConfigFromFlags(flags)
	if err != nil {
		return err
	}
	if cfg.Node.Role != "active" || cfg.Node.ID == "" || cfg.Node.AdvertiseURL == "" {
		return fmt.Errorf("run init-owners on the original active node using its registered node ID and advertise URL")
	}
	db, err := database.NewPostgresDB(cfg.Database)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	result, err := initializeStorageOwners(ctx, db.DB, cfg, *apply)
	if err != nil {
		return err
	}
	printPrettyJSONFromAny(result)
	return nil
}

type ownerInitialization struct {
	Node     string `json:"node"`
	Users    int    `json:"users"`
	Existing int    `json:"existing"`
	Missing  int    `json:"missing"`
	Inserted int64  `json:"inserted"`
	Apply    bool   `json:"apply"`
}

var ownerDirectoryName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func initializeStorageOwners(ctx context.Context, db *sql.DB, cfg *config.Config, apply bool) (ownerInitialization, error) {
	result := ownerInitialization{Node: cfg.Node.ID, Apply: apply}
	root, err := os.OpenRoot(cfg.WebDAV.Directory)
	if err != nil {
		return result, err
	}
	defer root.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: !apply, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	if apply {
		// Re-read the live inventory after excluding concurrent registration and
		// assignment changes. Fail promptly if the maintenance window is busy.
		if _, err = tx.ExecContext(ctx, `LOCK TABLE users, cluster_storage_owners IN SHARE ROW EXCLUSIVE MODE NOWAIT`); err != nil {
			return result, err
		}
	}
	query := `SELECT role, advertise_url FROM cluster_nodes WHERE node_id=$1`
	if apply {
		query += " FOR SHARE NOWAIT"
	}
	var role, address string
	if err := tx.QueryRowContext(ctx, query, cfg.Node.ID).Scan(&role, &address); err != nil {
		return result, err
	}
	if role != "active" || address != cfg.Node.AdvertiseURL {
		return result, fmt.Errorf("original active registration does not match this configuration")
	}
	rows, err := tx.QueryContext(ctx, `SELECT u.id,u.directory,o.directory FROM users u LEFT JOIN cluster_storage_owners o ON u.id=o.owner_user_id ORDER BY u.id`)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	seen := make(map[string]bool)
	for rows.Next() {
		var id, dir string
		var assigned sql.NullString
		if err := rows.Scan(&id, &dir, &assigned); err != nil {
			return result, err
		}
		result.Users++
		key := strings.ToLower(dir)
		if !ownerDirectoryName.MatchString(dir) || seen[key] {
			return result, fmt.Errorf("invalid or duplicate directory for user %q: %q", id, dir)
		}
		seen[key] = true
		if assigned.Valid {
			if assigned.String != dir {
				return result, fmt.Errorf("assigned directory mismatch for user %q", id)
			}
			result.Existing++
			continue
		}
		info, err := root.Lstat(dir)
		if err != nil {
			return result, fmt.Errorf("source directory for user %q: %w", id, err)
		}
		if !info.IsDir() {
			return result, fmt.Errorf("invalid source directory %q for user %q", dir, id)
		}
		result.Missing++
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	if apply {
		inserted, err := tx.ExecContext(ctx, `INSERT INTO cluster_storage_owners(owner_user_id,node_id,directory)
			SELECT u.id,$1,u.directory FROM users u WHERE NOT EXISTS
			(SELECT 1 FROM cluster_storage_owners o WHERE o.owner_user_id=u.id)`, cfg.Node.ID)
		if err != nil {
			return result, err
		}
		result.Inserted, err = inserted.RowsAffected()
		if err != nil {
			return result, err
		}
		if result.Inserted != int64(result.Missing) {
			return result, fmt.Errorf("owner inventory changed")
		}
	}
	return result, tx.Commit()
}
