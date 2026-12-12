package loginstate

import (
	"context"
	"fmt"
	"os"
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
