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

type deliveryQueue interface {
	Deliver(ctx context.Context, maxAttempts int, skip []int64, send func(store.Job) store.Result) (store.Job, bool, error)
}

// All workers share a rate limit and Telegram retry pauses.
type sender struct {
	queue       deliveryQueue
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

	if s.sent+s.failed+s.removed > 0 || err != nil {
		s.log.Info("send: done", "sent", s.sent, "failed", s.failed, "removed", s.removed)
	}
	return err
}

// A worker finishing a chat can pick up its next message after other workers exit.
func (s *sender) work(ctx context.Context) error {
	for {
		if err := s.waitPause(ctx); err != nil {
			return err
		}
		_, ok, err := s.queue.Deliver(ctx, s.maxAttempts, s.skipped(), func(j store.Job) store.Result {
			// Another worker may have failed this delivery since skipped()
			// was copied. Check again while we own the row.
			s.mu.Lock()
			tried := slices.Contains(s.tried, j.ID)
			s.mu.Unlock()
			if tried {
				return store.Result{Outcome: store.Later}
			}
			// A different worker may have received a 429 while we waited.
			// Release the row and wait outside the transaction.
			if err := s.waitToken(ctx); err != nil || s.pauseLeft() > 0 {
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
	for {
		pause := s.pauseLeft()
		if pause <= 0 {
			return ctx.Err()
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *sender) pauseLeft() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Until(s.resume)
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
		return store.Result{Outcome: store.Sent, FileID: fileID}
	case ctx.Err() != nil:
		// Shutting down: the delivery stays as it was, for the next pass.
		return store.Result{Outcome: store.Later}
	case errors.Is(err, telegram.ErrForbidden):
		s.count(&s.removed, 0)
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
