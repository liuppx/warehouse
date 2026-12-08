package service

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
)

func TestStorageReplicaRejectsIncompleteSnapshot(t *testing.T) {
	dir := t.TempDir()
	current := snapshotHash([]byte("old"))
	next := snapshotHash([]byte("new"))
	if err := os.WriteFile(filepath.Join(dir, "current"), []byte(current+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, current+".tar"), []byte("previous snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, digest := range []string{"", snapshotHash([]byte("different bytes"))} {
		response := &http.Response{
			Body:    io.NopCloser(strings.NewReader("partial snapshot")),
			Trailer: http.Header{http.CanonicalHeaderKey(snapshotDigestHeader): {digest}},
		}
		replica := &StorageReplica{}
		err := replica.receiveSnapshot(context.Background(), response, repository.StorageReplicaAssignment{}, dir, next)
		if err == nil {
			t.Fatal("invalid snapshot was accepted")
		}
		if got := currentSnapshot(dir); got != current {
			t.Fatalf("published snapshot changed to %q", got)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 2 {
			t.Fatalf("failed transfer left temporary files: %v", entries)
		}
	}
}

func TestStorageReplicaArchiveStaysInsideOwnerDirectory(t *testing.T) {
	directory := t.TempDir()
	if err := os.Mkdir(filepath.Join(directory, "alice"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "alice", "目录.txt"), []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "bob.txt"), []byte("other user"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var data bytes.Buffer
	writer := tar.NewWriter(&data)
	if err := appendSnapshotTree(context.Background(), writer, root, "alice", "assets", true); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(&data)
	header, err := reader.Next()
	if err != nil || header.Name != "assets/目录.txt" {
		t.Fatalf("unexpected archive entry: %v, %v", header, err)
	}
	content, err := io.ReadAll(reader)
	if err != nil || string(content) != "file" {
		t.Fatalf("unexpected archive content: %q, %v", content, err)
	}
	if _, err := reader.Next(); err != io.EOF {
		t.Fatalf("unexpected archive entry: %v", err)
	}
	if err := os.Symlink("../bob.txt", filepath.Join(directory, "alice", "link")); err != nil {
		t.Fatal(err)
	}
	writer = tar.NewWriter(io.Discard)
	if err := appendSnapshotTree(context.Background(), writer, root, "alice", "assets", true); err == nil {
		t.Fatal("archive accepted a symbolic link")
	}
}

func TestRestoreStorageSnapshotRejectsPathOutsideArchiveRoots(t *testing.T) {
	root := t.TempDir()
	stage := filepath.Join(root, "stage")
	if err := os.Mkdir(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	var payload bytes.Buffer
	writer := tar.NewWriter(&payload)
	if err := writer.WriteHeader(&tar.Header{Name: "../outside", Mode: 0o600, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := extractStorageSnapshot(context.Background(), stage, bytes.NewReader(payload.Bytes()), snapshotHash(payload.Bytes())); err == nil {
		t.Fatal("unsafe archive path was accepted")
	}
	if _, err := os.Stat(filepath.Join(root, "outside")); !os.IsNotExist(err) {
		t.Fatalf("unsafe archive path was created: %v", err)
	}
}
