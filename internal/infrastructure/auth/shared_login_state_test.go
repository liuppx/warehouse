package auth

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	domainauth "github.com/yeying-community/warehouse/internal/domain/auth"
	"github.com/yeying-community/warehouse/internal/infrastructure/loginstate"
)

func TestSharedLoginStateAcrossRedisBackedStores(t *testing.T) {
	rawURL := os.Getenv("WAREHOUSE_TEST_REDIS_URL")
	if rawURL == "" {
		t.Skip("WAREHOUSE_TEST_REDIS_URL is not set")
	}

	state, err := loginstate.NewRedis(rawURL, "warehouse:test:auth")
	if err != nil {
		t.Fatal("invalid Redis test URL")
	}
	defer state.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := state.Ping(ctx); err != nil {
		t.Fatal("Redis is unavailable")
	}

	address := fmt.Sprintf("0x%040x", time.Now().UnixNano())
	firstNode := &ChallengeStore{challenges: make(map[string]*domainauth.Challenge), shared: state}
	secondNode := &ChallengeStore{challenges: make(map[string]*domainauth.Challenge), shared: state}
	challenge, err := firstNode.Create(ctx, address, time.Minute)
	if err != nil {
		t.Fatal("failed to create shared Web3 challenge")
	}
	readChallenge, err := secondNode.Get(ctx, address)
	if err != nil || readChallenge == nil || readChallenge.Nonce != challenge.Nonce {
		t.Fatalf("second node did not read the challenge, err=%v", err)
	}
	if consumed, err := secondNode.Consume(ctx, readChallenge); err != nil || !consumed {
		t.Fatalf("second node failed to consume the challenge, consumed=%v err=%v", consumed, err)
	}
	if current, err := firstNode.Get(ctx, address); err != nil || current != nil {
		t.Fatalf("challenge remained after consumption, err=%v", err)
	}

	email := fmt.Sprintf("redis-test-%d@example.invalid", time.Now().UnixNano())
	firstEmailStore := NewSharedEmailCodeStore(state)
	secondEmailStore := NewSharedEmailCodeStore(state)
	code, _, _, err := firstEmailStore.Create(ctx, email, 6, time.Minute, time.Second)
	if err != nil {
		t.Fatal("failed to create shared email code")
	}
	verified, err := secondEmailStore.Verify(ctx, email, code)
	if err != nil || !verified {
		t.Fatalf("second node failed to verify the email code, verified=%v err=%v", verified, err)
	}
	verified, err = firstEmailStore.Verify(ctx, email, code)
	if err != nil || verified {
		t.Fatalf("email code was reusable after consumption, verified=%v err=%v", verified, err)
	}
}
