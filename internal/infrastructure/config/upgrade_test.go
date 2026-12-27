package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestUpgradeRemovesObsoletePublicURL(t *testing.T) {
	const key = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	const old = `server:
  port: 6065
identity:
  node_url: "https://node.example"
integrations:
  public_url: "https://warehouse.example"
  exchange_master_key: "` + key + `"
extra: "unrelated" # preserved
`
	dir := t.TempDir()
	source, target := filepath.Join(dir, "source"), filepath.Join(dir, "target")
	if err := os.WriteFile(source, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	if err := UpgradeConfig(source, ""); err != nil {
		t.Fatal(err)
	}
	if err := UpgradeConfig(source, target); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	if err := NewLoader().LoadFromFile(target, cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Port != 6065 || cfg.Integrations.ExchangeMasterKey != key {
		t.Fatal("port or exchange key not preserved")
	}
	original, err := os.ReadFile(source)
	if err != nil || string(original) != old {
		t.Fatal("source changed")
	}
	migrated, err := os.ReadFile(target)
	if err != nil || !bytes.Contains(migrated, []byte(`extra: "unrelated" # preserved`)) || bytes.Contains(migrated, []byte("public_url:")) || bytes.Count(migrated, []byte("exchange_master_key:")) != 1 {
		t.Fatal("unexpected YAML changes")
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("expected private configuration")
	}
	repeated, err := removePublicURL(migrated)
	if err != nil || !bytes.Equal(repeated, migrated) {
		t.Fatal("migration is not idempotent")
	}
}

func TestUpgradeRemovesBothRetiredPublicOrigins(t *testing.T) {
	input := []byte("server:\n  public_url: https://a.example\nintegrations:\n  public_url: https://b.example\n")
	got, err := removePublicURL(input)
	if err != nil || bytes.Contains(got, []byte("public_url:")) {
		t.Fatal("expected both retired origins to be removed")
	}
}

func TestUpgradeRejectsAmbiguousYAMLBeforeCopy(t *testing.T) {
	for _, raw := range []string{
		"integrations:\n  public_url: https://old.example\n  public_url: https://other.example\n",
		"integrations:\n  public_url: https://old.example\n---\nserver:\n  port: 6065\n",
		"integrations:\n  exchange_master_key: invalid\n",
	} {
		dir := t.TempDir()
		source, target := filepath.Join(dir, "source"), filepath.Join(dir, "target")
		if err := os.WriteFile(source, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if UpgradeConfig(source, "") == nil || UpgradeConfig(source, target) == nil {
			t.Fatal("invalid configuration accepted")
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatal("invalid configuration was copied")
		}
	}
}
