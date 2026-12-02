package service

import (
	"errors"
	"testing"
	"time"

	"golang.org/x/net/webdav"
)

func TestWebDAVLocksFollowTheFileSystemRoot(t *testing.T) {
	svc, _ := newQuotaTestService(t, 100, 0)
	now := time.Now()
	file := webdav.LockDetails{Root: "/apps/chat/backup.json", Duration: time.Minute}
	alice := svc.directoryLocks("data/alice")
	token, err := alice.Create(now, file)
	if err != nil {
		t.Fatal(err)
	}

	otherDirectory := svc.directoryLocks("data/bob")
	if _, err := otherDirectory.Create(now, file); err != nil {
		t.Fatalf("independent directory should accept a lock on the same relative path: %v", err)
	}
	sameDirectory := svc.directoryLocks("data/alice/.")
	if _, err := sameDirectory.Create(now, file); !errors.Is(err, webdav.ErrLocked) {
		t.Fatalf("expected existing lock in the same directory, got %v", err)
	}
	if err := sameDirectory.Unlock(now, token); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.Create(now, file); err != nil {
		t.Fatalf("unlocked file should accept a new lock: %v", err)
	}
}
