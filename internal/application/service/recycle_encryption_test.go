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
			delta, err := restoreWalletDirectory(context.Background(), u, target, next, "/personal/restored")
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
		delta, err := restoreWalletDirectory(context.Background(), u, src, dst, "/personal/old")
		if delta != 0 || !errors.Is(err, test.want) {
			t.Fatalf("want %v, got delta %d, %v", test.want, delta, err)
		}
		data, err := os.ReadFile(marker)
		if err != nil || string(data) != raw {
			t.Fatalf("source marker changed: %v", err)
		}
	}
}

func TestRestoreNestedWalletDirectories(t *testing.T) {
	const (
		wallet = `{"version":1,"encrypted":true,"passwordSource":"wallet","extra":1}`
		extra  = `{"version":1,"encrypted":true,"passwordSource":"wallet+password"}`
		pinned = `{"version":1,"encrypted":true,"passwordSource":"wallet","passwordContext":"/personal/before"}`
		manual = `{"version":1,"encrypted":true,"passwordSource":"manual"}`
	)
	base := t.TempDir()
	src, dst := filepath.Join(base, "deleted"), filepath.Join(base, "new")
	original := map[string]string{"a": wallet, "多级/更深": extra, "b": pinned, "c": manual}
	for dir, raw := range original {
		if err := os.MkdirAll(filepath.Join(src, dir), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, dir, walletMarkerName), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(src, "a", "note"), []byte("ciphertext"), 0600); err != nil {
		t.Fatal(err)
	}
	read := func(file string) string {
		t.Helper()
		got, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return string(got)
	}
	checkOriginal := func() {
		t.Helper()
		for dir, raw := range original {
			if read(filepath.Join(src, dir, walletMarkerName)) != raw {
				t.Fatalf("unexpected change in %s", dir)
			}
		}
	}
	u := user.NewUser("owner", "owner")
	recoverDir := func(ctx context.Context) (int64, error) {
		return restoreWalletDirectory(ctx, u, src, dst, "/personal/原名/")
	}
	// Each marker fits separately but the two together exceed the quota.
	u.Quota = 55
	if delta, err := recoverDir(t.Context()); !errors.Is(err, user.ErrQuotaExceeded) || delta != 0 {
		t.Fatalf("quota: %d %v", delta, err)
	}
	checkOriginal()
	u.Quota = 0
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := recoverDir(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	checkOriginal()
	if err := os.Mkdir(dst, 0700); err != nil {
		t.Fatal(err)
	}
	if delta, err := recoverDir(t.Context()); !errors.Is(err, os.ErrExist) || delta != 0 {
		t.Fatalf("conflict: %d %v", delta, err)
	}
	checkOriginal()
	if err := os.Remove(dst); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "external")
	if err := os.WriteFile(outside, []byte(wallet), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(src, walletMarkerName)
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, err := recoverDir(t.Context()); err == nil || read(outside) != wallet {
		t.Fatal("invalid marker followed")
	}
	checkOriginal()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	delta, err := recoverDir(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for dir, raw := range original {
		got := read(filepath.Join(dst, dir, walletMarkerName))
		total += int64(len(got) - len(raw))
		if raw == pinned || raw == manual {
			if got != raw {
				t.Fatalf("changed marker in %s", dir)
			}
			continue
		}
		var fields map[string]any
		if json.Unmarshal([]byte(got), &fields) != nil || fields["passwordContext"] != "/personal/原名/"+dir {
			t.Fatalf("wrong context in %s", dir)
		}
	}
	if delta != total || total <= 0 || read(filepath.Join(dst, "a", "note")) != "ciphertext" {
		t.Fatal("incorrect size delta or file changed")
	}
	if delta, err = restoreWalletDirectory(t.Context(), u, dst, src, "/personal/new"); err != nil || delta != 0 {
		t.Fatalf("second recovery: %d %v", delta, err)
	}
}
