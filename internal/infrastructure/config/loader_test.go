package config

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIntegrationConfigurationUsesNodeWithoutPerAppSettings(t *testing.T) {
	cfg := DefaultConfig()
	loader := NewLoader()
	if err := loader.validateIntegrations(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Identity.NodeURL = "https://node.example/"
	cfg.Integrations.ExchangeMasterKey = base64.StdEncoding.EncodeToString(make([]byte, 32))
	if err := loader.validateIntegrations(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Identity.NodeURL != "https://node.example" {
		t.Fatal("origins not normalized")
	}
	for _, raw := range []string{"", "https://user@node.example", "http://node.example", "https://node.example/path", "https://node.example:99999", "https://node.example#fragment", "https://node.example?query"} {
		invalid := *cfg
		invalid.Identity.NodeURL = raw
		if loader.validateIntegrations(&invalid) == nil {
			t.Errorf("accepted node origin %q", raw)
		}
	}
	cfg.Integrations.ExchangeMasterKey = "invalid"
	if loader.validateIntegrations(cfg) == nil {
		t.Fatal("accepted invalid exchange key")
	}
}

func TestValidateS3RequiresValidConfigMasterKey(t *testing.T) {
	loader := NewLoader()
	cfg := DefaultConfig()
	cfg.S3.Enabled = true
	cfg.S3.CredentialMasterKey = "not-a-base64-encoded-32-byte-key"
	if err := loader.validateS3(cfg); err == nil || !strings.Contains(err.Error(), "s3.credential_master_key") {
		t.Fatalf("expected invalid S3 key to be rejected with its config field name, got %v", err)
	}
}

func TestValidateSharedLoginStateURL(t *testing.T) {
	for _, url := range []string{"redis://127.0.0.1:6379/0", "rediss://redis.example/0"} {
		t.Run(url, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Redis.URL = url
			if err := validateSharedLoginState(cfg); err != nil {
				t.Fatalf("expected Redis URL to be accepted, got %v", err)
			}
		})
	}
}

func TestValidateSharedLoginStateRejectsInvalidURL(t *testing.T) {
	for _, url := range []string{"postgres://127.0.0.1/warehouse", "redis://", "redis://127.0.0.1/not-a-database"} {
		t.Run(url, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Redis.URL = url
			if err := validateSharedLoginState(cfg); err == nil {
				t.Fatal("expected invalid Redis URL to be rejected")
			}
		})
	}
}

func TestValidateSharedLoginStateRequiresKeyPrefix(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Redis.URL = "redis://127.0.0.1:6379/0"
	cfg.Redis.KeyPrefix = " "
	if err := validateSharedLoginState(cfg); err == nil {
		t.Fatal("expected shared login state to require a key prefix")
	}
}

func TestClusterRoleRequiresRedis(t *testing.T) {
	loader := NewLoader()
	cfg := DefaultConfig()
	cfg.Node.Role = "cluster"
	cfg.Node.ID = "warehouse-node-a"
	cfg.Node.AdvertiseURL = "http://127.0.0.1:6065"
	cfg.Node.ForwardingSecret = strings.Repeat("x", 32)
	if err := loader.validateNode(cfg); err == nil || !strings.Contains(err.Error(), "redis.url") {
		t.Fatalf("expected cluster role to require Redis, got %v", err)
	}
	cfg.Redis.URL = "redis://127.0.0.1:6379/0"
	if err := loader.validateNode(cfg); err != nil {
		t.Fatalf("expected cluster role with Redis to validate, got %v", err)
	}
}

func TestLoadSharedLoginStateFromYAML(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	configData := []byte("redis:\n  url: rediss://warehouse:secret@redis.example:6380/2\n  key_prefix: warehouse:test\n")
	if err := os.WriteFile(configPath, configData, 0600); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	if err := NewLoader().LoadFromFile(configPath, cfg); err != nil {
		t.Fatalf("failed to load Redis URL from YAML: %v", err)
	}
	if cfg.Redis.URL != "rediss://warehouse:secret@redis.example:6380/2" {
		t.Fatal("Redis URL was not loaded from YAML")
	}
}

func TestLoadMasterKeysFromYAMLWithoutEnvironmentOverrides(t *testing.T) {
	s3Key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("s", 32)))
	exchangeKey := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("e", 32)))
	root := t.TempDir()
	configPath := filepath.Join(root, "config.yaml")
	dataDir := filepath.Join(root, "webdav")
	configData := []byte("webdav:\n  directory: \"" + dataDir + "\"\nweb3:\n  jwt_secret: \"test-only-jwt-secret-with-at-least-32-chars\"\ns3:\n  credential_master_key: \"" + s3Key + "\"\nidentity:\n  node_url: https://node.example\nintegrations:\n  exchange_master_key: \"" + exchangeKey + "\"\n")
	if err := os.WriteFile(configPath, configData, 0600); err != nil {
		t.Fatal(err)
	}

	// These names were previously supported as overrides. They must not replace
	// the service-owned values in config.yaml.
	t.Setenv("WAREHOUSE_S3_CREDENTIAL_MASTER_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 32))))
	t.Setenv("WAREHOUSE_INTEGRATION_EXCHANGE_MASTER_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("y", 32))))

	cfg, err := NewLoader().Load(configPath, nil)
	if err != nil {
		t.Fatalf("failed to load master keys from YAML: %v", err)
	}
	if cfg.S3.CredentialMasterKey != s3Key {
		t.Fatal("S3 credential master key was not loaded from config.yaml")
	}
	if cfg.Integrations.ExchangeMasterKey != exchangeKey {
		t.Fatal("integration exchange master key was not loaded from config.yaml")
	}
}

func TestValidateWebDAVAutoCreateDirectory(t *testing.T) {
	loader := NewLoader()
	root := t.TempDir()
	target := filepath.Join(root, "webdav")

	cfg := DefaultConfig()
	cfg.WebDAV.Directory = target
	cfg.WebDAV.AutoCreateDirectory = true

	if err := loader.validateWebDAV(cfg); err != nil {
		t.Fatalf("expected directory to be auto-created, got error: %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("expected directory to exist, got error: %v", err)
	}
}

func TestValidateWebDAVRequireExistingDirectory(t *testing.T) {
	loader := NewLoader()
	cfg := DefaultConfig()
	cfg.WebDAV.Directory = filepath.Join(t.TempDir(), "missing")
	cfg.WebDAV.AutoCreateDirectory = false

	if err := loader.validateWebDAV(cfg); err == nil {
		t.Fatalf("expected error when directory is missing and auto creation is disabled")
	}
}

func TestNodeRoleRejectsRetiredActiveStandbyRoles(t *testing.T) {
	loader := NewLoader()
	for _, role := range []string{"active", "standby"} {
		t.Run(role, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Node.Role = role
			if err := loader.validateNode(cfg); err == nil {
				t.Fatalf("expected retired role %q to be rejected", role)
			}
		})
	}
}

func TestLegacyReplicationEnabledIsRejected(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Replication.Enabled = true
	if err := NewLoader().validate(cfg); err == nil || !strings.Contains(err.Error(), "replication.enabled is no longer supported") {
		t.Fatalf("expected deprecated replication config to be rejected, got %v", err)
	}
}

func TestValidateQuotaRejectsInvalidAutoReconcileSettings(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{
			name: "interval",
			mutate: func(cfg *Config) {
				cfg.Quota.AutoReconcileInterval = 0
			},
		},
		{
			name: "batch size",
			mutate: func(cfg *Config) {
				cfg.Quota.AutoReconcileBatchSize = 0
			},
		},
		{
			name: "batch pause",
			mutate: func(cfg *Config) {
				cfg.Quota.AutoReconcileBatchPause = -time.Second
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			loader := NewLoader()
			cfg := DefaultConfig()
			cfg.Quota.AutoReconcileEnabled = true
			tc.mutate(cfg)

			if err := loader.validateQuota(cfg); err == nil {
				t.Fatalf("expected invalid quota setting to be rejected")
			}
		})
	}
}

func TestReadOnlyChecksDoNotCreateStorageDirectory(t *testing.T) {
	t.Setenv("WAREHOUSE_S3_ENABLED", "false")
	t.Setenv("WEBDAV_DIRECTORY", "")
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	missing := filepath.Join(dir, "unmounted")
	if err := os.WriteFile(cfg, []byte("webdav:\n  directory: "+missing+"\n  auto_create_directory: true\nweb3:\n  jwt_secret: test-only-jwt-secret-with-at-least-32-chars\n"), 0600); err != nil {
		t.Fatal(err)
	}
	l := NewLoader()
	if _, err := l.LoadReadOnly(cfg, nil); err == nil || !strings.Contains(err.Error(), "directory does not exist") {
		t.Fatalf("want missing storage error, got %v", err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("unexpected storage directory")
	}
	if _, err := l.Load(cfg, nil); err != nil {
		t.Fatal(err)
	}
}

func TestQuotaNotificationScheduleIndependentOfReconciliation(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Quota.NotificationCheckInterval != 5*time.Minute {
		t.Fatalf("unexpected default: %v", cfg.Quota.NotificationCheckInterval)
	}
	cfg.Quota.AutoReconcileEnabled = false
	cfg.Quota.NotificationCheckInterval = 0
	if NewLoader().validateQuota(cfg) == nil {
		t.Fatal("zero notification interval must fail even with disk reconciliation off")
	}
}
