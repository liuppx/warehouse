package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yeying-community/warehouse/internal/domain/recycle"
	"github.com/yeying-community/warehouse/internal/domain/user"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
	"go.uber.org/zap"
)

func TestRecycleRemoveReleasesUsedSpace(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	cfg := &config.Config{
		WebDAV: config.WebDAVConfig{
			Directory: rootDir,
		},
	}

	userRepo := newTestUserRepo()
	u := user.NewUser("alice", "alice")
	u.Permissions = user.FullPermissions()
	u.Quota = 100
	u.UsedSpace = 95
	if err := userRepo.Save(context.Background(), u); err != nil {
		t.Fatalf("save user: %v", err)
	}

	recycleRepo := &memoryRecycleRepo{items: map[string]*recycle.RecycleItem{}}
	item := recycle.NewRecycleItem(u.ID, u.Username, "alice", "old.txt", "/personal/old.txt", false, 10)
	recycleRepo.items[item.Hash] = item

	recycleDir := filepath.Join(rootDir, ".recycle")
	if err := os.MkdirAll(recycleDir, 0o755); err != nil {
		t.Fatalf("mkdir recycle dir: %v", err)
	}
	recyclePath := filepath.Join(recycleDir, item.Hash+"_"+item.Name)
	if err := os.WriteFile(recyclePath, []byte("1234567890"), 0o644); err != nil {
		t.Fatalf("seed recycle file: %v", err)
	}

	svc := NewRecycleService(
		recycleRepo,
		userRepo,
		cfg,
		zap.NewNop(),
	)

	if err := svc.Remove(context.Background(), u, item.Hash); err != nil {
		t.Fatalf("remove recycle item: %v", err)
	}

	if u.UsedSpace != 85 {
		t.Fatalf("expected used space to become 85, got %d", u.UsedSpace)
	}
}

func TestRecycleListDirectoryAndRejectsTraversal(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	cfg := &config.Config{WebDAV: config.WebDAVConfig{Directory: rootDir}}
	u := user.NewUser("alice", "alice")
	u.Permissions = user.FullPermissions()
	item := recycle.NewRecycleItem(u.ID, u.Username, "alice", "deleted", "/personal/deleted", true, 0)
	recycleRepo := &memoryRecycleRepo{items: map[string]*recycle.RecycleItem{item.Hash: item}}
	recyclePath := filepath.Join(rootDir, ".recycle", item.Hash+"_"+item.Name)
	if err := os.MkdirAll(filepath.Join(recyclePath, "nested"), 0o755); err != nil {
		t.Fatalf("mkdir recycle tree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(recyclePath, "nested", "file.txt"), []byte("content"), 0o644); err != nil {
		t.Fatalf("write recycle file: %v", err)
	}
	svc := NewRecycleService(recycleRepo, nil, cfg, zap.NewNop())

	entries, err := svc.ListDirectory(context.Background(), u, item.Hash, "")
	if err != nil {
		t.Fatalf("list recycle directory: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "nested" || !entries[0].IsDir {
		t.Fatalf("unexpected directory entries: %#v", entries)
	}
	entries, err = svc.ListDirectory(context.Background(), u, item.Hash, entries[0].Path)
	if err != nil {
		t.Fatalf("list nested recycle directory: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "file.txt" || entries[0].IsDir {
		t.Fatalf("unexpected nested entries: %#v", entries)
	}
	if _, err := svc.ListDirectory(context.Background(), u, item.Hash, "../outside"); err == nil {
		t.Fatal("expected traversal path to be rejected")
	}
}

func TestRecycleRecoverDirectoryWithNewNamePreservesContents(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	u := user.NewUser("alice", "alice")
	u.Directory = "alice"
	u.Permissions = user.FullPermissions()
	item := recycle.NewRecycleItem(u.ID, u.Username, "personal", "secure", "/personal/secure", true, 0)
	recycleRepo := &memoryRecycleRepo{items: map[string]*recycle.RecycleItem{item.Hash: item}}
	recyclePath := filepath.Join(rootDir, ".recycle", item.Hash+"_"+item.Name)
	if err := os.MkdirAll(recyclePath, 0o755); err != nil {
		t.Fatalf("mkdir recycle directory: %v", err)
	}
	marker := filepath.Join(recyclePath, ".warehouse-crypto.json")
	if err := os.WriteFile(marker, []byte(`{"encrypted":true}`), 0o600); err != nil {
		t.Fatalf("write encryption marker: %v", err)
	}
	targetDir := filepath.Join(rootDir, "alice", "personal", "secure")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir conflicting target: %v", err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatalf("write conflicting target content: %v", err)
	}

	svc := NewRecycleService(recycleRepo, nil, &config.Config{WebDAV: config.WebDAVConfig{Directory: rootDir}}, zap.NewNop())
	if err := svc.Recover(context.Background(), u, item.Hash, ""); err != ErrRecycleTargetExists {
		t.Fatalf("recover conflict error = %v, want %v", err, ErrRecycleTargetExists)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "keep.txt")); err != nil {
		t.Fatalf("existing target was changed: %v", err)
	}

	if err := svc.Recover(context.Background(), u, item.Hash, "secure-restored"); err != nil {
		t.Fatalf("recover with new name: %v", err)
	}
	restoredMarker := filepath.Join(rootDir, "alice", "personal", "secure-restored", ".warehouse-crypto.json")
	if data, err := os.ReadFile(restoredMarker); err != nil || string(data) != `{"encrypted":true}` {
		t.Fatalf("restored encryption marker = %q, err = %v", data, err)
	}
	if _, err := recycleRepo.GetByHash(context.Background(), item.Hash); err == nil {
		t.Fatal("expected recovered item to be removed from recycle metadata")
	}
}

func TestRecycleRecoverFileWithNewName(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	u := user.NewUser("alice", "alice")
	u.Directory = "alice"
	item := recycle.NewRecycleItem(u.ID, u.Username, "personal", "report.txt", "/personal/report.txt", false, 8)
	recycleRepo := &memoryRecycleRepo{items: map[string]*recycle.RecycleItem{item.Hash: item}}
	recyclePath := filepath.Join(rootDir, ".recycle", item.Hash+"_"+item.Name)
	if err := os.MkdirAll(filepath.Dir(recyclePath), 0o755); err != nil {
		t.Fatalf("mkdir recycle directory: %v", err)
	}
	if err := os.WriteFile(recyclePath, []byte("recovered"), 0o600); err != nil {
		t.Fatalf("write recycle file: %v", err)
	}
	originalPath := filepath.Join(rootDir, "alice", "personal", "report.txt")
	if err := os.MkdirAll(filepath.Dir(originalPath), 0o755); err != nil {
		t.Fatalf("mkdir original parent: %v", err)
	}
	if err := os.WriteFile(originalPath, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write conflicting original file: %v", err)
	}

	svc := NewRecycleService(recycleRepo, nil, &config.Config{WebDAV: config.WebDAVConfig{Directory: rootDir}}, zap.NewNop())
	if err := svc.Recover(context.Background(), u, item.Hash, "report-restored.txt"); err != nil {
		t.Fatalf("recover file with new name: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(filepath.Dir(originalPath), "report-restored.txt")); err != nil || string(data) != "recovered" {
		t.Fatalf("restored file = %q, err = %v", data, err)
	}
	if data, err := os.ReadFile(originalPath); err != nil || string(data) != "keep" {
		t.Fatalf("existing file = %q, err = %v", data, err)
	}
}

func TestRecycleRecoverRejectsPathInNewName(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	u := user.NewUser("alice", "alice")
	u.Directory = "alice"
	item := recycle.NewRecycleItem(u.ID, u.Username, "personal", "old.txt", "/personal/old.txt", false, 0)
	recycleRepo := &memoryRecycleRepo{items: map[string]*recycle.RecycleItem{item.Hash: item}}
	svc := NewRecycleService(recycleRepo, nil, &config.Config{WebDAV: config.WebDAVConfig{Directory: rootDir}}, zap.NewNop())
	if err := svc.Recover(context.Background(), u, item.Hash, "../outside.txt"); err == nil {
		t.Fatal("expected path separators in new name to be rejected")
	}
}

type memoryRecycleRepo struct {
	items map[string]*recycle.RecycleItem
}

func (r *memoryRecycleRepo) Create(context.Context, *recycle.RecycleItem) error { return nil }

func (r *memoryRecycleRepo) GetByHash(_ context.Context, hash string) (*recycle.RecycleItem, error) {
	item, ok := r.items[hash]
	if !ok {
		return nil, recycle.ErrRecycleItemNotFound
	}
	copy := *item
	return &copy, nil
}

func (r *memoryRecycleRepo) GetByUserID(_ context.Context, userID string) ([]*recycle.RecycleItem, error) {
	items := make([]*recycle.RecycleItem, 0)
	for _, item := range r.items {
		if item.UserID != userID {
			continue
		}
		copy := *item
		items = append(items, &copy)
	}
	return items, nil
}

func (r *memoryRecycleRepo) GetByUserIDPaged(ctx context.Context, userID string, page, pageSize int, search string) ([]*recycle.RecycleItem, int, error) {
	items, err := r.GetByUserID(ctx, userID)
	if err != nil {
		return nil, 0, err
	}
	return items, len(items), nil
}

func (r *memoryRecycleRepo) DeleteByHash(_ context.Context, hash string) error {
	delete(r.items, hash)
	return nil
}

func (r *memoryRecycleRepo) DeleteByUserID(_ context.Context, userID string) error {
	for hash, item := range r.items {
		if item.UserID == userID {
			delete(r.items, hash)
		}
	}
	return nil
}

func (r *memoryRecycleRepo) DeleteExpiredItems(context.Context, time.Duration) (int64, error) {
	return 0, nil
}
