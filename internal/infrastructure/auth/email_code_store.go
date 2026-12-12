package auth

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/yeying-community/warehouse/internal/infrastructure/loginstate"
)

// ErrEmailCodeTooFrequent 表示发送过于频繁
var ErrEmailCodeTooFrequent = errors.New("email code sent too frequently")

type EmailCode struct {
	Code       string
	ExpiresAt  time.Time
	LastSentAt time.Time
}

// EmailCodeStore 邮箱验证码存储
type EmailCodeStore struct {
	codes  map[string]*EmailCode
	mu     sync.RWMutex
	shared *loginstate.Redis
}

// NewEmailCodeStore 创建邮箱验证码存储
func NewEmailCodeStore() *EmailCodeStore {
	store := &EmailCodeStore{
		codes: make(map[string]*EmailCode),
	}

	go store.cleanupExpired()

	return store
}

func NewSharedEmailCodeStore(state *loginstate.Redis) *EmailCodeStore {
	return &EmailCodeStore{shared: state}
}

// Create 生成验证码并存储
func (s *EmailCodeStore) Create(ctx context.Context, email string, codeLength int, ttl time.Duration, interval time.Duration) (string, time.Time, time.Duration, error) {
	if codeLength <= 0 {
		return "", time.Time{}, 0, fmt.Errorf("invalid code length")
	}
	key := normalizeEmail(email)
	now := time.Now()
	if s.shared != nil {
		return s.createShared(ctx, key, codeLength, ttl, interval, now)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if entry, ok := s.codes[key]; ok {
		if interval > 0 && now.Sub(entry.LastSentAt) < interval {
			retryAfter := interval - now.Sub(entry.LastSentAt)
			return "", time.Time{}, retryAfter, ErrEmailCodeTooFrequent
		}
	}

	code, err := generateNumericCode(codeLength)
	if err != nil {
		return "", time.Time{}, 0, err
	}

	expiresAt := now.Add(ttl)
	s.codes[key] = &EmailCode{
		Code:       code,
		ExpiresAt:  expiresAt,
		LastSentAt: now,
	}

	return code, expiresAt, 0, nil
}

// Verify 校验验证码（成功后即删除）
func (s *EmailCodeStore) Verify(ctx context.Context, email, code string) (bool, error) {
	if s.shared != nil {
		value, entry, err := s.sharedCode(ctx, normalizeEmail(email))
		if err != nil || entry == nil || time.Now().After(entry.ExpiresAt) || strings.TrimSpace(code) != entry.Code {
			return false, err
		}
		return s.shared.CompareAndSwap(ctx, "email", normalizeEmail(email), value, "")
	}
	key := normalizeEmail(email)
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	entry, ok := s.codes[key]
	if !ok {
		return false, nil
	}
	if now.After(entry.ExpiresAt) {
		delete(s.codes, key)
		return false, nil
	}
	if strings.TrimSpace(code) == "" || entry.Code != strings.TrimSpace(code) {
		return false, nil
	}

	delete(s.codes, key)
	return true, nil
}

// Cancel removes the code only if it still belongs to the failed send.
func (s *EmailCodeStore) Cancel(ctx context.Context, email, code string, expiresAt time.Time) error {
	key := normalizeEmail(email)
	if s.shared != nil {
		value, entry, err := s.sharedCode(ctx, key)
		if err != nil || entry == nil || entry.Code != code || !entry.ExpiresAt.Equal(expiresAt) {
			return err
		}
		_, err = s.shared.CompareAndSwap(ctx, "email", key, value, "")
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry := s.codes[key]; entry != nil && entry.Code == code && entry.ExpiresAt.Equal(expiresAt) {
		delete(s.codes, key)
	}
	return nil
}

func (s *EmailCodeStore) sharedCode(ctx context.Context, key string) (string, *EmailCode, error) {
	value, err := s.shared.Get(ctx, "email", key)
	if err != nil || value == "" {
		return "", nil, err
	}
	var entry EmailCode
	if err := json.Unmarshal([]byte(value), &entry); err != nil {
		return "", nil, loginstate.ErrUnavailable
	}
	return value, &entry, nil
}

func (s *EmailCodeStore) createShared(ctx context.Context, key string, length int, ttl, interval time.Duration, now time.Time) (string, time.Time, time.Duration, error) {
	code, err := generateNumericCode(length)
	if err != nil {
		return "", time.Time{}, 0, err
	}
	expiresAt := now.Add(ttl)
	value, err := json.Marshal(EmailCode{Code: code, LastSentAt: now, ExpiresAt: expiresAt})
	if err != nil {
		return "", time.Time{}, 0, err
	}
	for attempt := 0; attempt < 4; attempt++ {
		previous, entry, err := s.sharedCode(ctx, key)
		if err != nil {
			return "", time.Time{}, 0, err
		}
		if entry != nil {
			if retry := time.Until(entry.LastSentAt.Add(interval)); retry > 0 {
				return "", time.Time{}, retry, ErrEmailCodeTooFrequent
			}
		}
		stored, err := s.shared.Replace(ctx, "email", key, previous, string(value), time.Until(expiresAt))
		if err != nil {
			return "", time.Time{}, 0, err
		}
		if stored {
			return code, expiresAt, 0, nil
		}
	}
	return "", time.Time{}, 0, loginstate.ErrUnavailable
}

func (s *EmailCodeStore) cleanupExpired() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for range ticker.C {
		s.mu.Lock()
		now := time.Now()
		for key, entry := range s.codes {
			if now.After(entry.ExpiresAt) {
				delete(s.codes, key)
			}
		}
		s.mu.Unlock()
	}
}

func generateNumericCode(length int) (string, error) {
	if length <= 0 {
		return "", fmt.Errorf("invalid code length")
	}
	max := big.NewInt(10)
	var builder strings.Builder
	builder.Grow(length)
	for i := 0; i < length; i++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		builder.WriteByte(byte('0' + n.Int64()))
	}
	return builder.String(), nil
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}
