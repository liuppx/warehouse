package loginstate

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

func TestRedisCompareAndSwap(t *testing.T) {
	rawURL := os.Getenv("WAREHOUSE_TEST_REDIS_URL")
	if rawURL == "" {
		t.Skip("WAREHOUSE_TEST_REDIS_URL is not set")
	}

	state, err := NewRedis(rawURL, "warehouse:test")
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := state.Ping(ctx); err != nil {
		t.Fatal("Redis is unavailable")
	}

	id := fmt.Sprintf("cas-%d", time.Now().UnixNano())
	if stored, err := state.Replace(ctx, "test", id, "", "first", time.Minute); err != nil || !stored {
		t.Fatalf("initial replace returned stored=%v, err=%v", stored, err)
	}
	if stored, err := state.Replace(ctx, "test", id, "stale", "ignored", time.Minute); err != nil || stored {
		t.Fatalf("stale replace returned stored=%v, err=%v", stored, err)
	}
	if swapped, err := state.CompareAndSwap(ctx, "test", id, "first", "second"); err != nil || !swapped {
		t.Fatalf("compare-and-swap returned swapped=%v, err=%v", swapped, err)
	}
	if swapped, err := state.CompareAndSwap(ctx, "test", id, "first", "stale"); err != nil || swapped {
		t.Fatalf("stale compare-and-swap returned swapped=%v, err=%v", swapped, err)
	}
	if swapped, err := state.CompareAndSwap(ctx, "test", id, "second", ""); err != nil || !swapped {
		t.Fatalf("consume returned swapped=%v, err=%v", swapped, err)
	}
	if value, err := state.Get(ctx, "test", id); err != nil || value != "" {
		t.Fatalf("value after consume = %q, err=%v", value, err)
	}
}

func TestRedisRejectsNonPositiveTTL(t *testing.T) {
	state, err := NewRedis("redis://127.0.0.1:6379/0", "warehouse:test")
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()

	if err := state.Set(context.Background(), "test", "no-ttl", "value", 0); err == nil {
		t.Fatal("expected zero TTL to be rejected")
	}
}

func TestRedisAllowUsesSharedFixedWindow(t *testing.T) {
	rawURL := os.Getenv("WAREHOUSE_TEST_REDIS_URL")
	if rawURL == "" {
		t.Skip("WAREHOUSE_TEST_REDIS_URL is not set")
	}
	state, err := NewRedis(rawURL, fmt.Sprintf("warehouse:test:rate:%d", time.Now().UnixNano()))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id := fmt.Sprintf("user-%d", time.Now().UnixNano())
	for index := 0; index < 2; index++ {
		allowed, _, err := state.Allow(ctx, "share", id, 2, time.Minute)
		if err != nil || !allowed {
			t.Fatalf("request %d allowed=%v err=%v", index+1, allowed, err)
		}
	}
	allowed, retryAfter, err := state.Allow(ctx, "share", id, 2, time.Minute)
	if err != nil || allowed || retryAfter <= 0 || retryAfter > time.Minute {
		t.Fatalf("over-limit request allowed=%v retryAfter=%s err=%v", allowed, retryAfter, err)
	}
	allowed, _, err = state.Allow(ctx, "share", id+"-other", 2, time.Minute)
	if err != nil || !allowed {
		t.Fatalf("separate user bucket allowed=%v err=%v", allowed, err)
	}

	const limit = 8
	const callers = 32
	concurrentID := fmt.Sprintf("concurrent-user-%d", time.Now().UnixNano())
	var wait sync.WaitGroup
	var mu sync.Mutex
	allowedCount := 0
	var firstErr error
	for range callers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			allowed, _, err := state.Allow(ctx, "share", concurrentID, limit, time.Minute)
			mu.Lock()
			defer mu.Unlock()
			if err != nil && firstErr == nil {
				firstErr = err
			}
			if allowed {
				allowedCount++
			}
		}()
	}
	wait.Wait()
	if firstErr != nil || allowedCount != limit {
		t.Fatalf("concurrent allowed count=%d want=%d err=%v", allowedCount, limit, firstErr)
	}
}
