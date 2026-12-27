package main

import (
	"context"
	"fmt"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/pflag"
	"github.com/yeying-community/warehouse/internal/application/service"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/database"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
)

func runHACheckReplicas(args []string) error {
	flags := pflag.NewFlagSet("ha check-replicas", pflag.ContinueOnError)
	file := flags.StringP("config", "c", "", "Local cluster configuration")
	checksum := flags.Bool("checksum", false, "Read current archives and compare SHA-256 with the published checksum")
	rate := flags.Int("mib-per-second", 64, "Archive read limit in MiB per second")
	wait := flags.Duration("wait", 0, "Allow pending versions this long to catch up before the final check")
	if err := flags.Parse(args); err != nil {
		if err == pflag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *file == "" || *rate < 1 || *wait < 0 {
		return fmt.Errorf("expected -c config.yaml, a positive rate and a non-negative wait")
	}
	cfg, err := config.NewLoader().LoadReadOnly(*file, nil)
	if err != nil {
		return err
	}
	if cfg.Node.Role != "cluster" || cfg.Node.ReplicaDirectory == "" {
		return fmt.Errorf("check-replicas requires a cluster node with node.replica_directory enabled")
	}
	db, err := database.NewPostgresDB(cfg.Database)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	node, err := repository.NewPostgresClusterNodeRepository(db.DB).Get(ctx, cfg.Node.ID)
	if err != nil {
		return err
	}
	if node.Role != "cluster" || node.AdvertiseURL != cfg.Node.AdvertiseURL {
		return fmt.Errorf("cluster node registration does not match this configuration")
	}
	owners := repository.NewPostgresStorageOwnerRepository(db.DB, nil)
	if *wait > 0 {
		initial, err := service.CheckStorageReplicas(ctx, cfg, owners, false, *rate)
		if err != nil {
			return err
		}
		if !initial.Healthy() {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(*wait):
			}
		} else if !*checksum {
			printPrettyJSONFromAny(initial)
			return nil
		}
	}
	result, err := service.CheckStorageReplicas(ctx, cfg, owners, *checksum, *rate)
	if err != nil {
		return err
	}
	printPrettyJSONFromAny(result)
	if !result.Healthy() {
		return fmt.Errorf("replica check incomplete or unhealthy; see JSON report")
	}
	return nil
}
