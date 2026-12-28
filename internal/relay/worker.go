package relay

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/loorisr/smtp-relay/internal/config"
	"github.com/loorisr/smtp-relay/internal/message"
	"github.com/loorisr/smtp-relay/internal/queue"
)

const (
	firstRetry      = time.Minute
	maxRetry        = time.Hour
	failedRetention = 7 * 24 * time.Hour
	storagePause    = 10 * time.Second
)

// Worker delivers queued messages. Several workers can share a Worker value.
type Worker struct {
	cfg      *config.Config
	queue    *queue.Queue
	upstream *Upstream
	log      *slog.Logger
	backoff  func(attempts int) time.Duration
}

func NewWorker(cfg *config.Config, q *queue.Queue, log *slog.Logger) *Worker {
	return &Worker{cfg: cfg, queue: q, upstream: NewUpstream(cfg), log: log, backoff: backoff}
}

// backoff is 1m, 2m, 4m... up to 1h.
func backoff(attempts int) time.Duration {
	if attempts > 6 {
		return maxRetry
	}
	return min(firstRetry<<(attempts-1), maxRetry)
}

// Run delivers messages until ctx is done. The delivery in progress at that time
// goes on until the hard context is done too.
func (w *Worker) Run(ctx, hard context.Context) {
	for ctx.Err() == nil {
		m, wait, err := w.queue.Claim(time.Now())
		switch {
		case err != nil:
			w.log.Error("cannot read the queue", "error", err)
			sleep(ctx, storagePause)
		case m != nil:
			w.process(hard, m)
		default:
			w.idle(ctx, wait)
		}
	}
}

// idle waits until a message may be due.
func (w *Worker) idle(ctx context.Context, wait time.Duration) {
	var due <-chan time.Time
	if wait > 0 {
		due = time.After(wait)
	}
	select {
	case <-ctx.Done():
	case <-w.queue.Wake():
	case <-due:
	}
}

func (w *Worker) process(ctx context.Context, m *queue.Message) {
	log := w.log.With("id", m.ID, "attempt", m.Attempts+1)
	results, response := w.upstream.Send(ctx, m)
	bounce := w.update(ctx, m, results, response, log)

	// If the disk is full the message stays reserved until its state is saved:
	// giving up here would send it again and again.
	for {
		err := w.queue.Save(&m.Envelope, bounce)
		if err == nil {
			return
		}
		log.Error("cannot update the queue, will try again", "error", err)
		if !sleep(ctx, storagePause) {
			return
		}
	}
}

// update applies the results of an attempt to the envelope and returns the
// bounce to send, if any.
func (w *Worker) update(ctx context.Context, m *queue.Message, results map[string]error, response string, log *slog.Logger) *queue.Message {
	now := time.Now()
	interrupted := ctx.Err() != nil // shutdown: this attempt does not count
	expired := !interrupted && !now.Before(m.Expires)

	var left []queue.Recipient
	var sent, deferred []string
	var failures []message.Failure
	var reason error
	for _, r := range m.Recipients {
		if r.Failed {
			left = append(left, r)
			continue
		}
		err := results[r.Addr]
		if err == nil {
			sent = append(sent, r.Addr)
			continue
		}
		r.Error = err.Error()
		switch {
		case permanent(err):
			r.Failed = true
			failures = append(failures, message.Failure{Addr: r.Addr, Status: status(err), Error: r.Error})
		case expired:
			r.Failed = true
			r.Error = fmt.Sprintf("gave up after %s: %s", w.cfg.QueueMaxAge, r.Error)
			failures = append(failures, message.Failure{Addr: r.Addr, Status: "5.4.7", Error: r.Error})
		default:
			deferred = append(deferred, r.Addr)
			reason = err
		}
		left = append(left, r)
	}
	m.Recipients = left

	if len(sent) > 0 {
		log.Info("message sent", "to", sent, "response", response, "delay", now.Sub(m.Created).Round(time.Millisecond))
	}
	for _, f := range failures {
		log.Error("delivery failed", "from", m.From, "to", f.Addr, "error", f.Error)
	}
	switch {
	case len(deferred) > 0 && interrupted:
		log.Info("delivery interrupted by shutdown", "to", deferred)
	case len(deferred) > 0:
		m.Attempts++
		m.NextAttempt = now.Add(w.backoff(m.Attempts))
		if m.NextAttempt.After(m.Expires) {
			m.NextAttempt = m.Expires // one last attempt
		}
		log.Warn("delivery deferred", "to", deferred, "error", reason, "retry_in", m.NextAttempt.Sub(now).Round(time.Second))
	case len(left) > 0:
		m.Attempts++
		m.FailedAt = now
	}

	if len(failures) == 0 || w.cfg.BounceTo == "" || m.Bounce {
		return nil
	}
	return w.bounce(m, failures, now, log)
}

func (w *Worker) bounce(m *queue.Message, failures []message.Failure, now time.Time, log *slog.Logger) *queue.Message {
	b := message.Bounce{
		ID:       queue.NewID(),
		From:     w.cfg.From,
		To:       w.cfg.BounceTo,
		Domain:   w.cfg.Domain,
		Upstream: w.cfg.Upstream(),
		Sender:   m.From,
		Arrival:  m.Created,
		Failures: failures,
		Original: m.Body,
	}
	if b.From == "" {
		b.From = "mailer-daemon@" + w.cfg.Domain
	}
	body, err := b.Bytes(now)
	if err != nil {
		log.Error("cannot write the bounce", "error", err)
		return nil
	}
	// Many providers only accept known senders, so SMTP_FROM is preferred to the
	// usual null sender. Bounces never bounce, so this cannot loop.
	msg := w.queue.New(b.ID, w.cfg.From, []string{b.To}, body)
	msg.Bounce = true
	log.Info("bounce queued", "bounce_id", b.ID, "to", b.To)
	return msg
}

// Purge regularly deletes old failed messages until ctx is done.
func (w *Worker) Purge(ctx context.Context) {
	for {
		n, err := w.queue.Purge(time.Now().Add(-failedRetention))
		if err != nil {
			w.log.Error("cannot purge failed messages", "error", err)
		}
		if n > 0 {
			w.log.Info("old failed messages deleted", "count", n)
		}
		if !sleep(ctx, time.Hour) {
			return
		}
	}
}

// sleep returns false if ctx was done before the end.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
