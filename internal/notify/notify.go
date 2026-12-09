// Package notify sends schedule changes and welcomes new subscribers.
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

// Store loads the subscribers and schedule and saves each notification pass.
type Store interface {
	deliveryQueue
	Users(ctx context.Context) ([]store.User, error)
	Schedule(ctx context.Context, today schedule.Date) ([2]string, error)
	ETag(ctx context.Context) (etag, day string, err error)
	Enqueue(ctx context.Context, p store.Pass) error
	DropBefore(ctx context.Context, today schedule.Date) (int64, error)
}

// Notifier runs the schedule broadcast.
type Notifier struct {
	source Source
	tg     Telegram
	store  Store
	log    *slog.Logger

	Now func() time.Time
	// Workers share one send interval.
	Workers  int
	Interval time.Duration
	// MaxAttempts is how many failed sends a delivery gets, one per pass.
	MaxAttempts int
}

// New sets the default worker count, send interval and retry limit.
func New(source Source, tg Telegram, st Store, log *slog.Logger) *Notifier {
	return &Notifier{
		source: source, tg: tg, store: st, log: log,
		Now: time.Now, Workers: 8, Interval: time.Second / 30, MaxAttempts: 5,
	}
}

// Run expires old jobs, retries pending sends, then fetches and delivers changes.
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
	// Drain pending deliveries even if the provider later returns 304.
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

	// A new day or subscriber needs the full schedule even if the ETag still matches.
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

func (n *Notifier) send(ctx context.Context, stage string) error {
	s := &sender{
		queue: n.store, tg: n.tg, log: n.log.With("stage", stage),
		workers: max(n.Workers, 1), interval: n.Interval, maxAttempts: max(n.MaxAttempts, 1),
	}
	return s.run(ctx)
}

// New subscribers become initialized only when their first deliveries are queued.
func (n *Notifier) match(ctx context.Context, items []schedule.Item, today schedule.Date, ready, fresh []store.User) (store.Pass, error) {
	pass := store.Pass{Today: today}
	saved, err := n.store.Schedule(ctx, today)
	if err != nil {
		return pass, err
	}
	m := matchDays(items, saved, today)
	p := newPlanner(today, n.log)

	if len(m.changed) > 0 {
		pass.Schedule = &m.next
		pass.Batches = p.batches(ready, m.changed)
	}

	if len(fresh) > 0 && len(m.current) > 0 {
		for _, u := range fresh {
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
