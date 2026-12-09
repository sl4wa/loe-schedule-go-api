package notify

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
	"github.com/sl4wa/loe-schedule-go-api/internal/store/storetest"
	"github.com/sl4wa/loe-schedule-go-api/internal/telegram"
)

// The integration tests below use the database in TEST_DATABASE_URL, in a
// schema of their own; without it they skip.
func TestMain(m *testing.M) { os.Exit(storetest.Main(m, "notify_test")) }

// scheduleAPI serves body with ETag "v1" and answers 304 to it.
func scheduleAPI(t *testing.T, body []byte) schedule.HTTPSource {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Write(body)
	}))
	t.Cleanup(api.Close)
	return schedule.HTTPSource{URL: api.URL, Client: &http.Client{Timeout: time.Second}}
}

// botAPI is a Telegram Bot API server that logs each send as
// "chat:photo", where photo is "upload" or the file_id sent. Chat 102 has
// blocked the bot. onSend, if set, runs after a send is logged.
type botAPI struct {
	mu     sync.Mutex
	log    []string
	onSend func(n int)
}

func (b *botAPI) start(t *testing.T) *telegram.Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseMultipartForm(1 << 20)
		chat := r.FormValue("chat_id")
		photo := r.FormValue("photo")
		if _, _, err := r.FormFile("photo"); err == nil {
			photo = "upload"
		}
		b.mu.Lock()
		b.log = append(b.log, chat+":"+photo)
		n := len(b.log)
		b.mu.Unlock()
		if b.onSend != nil {
			b.onSend(n)
		}
		if chat == "102" {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"ok":false,"description":"Forbidden: bot was blocked by the user"}`)
			return
		}
		fmt.Fprintf(w, `{"ok":true,"result":{"photo":[{"file_id":"small"},{"file_id":"fid-%s"}]}}`, chat)
	}))
	t.Cleanup(srv.Close)
	return telegram.New("token", telegram.Options{BaseURL: srv.URL, SendTimeout: time.Second})
}

func (b *botAPI) sends() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.log)
}

// TestIntegration runs the notifier with the PostgreSQL store, the real
// Telegram client and HTTP source against httptest servers, twice: the
// second run gets 304 and sends nothing.
func TestIntegration(t *testing.T) {
	st := storetest.Store(t)
	storetest.Exec(t, st, `INSERT INTO subscriptions (chat_id, initialized) VALUES (100,true),(101,true),(102,true)`)
	storetest.Exec(t, st, `INSERT INTO subscriptions (chat_id, grp) VALUES (201, '1.1')`)

	tg := &botAPI{}
	n := newTestNotifier(scheduleAPI(t, fixture(t, "today")), tg.start(t), st)
	n.Workers = 1 // deliveries in id order, so the uploads are predictable

	ctx := t.Context()
	if err := n.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if etag, day, _ := st.ETag(ctx); etag != `"v1"` || day != "2026-02-13" {
		t.Errorf("etag = %q, %q", etag, day)
	}
	if state, _ := st.Schedule(ctx, today); !strings.HasPrefix(state[0], "Графік погодинних відключень на 13.02.2026\n\n") {
		t.Errorf("schedule state = %q", state)
	}
	if u, _, _ := st.User(ctx, 201); !u.Initialized || u.Group != "1.1" || u.Version != 2 {
		t.Errorf("new subscriber after the run = %+v", u)
	}
	if _, ok, _ := st.User(ctx, 102); ok {
		t.Error("the blocked subscriber is still there")
	}
	if u, _, _ := st.User(ctx, 101); u.Version != 1 {
		t.Errorf("subscriber 101 changed: %+v", u)
	}
	want := []string{"100:upload", "101:fid-100", "102:fid-100", "201:upload"}
	if got := tg.sends(); !slices.Equal(got, want) {
		t.Errorf("sends = %v, want %v", got, want)
	}
	if got := storetest.Int(t, st, `SELECT count(*) FROM photos WHERE file_id IS NOT NULL`); got != 2 {
		t.Errorf("%d photos have a file_id, want 2", got)
	}

	tg.log = nil
	if err := n.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if got := tg.sends(); len(got) != 0 {
		t.Errorf("an unchanged schedule was sent: %v", got)
	}
}

// A broadcast cancelled midway is finished by the next pass, even when the
// API answers 304.
func TestIntegrationResumesAfterCancel(t *testing.T) {
	st := storetest.Store(t)
	storetest.Exec(t, st, `INSERT INTO subscriptions (chat_id, initialized)
		SELECT 1000 + n, true FROM generate_series(1, 30) AS n`)

	ctx, cancel := context.WithCancel(t.Context())
	tg := &botAPI{onSend: func(n int) {
		if n == 10 {
			cancel() // SIGTERM in the middle of the broadcast
		}
	}}
	n := newTestNotifier(scheduleAPI(t, fixture(t, "today")), tg.start(t), st)
	n.Workers = 4

	if err := n.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("first run = %v, want context.Canceled", err)
	}
	pending, err := st.Pending(t.Context(), n.MaxAttempts)
	if err != nil || pending == 0 {
		t.Fatalf("pending after the cancelled run = %d, %v; want some left", pending, err)
	}
	first := len(tg.sends())

	if err := n.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, s := range tg.sends() {
		chat, _, _ := strings.Cut(s, ":")
		got[chat]++
	}
	for id := 1001; id <= 1030; id++ {
		if got[fmt.Sprint(id)] == 0 {
			t.Errorf("chat %d never got the schedule", id)
		}
	}
	// At least once: a send cut off by the cancel may be repeated, at
	// most one per worker.
	if extra := len(tg.sends()) - 30; extra > n.Workers {
		t.Errorf("%d repeated sends, want at most %d", extra, n.Workers)
	}
	if pending, _ := st.Pending(t.Context(), n.MaxAttempts); pending != 0 {
		t.Errorf("%d deliveries still pending", pending)
	}
	t.Logf("first run sent %d, second %d", first, len(tg.sends())-first)
}

// Many workers against the database: every subscriber gets today before
// tomorrow, and each image is uploaded once.
func TestIntegrationOrderAndUploads(t *testing.T) {
	st := storetest.Store(t)
	storetest.Exec(t, st, `INSERT INTO subscriptions (chat_id, initialized)
		SELECT 1000 + n, true FROM generate_series(1, 40) AS n`)
	tg := &botAPI{}
	n := newTestNotifier(scheduleAPI(t, fixture(t, "today_tomorrow")), tg.start(t), st)
	n.Workers = 8
	if err := n.Run(t.Context()); err != nil {
		t.Fatal(err)
	}

	// The photos' ids follow the day: the lower id is today.
	var todayID int64
	if err := st.Pool().QueryRow(t.Context(), `SELECT min(id) FROM photos`).Scan(&todayID); err != nil {
		t.Fatal(err)
	}
	rows, err := st.Pool().Query(t.Context(), `
		SELECT s.chat_id, d.photo_id FROM deliveries d JOIN subscriptions s ON s.id = d.sub_id
		ORDER BY d.sent_at, d.id`)
	if err != nil {
		t.Fatal(err)
	}
	seenToday := map[int64]bool{}
	for rows.Next() {
		var chat, photo int64
		if err := rows.Scan(&chat, &photo); err != nil {
			t.Fatal(err)
		}
		if photo == todayID {
			seenToday[chat] = true
		} else if !seenToday[chat] {
			t.Errorf("chat %d got tomorrow before today", chat)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got := len(tg.sends()); got != 80 {
		t.Errorf("sends = %d, want 80", got)
	}
	uploads := 0
	for _, s := range tg.sends() {
		if strings.HasSuffix(s, ":upload") {
			uploads++
		}
	}
	if uploads != 2 {
		t.Errorf("uploads = %d, want 2", uploads)
	}
}

func TestRunUploadsOnceAndReusesFileID(t *testing.T) {
	st := storetest.Store(t)
	storetest.Exec(t, st, `INSERT INTO subscriptions (chat_id,grp,initialized) VALUES
 (100,NULL,true),(101,'1.1',true),(102,'9.9',true),(103,'1.1',true),(200,NULL,false)`)
	tg := &fakeTelegram{}
	if err := newTestNotifier(&fakeSource{body: fixture(t, "today")}, tg, st).Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := tg.count(uploads); got != 2 {
		t.Errorf("uploads = %d, want 2: %v", got, tg.calls)
	}
	if got := tg.count(func(c call) bool { return c.photo == "2026-02-13.png" }); got != 1 {
		t.Errorf("full image uploaded %d times, want 1", got)
	}
	if got := tg.count(func(c call) bool { return strings.HasPrefix(c.photo, "id:") }); got != 3 {
		t.Errorf("sends by file id = %d, want 3: %v", got, tg.calls)
	}
	if got := len(tg.calls); got != 5 {
		t.Errorf("sends = %d, want 5", got)
	}
}

func TestRunRetriesUploadAndRemovesBlocked(t *testing.T) {
	st := storetest.Store(t)
	storetest.Exec(t, st, `INSERT INTO subscriptions (chat_id,initialized) VALUES (100,true),(101,true),(102,true)`)
	tg := &fakeTelegram{errors: map[int64]error{100: telegram.ErrForbidden}}
	n := newTestNotifier(&fakeSource{body: fixture(t, "today_tomorrow")}, tg, st)
	n.Workers = 1
	if err := n.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.User(t.Context(), 100); err != nil {
		t.Fatal(err)
	} else if ok {
		t.Error("the subscriber who blocked the bot was kept")
	}
	// 100 is tried once, for today; its tomorrow goes with the subscription.
	if got := tg.count(func(c call) bool { return c.chat == 100 }); got != 1 {
		t.Errorf("chat 100 got %d sends, want 1", got)
	}
	// Today: upload to 100 fails, upload to 101 succeeds, 102 reuses it.
	// Tomorrow: upload to 101, 102 reuses it.
	if got := tg.count(uploads); got != 3 {
		t.Errorf("uploads = %d, want 3: %v", got, tg.calls)
	}
	if got := tg.count(func(c call) bool { return c.photo == "id:fid-101" }); got != 2 {
		t.Errorf("file id of 101 reused %d times, want 2", got)
	}
}
