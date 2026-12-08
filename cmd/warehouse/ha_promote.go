package main

import (
	"context"
	"fmt"
	"math"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/pflag"
	"github.com/yeying-community/warehouse/internal/application/service"
	"github.com/yeying-community/warehouse/internal/infrastructure/database"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
)

func runHAPromoteReplica(args []string) error {
	flags := pflag.NewFlagSet("ha promote-replica", pflag.ContinueOnError)
	flags.StringP("config", "c", "", "Target node configuration")
	owner := flags.String("owner-id", "", "Storage owner's users.id")
	source := flags.String("source-node", "", "Current owner node ID")
	epoch := flags.Int64("epoch", 0, "Current ownership epoch")
	sourceStopped := flags.Bool("source-stopped", false, "Confirm the source process is stopped or isolated from writing")
	if err := flags.Parse(args); err != nil {
		if err == pflag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || strings.TrimSpace(*owner) == "" || strings.TrimSpace(*source) == "" || *epoch <= 0 || *epoch == math.MaxInt64 || !*sourceStopped {
		return fmt.Errorf("promotion requires --owner-id, --source-node, a valid --epoch and --source-stopped")
	}
	cfg, err := loadHAConfigFromFlags(flags)
	if err != nil {
		return err
	}
	if cfg.Node.Role != "cluster" || cfg.Node.ReplicaDirectory == "" || cfg.Node.ID == *source {
		return fmt.Errorf("use the target cluster node's configuration with node.replica_directory enabled")
	}
	db, err := database.NewPostgresDB(cfg.Database)
	if err != nil {
		return err
	}
	defer db.Close()
	// The archive check reads recycle metadata while the promotion transaction
	// pins the assignment and quota, including with a one-connection pool.
	lockDB, err := database.NewPostgresDB(cfg.Database)
	if err != nil {
		return err
	}
	defer lockDB.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	result, err := service.PromoteStorageReplica(ctx, cfg,
		repository.NewPostgresStorageOwnerRepository(db.DB, lockDB.DB), repository.NewPostgresRecycleRepository(db.DB),
		*owner, *source, *epoch)
	if err != nil {
		return fmt.Errorf("promote replica: %w", err)
	}
	printPrettyJSONFromAny(result)
	return nil
}
