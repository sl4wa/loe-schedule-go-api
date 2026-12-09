// Package notify is one run of the schedule notifier: fetch the provider's
// schedule, compare it with what was sent before, and send the changed days
// to subscribers as images (or text), and the current schedule to new
// subscribers.
package notify

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
	"github.com/sl4wa/loe-schedule-go-api/internal/store"
	"github.com/sl4wa/loe-schedule-go-api/internal/telegram"
)

// Source fetches the provider's schedule, honouring an ETag.
type Source interface {
	Fetch(ctx context.Context, etag string) (schedule.Response, error)
}

// Telegram is what the notifier needs from the Bot API.
type Telegram interface {
	SendMessage(ctx context.Context, chatID int64, text string, html bool) error
	SendPhoto(ctx context.Context, chatID int64, photo telegram.Photo, caption string) (fileID string, err error)
}

// Subscribers lists the subscribers.
type Subscribers interface {
	Users(ctx context.Context) ([]store.User, error)
}

// State is what the notifier remembers between runs.
type State interface {
	Schedule(ctx context.Context, today schedule.Date) ([2]string, error)
	ETag(ctx context.Context) (etag, day string, err error)
}

// Queue is the outbox: a pass enqueues its deliveries together with the new
// state, and workers deliver them one at a time.
type Queue interface {
	Enqueue(ctx context.Context, p store.Pass) error
	DropBefore(ctx context.Context, today schedule.Date) (int64, error)
	Deliver(ctx context.Context, maxAttempts int, skip []int64, send func(store.Job) store.Result) (store.Job, bool, error)
}

// Store is everything a run needs; *store.Store is one.
type Store interface {
	Subscribers
	State
	Queue
}

// Notifier runs the schedule broadcast.
type Notifier struct {
	source Source
	tg     Telegram
	store  Store
	log    *slog.Logger

	// Now is the clock; it decides which day is today.
	Now func() time.Time
	// Workers is how many messages are sent at once, Interval the least
	// time between two sends (Telegram allows about 30 messages a second).
	Workers  int
	Interval time.Duration
	// MaxAttempts is how many failed sends a delivery gets, one per pass.
	MaxAttempts int
}

// New returns a notifier.
func New(source Source, tg Telegram, st Store, log *slog.Logger) *Notifier {
	return &Notifier{
		source: source, tg: tg, store: st, log: log,
		Now: time.Now, Workers: 8, Interval: time.Second / 30, MaxAttempts: 5,
	}
}

// Run makes one pass: drop what is too old to send, send what earlier
// passes left undelivered, then fetch the schedule and, if it changed,
// queue and send the changes.
func (n *Notifier) Run(ctx context.Context) error {
	today := schedule.DateOf(n.Now())
	n.log.Info("start", "today", today)

	dropped, err := n.store.DropBefore(ctx, today)
	if err != nil {
		return err
	}
	if dropped > 0 {
		n.log.Info("queue: dropped deliveries of past days", "count", dropped)
	}
	// Undelivered messages go first, even when the API answers 304 below:
	// an interrupted pass is finished by the next one.
	if err := n.send(ctx, "pending"); err != nil {
		return err
	}

	users, err := n.store.Users(ctx)
	if err != nil {
		return err
	}
	var ready, fresh []store.User
	for _, u := range users {
		if u.Initialized {
			ready = append(ready, u)
		} else {
			fresh = append(fresh, u)
		}
	}

	// The ETag is only reused on the day it was saved: an unchanged response
	// still means a new "today". A new subscriber waits for the current
	// schedule, which an unchanged response would skip.
	etag, etagDay, err := n.store.ETag(ctx)
	if err != nil {
		return err
	}
	if etagDay != today.String() {
		etag = ""
	}
	if etag != "" && len(fresh) > 0 {
		n.log.Info("fetch: new subscriber waiting, ignoring the etag")
		etag = ""
	}

	resp, err := n.source.Fetch(ctx, etag)
	if errors.Is(err, schedule.ErrNotModified) {
		n.log.Info("fetch: unchanged (etag)")
		return nil
	}
	if err != nil {
		return err
	}
	n.log.Info("fetch: received", "bytes", len(resp.Body))

	items, err := schedule.Normalize(resp.Body)
	if err != nil {
		return err
	}
	n.log.Info("normalize: done", "items", len(items))

	pass, err := n.match(ctx, items, today, ready, fresh)
	if err != nil {
		return err
	}
	pass.ETag = resp.ETag
	if pass.ETag != "" || pass.Schedule != nil || len(pass.Initialized) > 0 {
		if err := n.store.Enqueue(ctx, pass); err != nil {
			return err
		}
	}
	if len(pass.Batches) == 0 {
		n.log.Info("match: no broadcast needed")
		return nil
	}
	n.log.Info("match: broadcast queued", "messages", deliveries(pass.Batches))
	return n.send(ctx, "new")
}

// send delivers everything queued; stage names the round in the log.
func (n *Notifier) send(ctx context.Context, stage string) error {
	s := &sender{
		queue: n.store, tg: n.tg, log: n.log.With("stage", stage),
		workers: max(n.Workers, 1), interval: n.Interval, maxAttempts: max(n.MaxAttempts, 1),
	}
	return s.run(ctx)
}

// match compares the provider's schedule with the saved one and returns the
// pass to save: the new state and what to send. New subscribers are marked
// initialized in the same pass, so they are initialized exactly when their
// deliveries are queued. A subscriber stays new while there is no schedule
// to send.
func (n *Notifier) match(ctx context.Context, items []schedule.Item, today schedule.Date, ready, fresh []store.User) (store.Pass, error) {
	pass := store.Pass{Today: today}
	saved, err := n.store.Schedule(ctx, today)
	if err != nil {
		return pass, err
	}
	m := matchDays(items, saved, today)
	p := newPlanner(today, n.log)

	if len(m.changed) > 0 {
		next := m.next
		pass.Schedule = &next
		for _, d := range m.changed {
			logChangedDay(n.log, d, ready)
		}
		pass.Batches = p.batches(ready, m.changed)
	}

	if len(fresh) > 0 && len(m.current) > 0 {
		for _, u := range fresh {
			n.log.Info("match: new subscriber gets the current schedule", "chat", u.ChatID, "group", u.Group)
			pass.Initialized = append(pass.Initialized, u.ChatID)
		}
		pass.Batches = append(pass.Batches, p.batches(fresh, m.current)...)
	}
	return pass, nil
}

func deliveries(batches []store.Batch) int {
	n := 0
	for _, b := range batches {
		n += len(b.Deliveries)
	}
	return n
}
