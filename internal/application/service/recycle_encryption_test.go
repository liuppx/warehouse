package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/yeying-community/warehouse/internal/domain/recycle"
	"github.com/yeying-community/warehouse/internal/domain/user"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"go.uber.org/zap"
)

func TestRecoverWalletContext(t *testing.T) {
	for _, source := range []string{"wallet", "wallet+password", "manual"} {
		t.Run(source, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			u := user.NewUser("owner", "owner")
			u.Directory = "owner"
			u.Permissions = user.FullPermissions()
			raw := "{\"version\":1,\"encrypted\":true,\"passwordSource\":\"" + source + "\",\"cipherSuite\":\"aes-256-gcm\",\"extra\":42}"
			u.UsedSpace = int64(len(raw))
			users := newTestUserRepo()
			if err := users.Save(ctx, u); err != nil {
				t.Fatal(err)
			}
			item := recycle.NewRecycleItem(u.ID, u.Username, "personal", "旧目录", "/personal/旧目录/", true, u.UsedSpace)
			repo := &memoryRecycleRepo{items: map[string]*recycle.RecycleItem{item.Hash: item}}
			svc := NewRecycleService(repo, users, &config.Config{WebDAV: config.WebDAVConfig{Directory: root}}, zap.NewNop())
			src := filepath.Join(root, ".recycle", item.Hash+"_"+item.Name)
			if err := os.MkdirAll(src, 0700); err != nil {
				t.Fatal(err)
			}
			const marker = ".warehouse-crypto.json"
			if err := os.WriteFile(filepath.Join(src, marker), []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			if err := svc.Recover(ctx, u, item.Hash, "restored"); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(root, "owner", "personal", "restored")
			data, err := os.ReadFile(filepath.Join(target, marker))
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(data, &fields); err != nil {
				t.Fatal(err)
			}
			if source == "manual" {
				if string(data) != raw {
					t.Fatal("manual marker changed")
				}
			} else if fields["passwordContext"] != "/personal/旧目录" || fields["extra"] != float64(42) || fields["passwordSource"] != source {
				t.Fatalf("unexpected marker: %s", data)
			}
			if u.UsedSpace != int64(len(data)) {
				t.Fatalf("quota %d != marker size %d", u.UsedSpace, len(data))
			}
			next := target + "-again"
			delta, err := restoreWalletDirectory(u, target, next, "/personal/restored")
			if err != nil || delta != 0 {
				t.Fatalf("second recovery: %d %v", delta, err)
			}
			twice, err := os.ReadFile(filepath.Join(next, marker))
			if err != nil || string(twice) != string(data) {
				t.Fatalf("context changed on second restore: %v", err)
			}
		})
	}
}

func TestRestoreWalletDirectoryLeavesSourceIntactOnFailure(t *testing.T) {
	u := user.NewUser("owner", "owner")
	base := t.TempDir()
	src, dst := filepath.Join(base, "old"), filepath.Join(base, "new")
	for _, path := range []string{src, dst} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	const raw = `{"version":1,"encrypted":true,"passwordSource":"wallet"}`
	marker := filepath.Join(src, ".warehouse-crypto.json")
	if err := os.WriteFile(marker, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	u.UsedSpace = int64(len(raw))
	for _, test := range []struct {
		quota int64
		want  error
	}{{u.UsedSpace, user.ErrQuotaExceeded}, {0, os.ErrExist}} {
		u.Quota = test.quota
		delta, err := restoreWalletDirectory(u, src, dst, "/personal/old")
		if delta != 0 || !errors.Is(err, test.want) {
			t.Fatalf("want %v, got delta %d, %v", test.want, delta, err)
		}
		data, err := os.ReadFile(marker)
		if err != nil || string(data) != raw {
			t.Fatalf("source marker changed: %v", err)
		}
	}
}
