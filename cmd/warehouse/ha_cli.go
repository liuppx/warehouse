package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/pflag"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
)

func runHACommand(args []string) error {
	if len(args) == 0 {
		printHAHelp()
		return nil
	}
	switch args[0] {
	case "init-owners":
		return runHAInitOwners(args[1:])
	case "check-replicas":
		return runHACheckReplicas(args[1:])
	case "promote-replica":
		return runHAPromoteReplica(args[1:])
	case "-h", "--help", "help":
		printHAHelp()
		return nil
	default:
		return fmt.Errorf("unsupported ha subcommand %q", args[0])
	}
}

func loadHAConfigFromFlags(flags *pflag.FlagSet) (*config.Config, error) {
	configFile, _ := flags.GetString("config")
	if strings.TrimSpace(configFile) == "" {
		return nil, fmt.Errorf("config file is required, use -c config.yaml")
	}
	return loadConfig(configFile, nil)
}

func printHAHelp() {
	fmt.Println("Usage:")
	fmt.Println("  warehouse ha init-owners -c config.yaml [--apply]")
	fmt.Println("  warehouse ha check-replicas -c config.yaml [--checksum] [--mib-per-second 64] [--wait 30s]")
	fmt.Println("  warehouse ha promote-replica -c config.yaml --owner-id ID --source-node ID --epoch N --source-stopped")
}

func printPrettyJSONFromAny(data any) {
	body, err := json.Marshal(data)
	if err != nil {
		fmt.Printf("{\"error\":%q}\n", err.Error())
		return
	}
	var value any
	if json.Unmarshal(body, &value) != nil {
		fmt.Println(string(body))
		return
	}
	pretty, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		fmt.Println(string(body))
		return
	}
	fmt.Println(string(pretty))
}
