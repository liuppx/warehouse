package config

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateIntegrationsAcceptsRegisteredClient(t *testing.T) {
	loader := NewLoader()
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	secretHash := base64.StdEncoding.EncodeToString(make([]byte, 32))
	cfg := DefaultConfig()
	cfg.Integrations.PublicURL = "https://warehouse.example/"
	cfg.Integrations.ExchangeMasterKey = key
	cfg.Integrations.Clients = []IntegrationClientConfig{{
		ID: "knowledge", Name: "Knowledge", SecretHash: secretHash,
		RedirectURIs:  []string{"https://knowledge.example/warehouse/authorize/callback", "http://localhost:8002/warehouse/authorize/callback"},
		AllowedScopes: []string{"asset:read", "asset:write"},
	}}
	if err := loader.validateIntegrations(cfg); err != nil {
		t.Fatalf("expected integration client config to validate, got %v", err)
	}
	if cfg.Integrations.PublicURL != "https://warehouse.example" {
		t.Fatalf("expected public URL normalization, got %q", cfg.Integrations.PublicURL)
	}
}

func TestValidateIntegrationsRejectsUnsafeOrIncompleteConfig(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{name: "missing exchange key", mutate: func(cfg *Config) {
			cfg.Integrations.PublicURL = "https://warehouse.example"
			cfg.Integrations.Clients = []IntegrationClientConfig{{ID: "knowledge", Name: "Knowledge", SecretHash: base64.StdEncoding.EncodeToString(make([]byte, 32)), RedirectURIs: []string{"https://knowledge.example/callback"}, AllowedScopes: []string{"asset:read"}}}
		}},
		{name: "nonlocal HTTP callback", mutate: func(cfg *Config) {
			cfg.Integrations.PublicURL = "https://warehouse.example"
			cfg.Integrations.ExchangeMasterKey = base64.StdEncoding.EncodeToString(make([]byte, 32))
			cfg.Integrations.Clients = []IntegrationClientConfig{{ID: "knowledge", Name: "Knowledge", SecretHash: base64.StdEncoding.EncodeToString(make([]byte, 32)), RedirectURIs: []string{"http://knowledge.example/callback"}, AllowedScopes: []string{"asset:read"}}}
		}},
		{name: "public URL cannot embed credentials", mutate: func(cfg *Config) {
			cfg.Integrations.PublicURL = "https://operator:secret@warehouse.example"
			cfg.Integrations.ExchangeMasterKey = base64.StdEncoding.EncodeToString(make([]byte, 32))
			cfg.Integrations.Clients = []IntegrationClientConfig{{ID: "knowledge", Name: "Knowledge", SecretHash: base64.StdEncoding.EncodeToString(make([]byte, 32)), RedirectURIs: []string{"https://knowledge.example/callback"}, AllowedScopes: []string{"asset:read"}}}
		}},
		{name: "unsupported scope", mutate: func(cfg *Config) {
			cfg.Integrations.PublicURL = "https://warehouse.example"
			cfg.Integrations.ExchangeMasterKey = base64.StdEncoding.EncodeToString(make([]byte, 32))
			cfg.Integrations.Clients = []IntegrationClientConfig{{ID: "knowledge", Name: "Knowledge", SecretHash: base64.StdEncoding.EncodeToString(make([]byte, 32)), RedirectURIs: []string{"https://knowledge.example/callback"}, AllowedScopes: []string{"asset:delete"}}}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := DefaultConfig()
			test.mutate(cfg)
			if err := NewLoader().validateIntegrations(cfg); err == nil {
				t.Fatal("expected invalid integration configuration to be rejected")
			}
		})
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
