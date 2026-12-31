package loginstate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/redis/go-redis/v9"
)

// Use a separate channel per target within the configured deployment prefix.
// The only payload is a pseudonym, never an owner ID, path or version.
func (s *Redis) PublishReplicaHint(ctx context.Context, target, pseudonym string) error {
	return stateError(s.client.Publish(ctx, s.key("replica-changed", target), pseudonym).Err())
}

func (s *Redis) WatchReplicaHints(ctx context.Context, target string, out chan<- string) {
	sub := s.client.Subscribe(ctx, s.key("replica-changed", target))
	defer sub.Close()
	messages := sub.Channel(redis.WithChannelSize(256))
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-messages:
			if !ok {
				return
			}
			if len(msg.Payload) != 2*sha256.Size {
				continue
			}
			if _, err := hex.DecodeString(msg.Payload); err != nil {
				continue
			}
			select {
			case out <- msg.Payload:
			default: // PostgreSQL reconciliation also runs during bursts.
			}
		}
	}
}
