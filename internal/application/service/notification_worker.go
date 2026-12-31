package service

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
	"go.uber.org/zap"
)

// Quota monitoring uses only shared metadata. Filesystem reconciliation stays
// local to standalone installations.
type NotificationWorker struct {
	repo              *repository.PostgresNotificationRepository
	svc               *NotificationService
	sender            NotificationEmailPublisher
	interval, timeout time.Duration
	changed           chan string
	logger            *zap.Logger
}

func NewNotificationWorker(repo *repository.PostgresNotificationRepository, svc *NotificationService, sender NotificationEmailPublisher, interval, timeout time.Duration, logger *zap.Logger) *NotificationWorker {
	return &NotificationWorker{
		repo: repo, svc: svc, sender: sender, logger: logger,
		interval: interval, timeout: timeout, changed: make(chan string, 256),
	}
}

// Coalesce bursts of writes. A lost wakeup is covered by the periodic check.
func (w *NotificationWorker) QuotaChanged(username string) {
	select {
	case w.changed <- username:
	default:
	}
}

func (w *NotificationWorker) RunChecks(ctx context.Context) {
	w.logger.Info("quota notification checks started", zap.Duration("interval", w.interval), zap.Bool("node_email_enabled", w.svc.emailEnabled))
	tick := time.NewTicker(w.interval)
	defer tick.Stop()
	w.check(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			w.check(ctx)
		case first := <-w.changed:
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
			names := []string{first}
			for range len(w.changed) {
				names = append(names, <-w.changed)
			}
			w.check(ctx, names...)
		}
	}
}

func (w *NotificationWorker) check(ctx context.Context, names ...string) {
	ids, err := w.repo.QuotaCandidates(ctx, w.svc.quotaNotificationThreshold(), names)
	if err != nil {
		if ctx.Err() == nil {
			w.logger.Warn("quota notification scan failed", zap.Error(err))
		}
		return
	}
	if len(names) == 0 {
		w.logger.Info("quota notification scan", zap.Int("candidates", len(ids)))
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := w.svc.EnsureUserQuotaNotification(checkCtx, id)
		cancel()
		if err != nil && ctx.Err() == nil {
			w.logger.Warn("quota notification transaction failed", zap.Error(err))
		}
	}
}

func (w *NotificationWorker) RunDelivery(ctx context.Context) {
	if !w.svc.emailEnabled {
		return
	}
	for ctx.Err() == nil {
		more, err := w.deliverOne(ctx)
		if err != nil && ctx.Err() == nil {
			w.logger.Warn("notification outbox unavailable", zap.Error(err))
		}
		if more && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (w *NotificationWorker) deliverOne(ctx context.Context) (bool, error) {
	job, err := w.repo.ClaimNotification(ctx, w.timeout+30*time.Second)
	if err != nil || job == nil {
		return false, err
	}
	// Keep byte counts exact across JSONB storage and retries.
	decoder := json.NewDecoder(bytes.NewReader(job.Payload))
	decoder.UseNumber()
	var e NotificationEmailEvent
	failure := ""
	if err := decoder.Decode(&e); err != nil || e.EventID != job.ID || len(e.Recipients) != 1 {
		failure = "invalid_event"
	} else if job.Episode == "" || quotaEmailEventID(job.Episode) != job.ID ||
		job.Account.ID != e.SubjectID || w.svc.quotaSeverity(&job.Account) != e.Level || quotaEmailSubject(&job.Account) != e.Recipients[0] {
		// Startup, a long outage or an operator retry can race the next
		// periodic check. Never replay a recovered or reassigned warning.
		return true, w.repo.CancelNotification(ctx, job)
	} else {
		call, cancel := context.WithTimeout(ctx, w.timeout)
		err = w.sender.PublishNotification(call, e)
		cancel()
		if err != nil {
			failure = "node_publish_failed"
		}
	}
	fields := []zap.Field{zap.String("event_id", job.ID), zap.Int("attempt", job.Attempts)}
	if failure != "" {
		w.logger.Warn("notification publish failed", append(fields, zap.String("reason", failure), zap.Bool("exhausted", job.Attempts >= repository.MaxPublishAttempts))...)
	} else {
		w.logger.Info("notification accepted by Node", fields...)
	}
	return true, w.repo.FinishNotification(ctx, job, failure)
}
