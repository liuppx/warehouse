package main

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/pflag"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"github.com/yeying-community/warehouse/internal/infrastructure/database"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
)

func runNotificationsCommand(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		fmt.Println("warehouse notifications <status|cleanup-shares|retry-failed> -c config.yaml [--apply]")
		return nil
	}
	op := args[0]
	flags := pflag.NewFlagSet("notifications "+op, pflag.ContinueOnError)
	file := flags.StringP("config", "c", "", "Configuration file")
	apply := flags.Bool("apply", false, "Apply the operation (default only counts affected rows)")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if *file == "" || flags.NArg() != 0 || (op != "status" && op != "cleanup-shares" && op != "retry-failed") || (op == "status" && *apply) {
		return fmt.Errorf("expected status, cleanup-shares or retry-failed with -c config.yaml; only the latter two accept --apply")
	}
	cfg, err := config.NewLoader().LoadReadOnly(*file, nil)
	if err != nil {
		return err
	}
	db, err := database.NewPostgresDB(cfg.Database)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repo := repository.NewPostgresNotificationRepository(db.DB)
	var count int64
	switch op {
	case "status":
		rows, err := repo.OutboxStatus(ctx)
		if err != nil {
			return err
		}
		printPrettyJSONFromAny(rows)
		return nil
	case "cleanup-shares":
		count, err = repo.ExpireStaleShares(ctx, *apply)
	case "retry-failed":
		count, err = repo.RetryFailedNotifications(ctx, *apply)
	}
	if err != nil {
		return err
	}
	printPrettyJSONFromAny(map[string]any{"operation": op, "apply": *apply, "count": count})
	return nil
}
