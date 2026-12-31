// Package worker drains the durable email_jobs queue: it reclaims expired
// leases, validates snapshots against current addresses/preferences, sends
// outside any transaction, and records terminal or retry state with a
// compare-and-swap on the claim token.
package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/email"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

const (
	defaultInterval = 2 * time.Second
	maxPerPass      = 50
	// The SMTP sender caps a send at 30 s; the operation context leaves 5 s
	// for store reads and CAS result writes. Shutdown waits longer than this.
	operationTimeout = 35 * time.Second
)

// errInvalidJob marks a malformed email job snapshot that cannot ever send.
// Operational store errors stay unwrapped so the claim lease can recover them.
var errInvalidJob = errors.New("invalid email job")

// Policy is the settings reader the worker needs.
type Policy interface {
	Get(key string) int
}

type Deps struct {
	DB           *store.Store
	Settings     Policy
	Sender       email.Sender
	Logger       *slog.Logger
	Now          func() time.Time
	Interval     time.Duration
	PublicOrigin string
	Counters     *metrics.Counters
	// Jitter returns extra delay seconds in [0, delay/2]. Nil uses random
	// jitter; tests pass a deterministic function.
	Jitter func(delay int64) int64
}

type Worker struct {
	db           *store.Store
	settings     Policy
	sender       email.Sender
	logger       *slog.Logger
	now          func() time.Time
	interval     time.Duration
	jitter       func(int64) int64
	publicOrigin string
	counters     *metrics.Counters

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

func New(deps Deps) *Worker {
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	interval := deps.Interval
	if interval <= 0 {
		interval = defaultInterval
	}
	jitter := deps.Jitter
	if jitter == nil {
		jitter = defaultJitter
	}
	return &Worker{
		db:           deps.DB,
		settings:     deps.Settings,
		sender:       deps.Sender,
		logger:       logger,
		now:          now,
		interval:     interval,
		jitter:       jitter,
		publicOrigin: deps.PublicOrigin,
		counters:     deps.Counters,
	}
}

func defaultJitter(delay int64) int64 {
	if delay <= 1 {
		return 0
	}
	return rand.Int64N(delay/2 + 1)
}

// Start launches the background loop. It performs startup lease reclamation
// before the first tick.
func (w *Worker) Start(ctx context.Context) {
	w.mu.Lock()
	if w.cancel != nil {
		w.mu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	w.cancel = cancel
	w.done = done
	w.mu.Unlock()
	go func() {
		defer close(done)
		w.tick(loopCtx)
		ticker := time.NewTicker(w.interval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				w.tick(loopCtx)
			}
		}
	}()
}

// Shutdown stops claiming and waits for the in-flight send to return or ctx to
// expire. The in-flight operation has a 35 s bound, so a 40 s caller timeout
// covers it with margin.
func (w *Worker) Shutdown(ctx context.Context) error {
	w.mu.Lock()
	cancel := w.cancel
	done := w.done
	w.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
		w.mu.Lock()
		if w.done == done {
			w.cancel = nil
			w.done = nil
		}
		w.mu.Unlock()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *Worker) reclaim(ctx context.Context) {
	now := w.now().Unix()
	if n, err := w.db.ReclaimExpiredEmailJobs(ctx, now); err != nil {
		w.logger.Warn("email lease reclaim failed", "code", "db_error")
	} else if n > 0 {
		if w.counters != nil {
			w.counters.EmailReclaimed().Add(n)
		}
		w.logger.Info("email leases reclaimed", "count", n)
	}
}

// RunOnce reclaims expired leases and drains due jobs up to a bounded batch.
// It is exported for deterministic tests and startup handling.
func (w *Worker) RunOnce(ctx context.Context) error {
	w.reclaim(ctx)
	for i := 0; i < maxPerPass; i++ {
		claimed, err := w.ProcessNext(ctx)
		if err != nil {
			return err
		}
		if !claimed {
			return nil
		}
	}
	return nil
}

func (w *Worker) tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	w.reclaim(ctx)
	w.process(ctx)
}

func (w *Worker) process(ctx context.Context) {
	for i := 0; i < maxPerPass; i++ {
		if ctx.Err() != nil {
			return
		}
		claimed, err := w.ProcessNext(ctx)
		if err != nil {
			w.logger.Warn("email worker tick failed", "code", "db_error")
			return
		}
		if !claimed {
			return
		}
	}
}

// ProcessNext claims and sends one due job. It returns false when no job was
// ready or a rate cap deferred work.
func (w *Worker) ProcessNext(ctx context.Context) (bool, error) {
	now := w.now().Unix()
	limits := store.EmailLimits{
		GlobalPerMinute:     w.settings.Get("email_global_per_minute"),
		PerRecipientPerHour: w.settings.Get("email_per_recipient_per_hour"),
		LeaseSeconds:        store.EmailLeaseSeconds,
	}
	job, skipped, err := w.db.ClaimNextEmailJob(ctx, now, limits, w.sender != nil)
	if err != nil {
		return false, err
	}
	if skipped > 0 && w.counters != nil {
		w.counters.EmailSkipped().Add(int64(skipped))
	}
	if job == nil {
		return false, nil
	}
	// Once claimed, finish the send and its CAS even if shutdown cancels the
	// claiming context. The bounded operation context keeps the lease safe.
	operationCtx, cancelOperation := context.WithTimeout(context.WithoutCancel(ctx), operationTimeout)
	defer cancelOperation()
	message, err := w.buildEmail(operationCtx, job)
	if err != nil {
		if operationCtx.Err() != nil {
			return true, operationCtx.Err()
		}
		if !errors.Is(err, errInvalidJob) {
			// A transient store error leaves the job sending; the lease
			// reclaims it for a later tick instead of failing it permanently.
			return true, err
		}
		// The snapshot is invalid; treat as permanent without touching payload.
		state, retryErr := w.db.RetryOrFailEmailJob(operationCtx, job.ID, *job.ClaimToken, "invalid_job", job.Attempts, job.Attempts, 0, now)
		if errors.Is(retryErr, store.ErrClaimLost) {
			w.logger.Info("stale email result discarded", "email_job_id", job.ID, "attempt", job.Attempts)
			return true, nil
		}
		if retryErr != nil {
			return true, retryErr
		}
		w.recordEmailTerminalState(state)
		return true, nil
	}
	_, sendErr := w.sender.Send(operationCtx, message)
	if sendErr == nil {
		now = w.now().Unix()
		updated, err := w.db.CompleteEmailJobSent(operationCtx, job.ID, *job.ClaimToken, now)
		if err != nil {
			return true, err
		}
		if !updated {
			w.logger.Info("stale email result discarded", "email_job_id", job.ID, "attempt", job.Attempts)
			return true, nil
		}
		if w.counters != nil {
			w.counters.EmailSent().Add(1)
		}
		w.logger.Info("email job sent",
			"email_job_id", job.ID,
			"delivery_id", deliveryLogValue(job.DeliveryID),
			"purpose", job.Purpose,
			"attempt", job.Attempts,
			"state", store.EmailStateSent,
		)
		return true, nil
	}

	code, retry := email.Classify(sendErr)
	now = w.now().Unix()
	maxAttempts := w.settings.Get("email_max_attempts")
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	nextAttempt := int64(0)
	if !retry || job.Attempts >= maxAttempts {
		// Force the failed transition using the current attempt count as the
		// threshold; a permanent error never retries.
		maxAttempts = job.Attempts
	} else {
		nextAttempt = now + w.backoffSeconds(job.Attempts)
	}
	state, err := w.db.RetryOrFailEmailJob(operationCtx, job.ID, *job.ClaimToken, code, job.Attempts, maxAttempts, nextAttempt, now)
	if errors.Is(err, store.ErrClaimLost) {
		w.logger.Info("stale email result discarded", "email_job_id", job.ID, "attempt", job.Attempts, "smtp_code", code)
		return true, nil
	}
	if err != nil {
		return true, err
	}
	w.recordEmailTerminalState(state)
	w.logger.Warn("email job send failed",
		"email_job_id", job.ID,
		"delivery_id", deliveryLogValue(job.DeliveryID),
		"purpose", job.Purpose,
		"attempt", job.Attempts,
		"state", state,
		"smtp_code", code,
	)
	return true, nil
}

func (w *Worker) recordEmailTerminalState(state string) {
	if w.counters == nil {
		return
	}
	switch state {
	case store.EmailStateSent:
		w.counters.EmailSent().Add(1)
	case store.EmailStateFailed:
		w.counters.EmailFailed().Add(1)
	case store.EmailStatePending:
		w.counters.EmailRetried().Add(1)
	}
}

func deliveryLogValue(deliveryID *string) string {
	if deliveryID == nil {
		return ""
	}
	return *deliveryID
}

func (w *Worker) buildEmail(ctx context.Context, job *store.EmailJob) (email.Email, error) {
	message := email.Email{
		MessageID: job.ID,
	}
	if job.ToAddress == nil || *job.ToAddress == "" {
		return message, fmt.Errorf("%w: email job missing recipient address", errInvalidJob)
	}
	message.To = *job.ToAddress
	switch job.Purpose {
	case store.EmailPurposeVerification:
		if job.VerificationURL == nil || *job.VerificationURL == "" {
			return message, fmt.Errorf("%w: verification job missing URL", errInvalidJob)
		}
		message.Subject = "Confirm your email address"
		message.Text = "Confirm your email address by visiting this link:\n\n" +
			*job.VerificationURL +
			"\n\nThis link expires in 1 hour and can be used once. If you did not request it, ignore this email."
	case store.EmailPurposeNotification:
		if job.DeliveryID == nil || *job.DeliveryID == "" {
			return message, fmt.Errorf("%w: notification job missing delivery", errInvalidJob)
		}
		content, err := w.db.GetNotificationContent(ctx, *job.DeliveryID)
		if err != nil {
			return message, err
		}
		if content == nil {
			return message, fmt.Errorf("%w: notification content unavailable", errInvalidJob)
		}
		message.Subject = "New message notification"
		link := store.NotificationLink(w.publicOrigin, content.NotificationPath)
		var b strings.Builder
		b.WriteString("You have a new message from ")
		b.WriteString(content.SenderDisplayName)
		b.WriteString(".\n\n")
		b.WriteString("Conversation: ")
		b.WriteString(content.GroupDisplayName)
		b.WriteString("\n")
		if content.ThreadLabel != nil && *content.ThreadLabel != "" {
			b.WriteString("Thread: ")
			b.WriteString(*content.ThreadLabel)
			b.WriteString("\n")
		}
		b.WriteString("\nOpen: ")
		b.WriteString(link)
		b.WriteString("\n")
		message.Text = b.String()
	default:
		return message, fmt.Errorf("%w: unknown email purpose", errInvalidJob)
	}
	return message, nil
}

func (w *Worker) backoffSeconds(attempts int) int64 {
	base := int64(w.settings.Get("email_backoff_base_seconds"))
	if base < 1 {
		base = 1
	}
	maxBackoff := int64(w.settings.Get("email_backoff_max_seconds"))
	if maxBackoff < base {
		maxBackoff = base
	}
	delay := base
	for i := 1; i < attempts; i++ {
		if delay >= maxBackoff/2 {
			delay = maxBackoff
			break
		}
		delay *= 2
	}
	if delay > maxBackoff {
		delay = maxBackoff
	}
	extra := w.jitter(delay)
	if extra < 0 {
		extra = 0
	}
	if extra > delay/2 {
		extra = delay / 2
	}
	if delay+extra > maxBackoff {
		return maxBackoff
	}
	return delay + extra
}
