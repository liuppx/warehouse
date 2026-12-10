package service

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/yeying-community/warehouse/internal/domain/recycle"
)

func TestVerifyRecoveryRecycleUsesRecordedSizeForZeroSizeDirectory(t *testing.T) {
	stage := t.TempDir()
	recycleDir := filepath.Join(stage, "recycle")
	itemDir := filepath.Join(recycleDir, "item-hash_archive")
	if err := os.MkdirAll(itemDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "payload.bin"), []byte("recycled directory contents"), 0o600); err != nil {
		t.Fatal(err)
	}

	item := &recycle.RecycleItem{
		Hash:  "item-hash",
		Name:  "archive",
		IsDir: true,
		Size:  0,
	}
	entries, usedBytes, err := verifyRecoveryRecycle(stage, []*recycle.RecycleItem{item})
	if err != nil {
		t.Fatalf("verifyRecoveryRecycle returned error: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected one recycle entry, got %d", len(entries))
	}
	if usedBytes != 0 {
		t.Fatalf("expected zero quota bytes for zero-size recycled directory, got %d", usedBytes)
	}
}
