package notify

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/sl4wa/loe-schedule-go-api/internal/store"
	"github.com/sl4wa/loe-schedule-go-api/internal/telegram"
)

// sender drains the queue: workers goroutines each take one delivery at a
// time, no faster than one send per interval across all of them.
type sender struct {
	queue       Queue
	tg          Telegram
	log         *slog.Logger
	workers     int
	interval    time.Duration
	maxAttempts int

	tokens <-chan time.Time // rate limit; nil when interval is 0

	mu      sync.Mutex // guards the fields below
	resume  time.Time  // no send before this: Telegram asked to wait
	tried   []int64    // deliveries that failed in this round
	sent    int
	failed  int
	removed int
}

// run sends until nothing is left for this round and logs the totals. It
// returns an error only when ctx is cancelled or the queue fails.
func (s *sender) run(ctx context.Context) error {
	if s.interval > 0 {
		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()
		s.tokens = ticker.C
	}

	g, ctx := errgroup.WithContext(ctx)
	for range s.workers {
		g.Go(func() error { return s.work(ctx) })
	}
	err := g.Wait()

	s.mu.Lock()
	if s.sent+s.failed+s.removed > 0 || err != nil {
		s.log.Info("send: done", "sent", s.sent, "failed", s.failed, "removed", s.removed)
	}
	s.mu.Unlock()
	return err
}

// work delivers until the queue has nothing for it. A worker that finds
// nothing stops; what is still pending then is a later message of a
// subscriber whose earlier one another worker is sending, and that worker
// takes it next.
func (s *sender) work(ctx context.Context) error {
	for {
		if err := s.waitPause(ctx); err != nil {
			return err
		}
		_, ok, err := s.queue.Deliver(ctx, s.maxAttempts, s.skipped(), func(j store.Job) store.Result {
			// The rate limit counts sends, so the token is taken once
			// there is something to send.
			if err := s.waitToken(ctx); err != nil {
				return store.Result{Outcome: store.Later}
			}
			return s.deliver(ctx, j)
		})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
	}
}

// waitPause waits out a pause Telegram asked for (HTTP 429). It runs before
// a delivery is taken, so no row stays locked meanwhile.
func (s *sender) waitPause(ctx context.Context) error {
	s.mu.Lock()
	pause := time.Until(s.resume)
	s.mu.Unlock()
	if pause <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(pause)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// waitToken takes a rate limit token.
func (s *sender) waitToken(ctx context.Context) error {
	if s.tokens == nil {
		return ctx.Err()
	}
	select {
	case <-s.tokens:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pause holds every worker back for d.
func (s *sender) pause(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if until := time.Now().Add(d); until.After(s.resume) {
		s.resume = until
	}
}

func (s *sender) skipped() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.tried)
}

// deliver sends one message and says how to record it.
func (s *sender) deliver(ctx context.Context, j store.Job) store.Result {
	what := "text"
	var fileID string
	var err error
	if j.PhotoName == "" {
		err = s.tg.SendMessage(ctx, j.ChatID, j.Text, true)
	} else {
		what = j.PhotoName
		p := telegram.Photo{FileID: j.FileID, Name: j.PhotoName, Data: j.PhotoData}
		var id string
		if id, err = s.tg.SendPhoto(ctx, j.ChatID, p, j.Text); err == nil && j.FileID == "" {
			fileID = id
		}
	}

	var apiErr *telegram.APIError
	switch {
	case err == nil:
		s.count(&s.sent, 0)
		s.log.Info("send: ok", "what", what, "chat", j.ChatID)
		return store.Result{Outcome: store.Sent, FileID: fileID}
	case ctx.Err() != nil:
		// Shutting down: the delivery stays as it was, for the next pass.
		return store.Result{Outcome: store.Later}
	case errors.Is(err, telegram.ErrForbidden):
		s.count(&s.removed, 0)
		s.log.Info("removed blocked subscriber", "chat", j.ChatID)
		return store.Result{Outcome: store.Unsubscribe}
	case errors.As(err, &apiErr) && apiErr.Status == 429 && apiErr.RetryAfter > 0:
		s.log.Warn("send: rate limited, pausing", "what", what, "chat", j.ChatID, "retry_after", apiErr.RetryAfter)
		s.pause(apiErr.RetryAfter)
		return store.Result{Outcome: store.Later}
	default:
		s.count(&s.failed, j.ID)
		s.log.Error("failed to send schedule notification", "what", what, "chat", j.ChatID,
			"attempt", j.Attempts+1, "err", err)
		return store.Result{Outcome: store.Failed, Err: err}
	}
}

// count adds one to n and, for a failure, remembers the delivery so this
// round does not take it again.
func (s *sender) count(n *int, failedID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	*n++
	if failedID != 0 {
		s.tried = append(s.tried, failedID)
	}
}
