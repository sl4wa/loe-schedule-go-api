package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
	"github.com/sl4wa/loe-schedule-go-api/internal/store"
	"github.com/sl4wa/loe-schedule-go-api/internal/telegram"
	"github.com/sl4wa/loe-schedule-go-api/internal/text"
)

var today = schedule.Date{Year: 2026, Month: time.February, Day: 13}

const savedToday = "Графік погодинних відключень на 13.02.2026\n\nІнформація станом на 09:30 13.02.2026\n\n" +
	"Група 1.1. Електроенергії немає з 07:00 до 10:00.\nГрупа 2.1. Електроенергія є."

// PostgreSQL integration tests cover ordering and shared uploads.
type memStore struct {
	mu       sync.Mutex
	users    map[int64]store.User
	schedule map[schedule.Date]string
	etag     [2]string
	queue    []*memDelivery
	nextID   int64
}

type memDelivery struct {
	store.Job
	day          schedule.Date
	sent, locked bool
}

func newMemStore(users ...store.User) *memStore {
	m := &memStore{users: map[int64]store.User{}, schedule: map[schedule.Date]string{}}
	for _, u := range users {
		m.users[u.ChatID] = u
	}
	return m
}

func (m *memStore) Users(context.Context) ([]store.User, error) {
	keys := slices.Sorted(maps.Keys(m.users))
	users := make([]store.User, len(keys))
	for i, k := range keys {
		users[i] = m.users[k]
	}
	return users, nil
}

func (m *memStore) Schedule(ctx context.Context, day schedule.Date) ([2]string, error) {
	return [2]string{m.schedule[day], m.schedule[day.AddDays(1)]}, nil
}

func (m *memStore) ETag(context.Context) (string, string, error) {
	return m.etag[0], m.etag[1], nil
}

func (m *memStore) Enqueue(ctx context.Context, p store.Pass) error {
	if p.ETag != "" {
		m.etag = [2]string{p.ETag, p.Today.String()}
	}
	if p.Schedule != nil {
		clear(m.schedule)
		for i, t := range p.Schedule {
			if t != "" {
				m.schedule[p.Today.AddDays(i)] = t
			}
		}
	}
	for _, b := range p.Batches {
		for _, d := range b.Deliveries {
			if _, ok := m.users[d.ChatID]; ok {
				m.nextID++
				job := store.Job{ID: m.nextID, ChatID: d.ChatID, Text: d.Text}
				if b.Photo != nil {
					job.PhotoName, job.PhotoData = b.Photo.Name, b.Photo.Data
				}
				m.queue = append(m.queue, &memDelivery{Job: job, day: b.Day})
			}
		}
	}
	for _, id := range p.Initialized {
		if u, ok := m.users[id]; ok {
			u.Initialized = true
			m.users[id] = u
		}
	}
	return nil
}

func (m *memStore) DropBefore(ctx context.Context, today schedule.Date) (int64, error) {
	n := len(m.queue)
	m.queue = slices.DeleteFunc(m.queue, func(d *memDelivery) bool { return d.day.String() < today.String() })
	return int64(n - len(m.queue)), nil
}

func (m *memStore) Deliver(ctx context.Context, maxAttempts int, skip []int64, send func(store.Job) store.Result) (store.Job, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.Job{}, false, err
	}
	m.mu.Lock()
	var d *memDelivery
	for _, c := range m.queue {
		if !c.sent && !c.locked && c.Attempts < maxAttempts && !slices.Contains(skip, c.ID) {
			d = c
			break
		}
	}
	if d == nil {
		m.mu.Unlock()
		return store.Job{}, false, nil
	}
	d.locked = true
	j := d.Job
	m.mu.Unlock()

	res := send(j)

	m.mu.Lock()
	defer m.mu.Unlock()
	d.locked = false
	switch res.Outcome {
	case store.Sent:
		d.sent = true
	case store.Failed:
		d.Attempts++
	case store.Unsubscribe:
		delete(m.users, d.ChatID)
		m.queue = slices.DeleteFunc(m.queue, func(e *memDelivery) bool { return e.ChatID == d.ChatID })
	}
	return j, true, nil
}

// attempts returns the failed attempts of each chat's deliveries.
func (m *memStore) attempts(chat int64) []int {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n []int
	for _, d := range m.queue {
		if d.ChatID == chat {
			n = append(n, d.Attempts)
		}
	}
	return n
}

// fakeSource serves a fixture with an ETag, answering a matching
// If-None-Match with ErrNotModified.
type fakeSource struct {
	body      []byte
	etag      string
	requested []string
}

func (f *fakeSource) Fetch(ctx context.Context, etag string) (schedule.Response, error) {
	f.requested = append(f.requested, etag)
	if etag != "" && etag == f.etag {
		return schedule.Response{}, schedule.ErrNotModified
	}
	return schedule.Response{Body: f.body, ETag: f.etag}, nil
}

// call is one message the fake Telegram received.
type call struct {
	chat    int64
	photo   string // the uploaded file's name, or "id:<file_id>"; "" for text
	caption string
}

type fakeTelegram struct {
	mu         sync.Mutex
	calls      []call
	errors     map[int64]error
	limited    map[int64]int
	retryAfter time.Duration
	active     int
	maxActive  int
	latency    time.Duration // simulated network time under synctest
}

func (f *fakeTelegram) begin(c call) error {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.active++
	f.maxActive = max(f.maxActive, f.active)
	err := f.errors[c.chat]
	if f.limited[c.chat] > 0 {
		f.limited[c.chat]--
		err = &telegram.APIError{Method: "send", Status: 429, RetryAfter: f.retryAfter}
	}
	f.mu.Unlock()

	if f.latency > 0 {
		time.Sleep(f.latency)
	}
	f.mu.Lock()
	f.active--
	f.mu.Unlock()
	return err
}

func (f *fakeTelegram) SendMessage(ctx context.Context, chatID int64, msg string, html bool) error {
	return f.begin(call{chat: chatID, caption: msg})
}

func (f *fakeTelegram) SendPhoto(ctx context.Context, chatID int64, p telegram.Photo, caption string) (string, error) {
	c := call{chat: chatID, photo: p.Name, caption: caption}
	if p.FileID != "" {
		c.photo = "id:" + p.FileID
	} else if !strings.HasPrefix(string(p.Data), "\x89PNG") {
		return "", errors.New("upload is not a PNG")
	}
	if err := f.begin(c); err != nil {
		return "", err
	}
	return fmt.Sprintf("fid-%d", chatID), nil
}

func (f *fakeTelegram) chats() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []int64
	for _, c := range f.calls {
		ids = append(ids, c.chat)
	}
	return ids
}

func (f *fakeTelegram) count(pred func(call) bool) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if pred(c) {
			n++
		}
	}
	return n
}

func uploads(c call) bool { return c.photo != "" && !strings.HasPrefix(c.photo, "id:") }

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func newTestNotifier(src Source, tg Telegram, st Store) *Notifier {
	n := New(src, tg, st, discard())
	n.Now = func() time.Time { return time.Date(2026, time.February, 13, 9, 30, 0, 0, time.Local) }
	n.Interval = 0
	return n
}

func user(id int64, group string, initialized bool) store.User {
	return store.User{ChatID: id, Group: group, Initialized: initialized}
}

// rows formats batches the way the golden files hold them.
func rows(batches []store.Batch) string {
	var b strings.Builder
	for _, batch := range batches {
		for _, d := range batch.Deliveries {
			if batch.Photo == nil {
				fmt.Fprintf(&b, "send\t%d\t%s\n", d.ChatID, text.EscapeTSV(d.Text))
			} else {
				fmt.Fprintf(&b, "photo\t%d\t%s\t%s\n", d.ChatID, text.EscapeTSV(d.Text), batch.Photo.Name)
			}
		}
	}
	return b.String()
}

// TestPlanGolden checks who gets which image and caption for every
// fixture, with and without a saved schedule for today.
func TestPlanGolden(t *testing.T) {
	files, err := filepath.Glob("testdata/golden/*.tsv")
	if err != nil || len(files) == 0 {
		t.Fatalf("no golden files: %v", err)
	}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".tsv")
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i := strings.LastIndex(name, "-")
			fixtureName, state := name[:i], name[i+1:]
			st := newMemStore(
				user(100, "", true), user(101, "1.1", true), user(102, "9.9", true),
				user(103, "2.1", true), user(200, "", false), user(201, "1.1", false))
			if state == "saved" {
				st.schedule[today] = savedToday
			}
			items, err := schedule.Normalize(fixture(t, fixtureName))
			if err != nil {
				t.Fatal(err)
			}
			users, _ := st.Users(t.Context())
			var ready, fresh []store.User
			for _, u := range users {
				if u.Initialized {
					ready = append(ready, u)
				} else {
					fresh = append(fresh, u)
				}
			}
			pass, err := newTestNotifier(nil, nil, st).match(t.Context(), items, today, ready, fresh)
			if err != nil {
				t.Fatal(err)
			}
			batches := pass.Batches
			want, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if got := rows(batches); got != string(want) {
				t.Errorf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestRunETag(t *testing.T) {
	t.Run("same day, unchanged", func(t *testing.T) {
		st := newMemStore(user(100, "", true))
		st.etag = [2]string{`"same"`, "2026-02-13"}
		st.schedule[today] = "old"
		src := &fakeSource{body: fixture(t, "today"), etag: `"same"`}
		tg := &fakeTelegram{}
		if err := newTestNotifier(src, tg, st).Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(tg.calls) != 0 || st.schedule[today] != "old" || src.requested[0] != `"same"` {
			t.Errorf("calls %v, state %q, If-None-Match %q", tg.calls, st.schedule[today], src.requested[0])
		}
	})
	t.Run("previous day's etag is not sent", func(t *testing.T) {
		st := newMemStore()
		st.etag = [2]string{`"same"`, "2026-02-12"}
		src := &fakeSource{body: fixture(t, "today"), etag: `"same"`}
		if err := newTestNotifier(src, &fakeTelegram{}, st).Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		if src.requested[0] != "" || st.etag != [2]string{`"same"`, "2026-02-13"} || st.schedule[today] == "" {
			t.Errorf("If-None-Match %q, saved etag %v, state %q", src.requested[0], st.etag, st.schedule[today])
		}
	})
	t.Run("a new subscriber ignores the etag", func(t *testing.T) {
		st := newMemStore(user(200, "", false))
		st.etag = [2]string{`"same"`, "2026-02-13"}
		st.schedule[today] = savedToday
		src := &fakeSource{body: fixture(t, "today"), etag: `"same"`}
		tg := &fakeTelegram{}
		if err := newTestNotifier(src, tg, st).Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		if src.requested[0] != "" || len(tg.calls) != 1 || !st.users[200].Initialized {
			t.Errorf("If-None-Match %q, calls %v, user %+v", src.requested[0], tg.calls, st.users[200])
		}
	})
}

func TestRunFailedSendKeepsSubscriber(t *testing.T) {
	st := newMemStore(user(100, "", true), user(101, "", true))
	tg := &fakeTelegram{errors: map[int64]error{100: errors.New("offline"), 101: errors.New("offline")}}
	if err := newTestNotifier(&fakeSource{body: fixture(t, "today")}, tg, st).Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(st.users) != 2 || st.schedule[today] == "" {
		t.Errorf("users %v, state %q", st.users, st.schedule[today])
	}
	if got := tg.count(uploads); got != 2 {
		t.Errorf("uploads = %d, want 2 (no upload succeeded)", got)
	}
	if got := st.attempts(100); !slices.Equal(got, []int{1}) {
		t.Errorf("attempts of chat 100 = %v, want [1]", got)
	}
}

// An interrupted pass loses nothing. The next pass sends
// what is left first, even when the API answers 304.
func TestRunResumesAfterCancel(t *testing.T) {
	var users []store.User
	for id := range int64(20) {
		users = append(users, user(1000+id, "", true))
	}
	st := newMemStore(users...)
	src := &fakeSource{body: fixture(t, "today"), etag: `"v1"`}
	tg := &fakeTelegram{}
	n := newTestNotifier(src, tg, st)
	n.Workers = 2

	ctx, cancel := context.WithCancel(t.Context())
	var sends atomic.Int32
	n.tg = sendHook{tg, func() {
		if sends.Add(1) == 5 {
			cancel()
		}
	}}
	if err := n.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("first run = %v, want context.Canceled", err)
	}
	if got := len(tg.chats()); got >= 20 {
		t.Fatalf("the first run sent everything (%d) before stopping", got)
	}

	n.tg = tg
	if err := n.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if src.requested[1] != `"v1"` {
		t.Errorf("second run sent If-None-Match %q, want the saved etag", src.requested[1])
	}
	got := map[int64]int{}
	for _, c := range tg.chats() {
		got[c]++
	}
	for _, u := range users {
		if got[u.ChatID] == 0 {
			t.Errorf("chat %d never got the schedule", u.ChatID)
		}
	}
}

// sendHook calls hook before each send.
type sendHook struct {
	*fakeTelegram
	hook func()
}

func (h sendHook) SendPhoto(ctx context.Context, chatID int64, p telegram.Photo, caption string) (string, error) {
	h.hook()
	return h.fakeTelegram.SendPhoto(ctx, chatID, p, caption)
}

// HTTP 429 is waited out and the message sent in the same
// pass, without counting an attempt.
func TestRunWaitsOutRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := newMemStore(user(100, "", true), user(101, "", true))
		tg := &fakeTelegram{limited: map[int64]int{101: 2}, retryAfter: 30 * time.Millisecond}
		n := newTestNotifier(&fakeSource{body: fixture(t, "today")}, tg, st)
		start := time.Now()
		if err := n.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed < 60*time.Millisecond {
			t.Errorf("run took %v, want at least two retry_after pauses", elapsed)
		}
		if got := tg.count(func(c call) bool { return c.chat == 101 }); got != 3 {
			t.Errorf("chat 101 got %d sends, want 3 (two limited, one sent)", got)
		}
		if got := st.attempts(101); !slices.Equal(got, []int{0}) {
			t.Errorf("attempts of chat 101 = %v, want [0]", got)
		}
	})
}

// A worker already holding a delivery must respect a new pause too.
func TestPauseWhileWaitingForToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := newMemStore(user(100, "", true))
		batch := store.Batch{Day: today, Deliveries: []store.Delivery{{ChatID: 100, Text: "hello"}}}
		if err := st.Enqueue(t.Context(), store.Pass{Batches: []store.Batch{batch}}); err != nil {
			t.Fatal(err)
		}
		tg := &fakeTelegram{}
		s := sender{queue: st, tg: tg, log: discard(), workers: 1, interval: time.Second, maxAttempts: 1}
		done := make(chan error, 1)
		go func() { done <- s.run(t.Context()) }()
		synctest.Wait()
		s.pause(time.Minute)
		time.Sleep(2 * time.Second)
		if len(tg.chats()) != 0 {
			t.Error("sent during the pause")
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(tg.chats(), []int64{100}) {
			t.Errorf("after pause: %v", tg.chats())
		}
	})
}

// A failed send is tried again in the next pass, not in the same one, up to
// MaxAttempts.
func TestRunRetriesFailedSendInLaterPasses(t *testing.T) {
	st := newMemStore(user(100, "", true))
	tg := &fakeTelegram{errors: map[int64]error{100: errors.New("offline")}}
	src := &fakeSource{body: fixture(t, "today"), etag: `"v1"`}
	n := newTestNotifier(src, tg, st)
	n.MaxAttempts = 3
	for pass := 1; pass <= 4; pass++ {
		if err := n.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got, want := len(tg.chats()), min(pass, 3); got != want {
			t.Errorf("after pass %d: %d sends, want %d", pass, got, want)
		}
	}
}

// A delivery for a day that is over is dropped, not sent.
func TestRunDropsPastDays(t *testing.T) {
	st := newMemStore(user(100, "", true))
	st.etag = [2]string{`"v1"`, today.AddDays(-1).String()}
	if err := st.Enqueue(t.Context(), store.Pass{Batches: []store.Batch{
		{Day: today.AddDays(-1), Deliveries: []store.Delivery{{ChatID: 100, Text: "yesterday"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	tg := &fakeTelegram{}
	if err := newTestNotifier(&fakeSource{body: fixture(t, "empty_provider")}, tg, st).Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(tg.calls) != 0 || len(st.queue) != 0 {
		t.Errorf("calls %v, queue %d", tg.calls, len(st.queue))
	}
}

func TestRunSkipsFollowersOfUnchangedGroups(t *testing.T) {
	st := newMemStore(user(101, "1.1", true))
	st.schedule[today] = savedToday
	tg := &fakeTelegram{}
	if err := newTestNotifier(&fakeSource{body: fixture(t, "other_group_changed")}, tg, st).Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(tg.calls) != 0 || !strings.Contains(st.schedule[today], "станом на 10:45") {
		t.Errorf("calls %v, state %q", tg.calls, st.schedule[today])
	}
}

func TestRunFallsBackToTextWhenImageDoesNotFit(t *testing.T) {
	var ranges []string
	for h := 0; h < 24; h += 2 {
		ranges = append(ranges, fmt.Sprintf("з %02d:00 до %02d:30", h, h))
	}
	body := `[{"menuItems":[{"id":1,"description":"Графік погодинних відключень на 13.02.2026\nІнформація станом на 09:30 13.02.2026\n` +
		`Група 1.1. Електроенергії немає ` + strings.Join(ranges, ", ") + `.\nГрупа 2.1. Електроенергія є."}]}]`
	st := newMemStore(user(100, "", true), user(101, "2.1", true))
	tg := &fakeTelegram{}
	if err := newTestNotifier(&fakeSource{body: []byte(body)}, tg, st).Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(tg.calls) != 2 || tg.count(func(c call) bool { return c.photo != "" }) != 0 {
		t.Fatalf("calls = %v, want two text messages", tg.calls)
	}
	if !strings.Contains(tg.calls[0].caption, "Група 2.1. Електроенергія є.") {
		t.Errorf("text = %q", tg.calls[0].caption)
	}
}

func TestRunNothingToSend(t *testing.T) {
	for _, name := range []string{"empty_provider", "ignored_dates", "missing_dates"} {
		t.Run(name, func(t *testing.T) {
			st := newMemStore(user(100, "", true))
			st.schedule[today] = "old"
			tg := &fakeTelegram{}
			src := &fakeSource{body: fixture(t, name), etag: `"e"`}
			if err := newTestNotifier(src, tg, st).Run(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(tg.calls) != 0 || st.schedule[today] != "old" || st.etag[0] != `"e"` {
				t.Errorf("calls %v, state %q, etag %v", tg.calls, st.schedule[today], st.etag)
			}
		})
	}
}

func TestRunConcurrencyAndRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var users []store.User
		for id := range int64(40) {
			users = append(users, user(1000+id, "", true))
		}
		st := newMemStore(users...)
		tg := &fakeTelegram{latency: 10 * time.Millisecond}
		n := newTestNotifier(&fakeSource{body: fixture(t, "today")}, tg, st)
		n.Workers = 4
		n.Interval = 2 * time.Millisecond

		start := time.Now()
		if err := n.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(tg.calls) != 40 {
			t.Fatalf("sends = %d, want 40", len(tg.calls))
		}
		if tg.maxActive != n.Workers {
			t.Errorf("%d sends at once, want %d", tg.maxActive, n.Workers)
		}
		if elapsed := time.Since(start); elapsed < 39*n.Interval {
			t.Errorf("40 sends took %v, faster than the rate limit", elapsed)
		}
	})
}

func TestRunStopsWhenCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var users []store.User
		for id := range int64(20) {
			users = append(users, user(1000+id, "", true))
		}
		st := newMemStore(users...)
		tg := &fakeTelegram{}
		n := newTestNotifier(&fakeSource{body: fixture(t, "today")}, tg, st)
		n.Interval = 50 * time.Millisecond

		ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
		defer cancel()
		if err := n.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Run = %v, want the context's error", err)
		}
		if len(tg.calls) >= 20 {
			t.Errorf("all %d messages were sent after the deadline", len(tg.calls))
		}
	})
}

func TestRunSendsInChatOrder(t *testing.T) {
	// Subscribers are served in chat id order within a batch when one
	// worker sends.
	st := newMemStore(user(222, "", true), user(-100123, "", true), user(111, "", true))
	tg := &fakeTelegram{}
	n := newTestNotifier(&fakeSource{body: fixture(t, "today")}, tg, st)
	n.Workers = 1
	if err := n.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := tg.chats(); !slices.Equal(got, []int64{-100123, 111, 222}) {
		t.Errorf("order = %v", got)
	}
}
