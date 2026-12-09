package store_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
	"github.com/sl4wa/loe-schedule-go-api/internal/store"
	"github.com/sl4wa/loe-schedule-go-api/internal/store/storetest"
)

func TestMain(m *testing.M) { os.Exit(storetest.Main(m, "store_test")) }

var (
	ctx      = context.Background()
	today    = schedule.Date{Year: 2026, Month: time.February, Day: 13}
	tomorrow = today.AddDays(1)
)

func mustUser(t *testing.T, st *store.Store, chatID int64) store.User {
	t.Helper()
	u, ok, err := st.User(ctx, chatID)
	if err != nil || !ok {
		t.Fatalf("User(%d) = %v, %v", chatID, ok, err)
	}
	return u
}

func subscribe(t *testing.T, st *store.Store, ids ...int64) {
	t.Helper()
	for _, id := range ids {
		if _, err := st.Subscribe(ctx, id, ""); err != nil {
			t.Fatal(err)
		}
	}
}

// Subscribe subscribes with a group, or every group for "", and leaves an
// existing subscription untouched.
func TestSubscribe(t *testing.T) {
	st := storetest.Store(t)
	steps := []struct {
		chatID  int64
		group   string
		created bool
		want    string
	}{
		{7, "2.1", true, "2.1"},
		{7, "1.1", false, "2.1"}, // already subscribed: group unchanged
		{8, "", true, ""},
	}
	for _, s := range steps {
		created, err := st.Subscribe(ctx, s.chatID, s.group)
		if err != nil || created != s.created {
			t.Fatalf("Subscribe(%d, %q) = %v, %v; want %v", s.chatID, s.group, created, err, s.created)
		}
		if u := mustUser(t, st, s.chatID); u.Group != s.want || u.Initialized || u.Version != 1 {
			t.Errorf("after Subscribe(%d, %q): %+v, want group %q at version 1", s.chatID, s.group, u, s.want)
		}
	}
	if _, ok, err := st.User(ctx, 9); ok || err != nil {
		t.Errorf("User(9) = %v, %v; want not subscribed", ok, err)
	}
}

func TestSetGroup(t *testing.T) {
	st := storetest.Store(t)
	steps := []struct {
		group, previous string
		version         int
	}{
		{"1.1", "", 1}, // subscribes the chat with the group
		{"2.1", "1.1", 2},
		{"", "2.1", 3},
	}
	for _, s := range steps {
		prev, err := st.SetGroup(ctx, 7, s.group)
		if err != nil || prev != s.previous {
			t.Fatalf("SetGroup(%q) = %q, %v; want %q", s.group, prev, err, s.previous)
		}
		if u := mustUser(t, st, 7); u.Group != s.group || u.Version != s.version {
			t.Errorf("after SetGroup(%q): %+v, want version %d", s.group, u, s.version)
		}
	}
}

func TestGroupCheckConstraint(t *testing.T) {
	st := storetest.Store(t)
	_, err := st.SetGroup(ctx, 7, "abc")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Errorf("SetGroup(abc) = %v, want a check violation (23514)", err)
	}
}

// Optimistic locking: an update at a version someone else has moved past
// changes nothing and says so.
func TestUpdateGroupConflict(t *testing.T) {
	st := storetest.Store(t)
	subscribe(t, st, 7)
	read := mustUser(t, st, 7) // version 1

	// The notifier initializes the subscriber in between.
	if err := st.Enqueue(ctx, store.Pass{Today: today, Initialized: []int64{7}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateGroup(ctx, 7, read.Version, "3.1"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("UpdateGroup at a stale version = %v, want ErrConflict", err)
	}
	if u := mustUser(t, st, 7); u.Group != "" || !u.Initialized || u.Version != 2 {
		t.Errorf("after the conflict: %+v", u)
	}

	u, err := st.UpdateGroup(ctx, 7, 2, "3.1")
	if err != nil || u.Group != "3.1" || !u.Initialized || u.Version != 3 {
		t.Errorf("UpdateGroup at the current version = %+v, %v", u, err)
	}
	if _, err := st.UpdateGroup(ctx, 999, 1, "3.1"); !errors.Is(err, store.ErrConflict) {
		t.Errorf("UpdateGroup of a missing chat = %v, want ErrConflict", err)
	}
}

// Enqueue after a /stop or /set it raced with neither brings the
// chat back nor drops its group: each change is one UPDATE of the row.
func TestStopBeforeEnqueueStaysStopped(t *testing.T) {
	st := storetest.Store(t)
	subscribe(t, st, 7, 8)
	// The notifier has read both as new subscribers; then the bot handles
	// /stop from 7 and /set 2.1 from 8.
	if _, err := st.Remove(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetGroup(ctx, 8, "2.1"); err != nil {
		t.Fatal(err)
	}
	if err := st.Enqueue(ctx, store.Pass{Today: today, Initialized: []int64{7, 8}}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := st.User(ctx, 7); ok {
		t.Error("Enqueue brought back a chat that sent /stop")
	}
	if u := mustUser(t, st, 8); u.Group != "2.1" || !u.Initialized {
		t.Errorf("chat 8 = %+v, want group 2.1 and initialized", u)
	}
}

func TestRemove(t *testing.T) {
	st := storetest.Store(t)
	subscribe(t, st, 7)
	for i, want := range []bool{true, false} {
		if removed, err := st.Remove(ctx, 7); err != nil || removed != want {
			t.Errorf("Remove #%d = %v, %v; want %v", i+1, removed, err, want)
		}
	}
}

func TestUsersSorted(t *testing.T) {
	st := storetest.Store(t)
	subscribe(t, st, 222, -100123, 111)
	users, err := st.Users(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, u := range users {
		ids = append(ids, u.ChatID)
	}
	if !slices.Equal(ids, []int64{-100123, 111, 222}) {
		t.Errorf("order = %v", ids)
	}
}

func TestOffsetAndETag(t *testing.T) {
	st := storetest.Store(t)
	if _, ok, err := st.Offset(ctx); ok || err != nil {
		t.Errorf("Offset on an empty database = %v, %v", ok, err)
	}
	for _, o := range []int64{100, 205} {
		if err := st.SaveOffset(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if o, ok, err := st.Offset(ctx); o != 205 || !ok || err != nil {
		t.Errorf("Offset = %d, %v, %v", o, ok, err)
	}

	if etag, day, err := st.ETag(ctx); etag != "" || day != "" || err != nil {
		t.Errorf("ETag on an empty database = %q, %q, %v", etag, day, err)
	}
	for _, etag := range []string{`"v1"`, `"v2"`} {
		if err := st.Enqueue(ctx, store.Pass{Today: today, ETag: etag}); err != nil {
			t.Fatal(err)
		}
	}
	if etag, day, err := st.ETag(ctx); etag != `"v2"` || day != "2026-02-13" || err != nil {
		t.Errorf("ETag = %q, %q, %v", etag, day, err)
	}
}

func TestScheduleState(t *testing.T) {
	st := storetest.Store(t)
	texts := [2]string{"today\nline", "tomorrow\ttab"}
	if err := st.Enqueue(ctx, store.Pass{Today: today, Schedule: &texts}); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Schedule(ctx, today); got != texts || err != nil {
		t.Errorf("Schedule(today) = %q, %v", got, err)
	}
	// The next day, yesterday's tomorrow is today.
	if got, _ := st.Schedule(ctx, tomorrow); got != [2]string{"tomorrow\ttab", ""} {
		t.Errorf("Schedule(tomorrow) = %q", got)
	}
	// Saving replaces the whole state; "" saves nothing for that day.
	texts = [2]string{"", "new tomorrow"}
	if err := st.Enqueue(ctx, store.Pass{Today: today, Schedule: &texts}); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.Schedule(ctx, today); got != texts {
		t.Errorf("Schedule after replacing = %q", got)
	}
}

func TestScheduleDay(t *testing.T) {
	st := storetest.Store(t)
	texts := [2]string{"", "tomorrow"}
	if err := st.Enqueue(ctx, store.Pass{Today: today, Schedule: &texts}); err != nil {
		t.Fatal(err)
	}
	for day, want := range map[schedule.Date]string{today: "", tomorrow: "tomorrow", today.AddDays(2): ""} {
		body, ok, err := st.ScheduleDay(ctx, day)
		if err != nil || ok != (want != "") || body != want {
			t.Errorf("ScheduleDay(%s) = %q, %v, %v; want %q", day, body, ok, err, want)
		}
	}
}

func photo(name string) *store.Photo {
	return &store.Photo{Name: name, Data: []byte("\x89PNG " + name)}
}

func batch(p *store.Photo, day schedule.Date, chats ...int64) store.Batch {
	b := store.Batch{Photo: p, Day: day}
	for _, c := range chats {
		b.Deliveries = append(b.Deliveries, store.Delivery{ChatID: c, Text: "caption"})
	}
	return b
}

// A chat the bot removed after the notifier read the subscribers gets no
// delivery, and the pass still commits; the foreign key itself stays
// enforced.
func TestEnqueueSkipsRemovedSubscribers(t *testing.T) {
	st := storetest.Store(t)
	subscribe(t, st, 1, 2, 3)
	gone := storetest.Int(t, st, `SELECT id FROM subscriptions WHERE chat_id = 2`)
	if _, err := st.Remove(ctx, 2); err != nil {
		t.Fatal(err)
	}

	p := photo("2026-02-13.png")
	pass := store.Pass{Today: today, Batches: []store.Batch{batch(p, today, 1, 2, 3), batch(nil, today, 3, 2)}}
	if err := st.Enqueue(ctx, pass); err != nil {
		t.Fatal(err)
	}
	if n := storetest.Int(t, st, `SELECT count(*) FROM deliveries`); n != 3 {
		t.Errorf("%d deliveries, want 3", n)
	}
	if n := storetest.Int(t, st, `SELECT count(*) FROM photos`); n != 1 {
		t.Errorf("%d photos, want 1", n)
	}

	_, err := st.Pool().Exec(ctx, `INSERT INTO deliveries (sub_id, day, body) VALUES ($1, '2026-02-13', 'x')`, gone)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		t.Errorf("INSERT … VALUES for a removed subscription = %v, want a foreign key violation (23503)", err)
	}
}

// The state, ETag, images, deliveries and initialized subscribers are saved
// together or not at all.
func TestEnqueueIsAtomic(t *testing.T) {
	st := storetest.Store(t)
	subscribe(t, st, 1)
	texts := [2]string{"today", ""}
	pass := store.Pass{
		Today: today, ETag: `"v1"`, Schedule: &texts, Initialized: []int64{1},
		Batches: []store.Batch{
			batch(photo("2026-02-13.png"), today, 1),
			batch(photo("not an image"), today, 1), // violates photos.name's CHECK
		},
	}
	if err := st.Enqueue(ctx, pass); err == nil {
		t.Fatal("Enqueue with an invalid photo succeeded")
	}
	etag, _, _ := st.ETag(ctx)
	state, _ := st.Schedule(ctx, today)
	n := storetest.Int(t, st, `SELECT count(*) FROM deliveries`) + storetest.Int(t, st, `SELECT count(*) FROM photos`)
	if etag != "" || state != [2]string{} || n != 0 || mustUser(t, st, 1).Initialized {
		t.Errorf("a failed pass left etag %q, state %q, %d rows, %+v", etag, state, n, mustUser(t, st, 1))
	}
}

// send returns a sender that records the jobs it gets and answers with out.
func send(jobs *[]store.Job, out store.Outcome) func(store.Job) store.Result {
	return func(j store.Job) store.Result {
		*jobs = append(*jobs, j)
		return store.Result{Outcome: out, Err: errors.New("boom")}
	}
}

func deliver(t *testing.T, st *store.Store, skip []int64, fn func(store.Job) store.Result) (store.Job, bool) {
	t.Helper()
	j, ok, err := st.Deliver(ctx, 3, skip, fn)
	if err != nil {
		t.Fatal(err)
	}
	return j, ok
}

// Workers take different rows (SKIP LOCKED), and a subscriber's tomorrow
// waits until their today is recorded.
func TestDeliverSkipsLockedAndKeepsOrder(t *testing.T) {
	st := storetest.Store(t)
	subscribe(t, st, 1, 2)
	pass := store.Pass{Today: today, Batches: []store.Batch{
		batch(nil, today, 1, 2),
		batch(nil, tomorrow, 1, 2),
	}}
	if err := st.Enqueue(ctx, pass); err != nil {
		t.Fatal(err)
	}

	var order []string
	var visit func(depth int) func(store.Job) store.Result
	visit = func(depth int) func(store.Job) store.Result {
		return func(j store.Job) store.Result {
			order = append(order, strings.Repeat(">", depth)+string(rune('0'+j.ChatID))+":"+string(rune('0'+j.ID)))
			// While this row is locked, another worker takes the next one.
			deliver(t, st, nil, visit(depth+1))
			return store.Result{Outcome: store.Sent}
		}
	}
	for {
		if _, ok := deliver(t, st, nil, visit(0)); !ok {
			break
		}
	}
	// Worker 0 takes delivery 1 (chat 1, today); a second worker skips it
	// and takes 2 (chat 2, today); a third finds nothing: 3 and 4 wait for
	// today's of their chat. Then 3 and 4 go the same way.
	want := []string{"1:1", ">2:2", "1:3", ">2:4"}
	if !slices.Equal(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
}

func TestDeliverOutcomes(t *testing.T) {
	st := storetest.Store(t)
	subscribe(t, st, 1, 2)
	if err := st.Enqueue(ctx, store.Pass{Today: today, Batches: []store.Batch{
		batch(nil, today, 1, 2), batch(nil, tomorrow, 2),
	}}); err != nil {
		t.Fatal(err)
	}
	var jobs []store.Job

	// Later records nothing: the same row comes again.
	deliver(t, st, nil, send(&jobs, store.Later))
	deliver(t, st, nil, send(&jobs, store.Later))
	if jobs[0].ID != 1 || jobs[1].ID != 1 || jobs[1].Attempts != 0 {
		t.Fatalf("after Later: %+v", jobs)
	}

	// Failed counts an attempt and keeps the error; a skipped row is not
	// taken again in the same pass.
	jobs = nil
	deliver(t, st, nil, send(&jobs, store.Failed))
	j, _ := deliver(t, st, []int64{1}, send(&jobs, store.Failed))
	if j.ID != 2 {
		t.Fatalf("with 1 skipped got %d, want 2", j.ID)
	}
	if got := storetest.Int(t, st, `SELECT attempts FROM deliveries WHERE id = 1 AND last_error = 'boom'`); got != 1 {
		t.Errorf("attempts = %d", got)
	}
	// 3 is chat 2's tomorrow, held back while 2 (its today) is pending.
	if _, ok := deliver(t, st, []int64{1, 2}, send(&jobs, store.Sent)); ok {
		t.Error("a later delivery overtook a pending one of the same chat")
	}

	// A delivery out of attempts no longer holds the chat's next one back.
	for range 2 {
		deliver(t, st, []int64{1}, send(&jobs, store.Failed))
	}
	jobs = nil
	deliver(t, st, []int64{1}, send(&jobs, store.Sent))
	if len(jobs) != 1 || jobs[0].ID != 3 {
		t.Errorf("after 2 ran out of attempts got %+v, want delivery 3", jobs)
	}

	// Unsubscribe removes the chat; its deliveries go with it.
	if err := st.Enqueue(ctx, store.Pass{Today: today, Batches: []store.Batch{batch(nil, tomorrow, 1)}}); err != nil {
		t.Fatal(err)
	}
	deliver(t, st, nil, send(&jobs, store.Unsubscribe))
	if _, ok, _ := st.User(ctx, 1); ok {
		t.Error("Unsubscribe kept the chat")
	}
	if n := storetest.Int(t, st, `SELECT count(*) FROM deliveries d WHERE NOT EXISTS (SELECT 1 FROM subscriptions s WHERE s.id = d.sub_id)`); n != 0 {
		t.Errorf("%d deliveries outlived their subscription", n)
	}
	if n, err := st.Pending(ctx, 3); n != 0 || err != nil {
		t.Errorf("Pending = %d, %v", n, err)
	}
}

// Wait for PostgreSQL to report an actual lock wait in this test schema.
// A deadline bounds a failed test even if the other worker never blocks.
func waitForLock(t *testing.T, st *store.Store, table string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const query = `SELECT EXISTS (
 SELECT FROM pg_locks
 WHERE relation = $1::regclass AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
 AND cardinality(pg_blocking_pids(pid)) > 0
 )`
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		var blocked bool
		if err := st.Pool().QueryRow(ctx, query, table).Scan(&blocked); err != nil {
			t.Errorf("waiting for lock on %s: %v", table, err)
			return
		}
		if blocked {
			return
		}
		select {
		case <-ctx.Done():
			t.Errorf("no worker blocked on %s", table)
			return
		case <-tick.C:
		}
	}
}

// One worker uploads a photo that has no file_id; another worker sending
// the same photo waits for that commit and gets the file_id.
func TestDeliverUploadsPhotoOnce(t *testing.T) {
	st := storetest.Store(t)
	subscribe(t, st, 1, 2)
	if err := st.Enqueue(ctx, store.Pass{Today: today, Batches: []store.Batch{
		batch(photo("2026-02-13.png"), today, 1, 2),
	}}); err != nil {
		t.Fatal(err)
	}

	var j store.Job
	done := make(chan error, 1)
	deliver(t, st, nil, func(first store.Job) store.Result {
		if first.FileID != "" || len(first.PhotoData) == 0 {
			t.Errorf("first job = %+v, want the PNG to upload", first)
		}
		go func() {
			var err error
			j, _, err = st.Deliver(ctx, 3, nil, func(store.Job) store.Result {
				return store.Result{Outcome: store.Sent}
			})
			done <- err
		}()
		waitForLock(t, st, "photos")
		return store.Result{Outcome: store.Sent, FileID: "fid-1"}
	})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if j.ChatID != 2 || j.FileID != "fid-1" || j.PhotoData != nil {
		t.Errorf("second job = %+v, want chat 2 with file_id fid-1 and no PNG", j)
	}
}

// A /stop while the notifier is sending to the same chat waits for the
// send to be recorded, rather than deadlocking with a worker that removes
// the chat.
func TestRemoveWaitsForSend(t *testing.T) {
	st := storetest.Store(t)
	subscribe(t, st, 1)
	if err := st.Enqueue(ctx, store.Pass{Today: today, Batches: []store.Batch{batch(nil, today, 1)}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	deliver(t, st, nil, func(j store.Job) store.Result {
		go func() {
			_, err := st.Remove(ctx, 1)
			done <- err
		}()
		waitForLock(t, st, "subscriptions")
		return store.Result{Outcome: store.Unsubscribe} // the chat blocked the bot
	})
	if err := <-done; err != nil {
		t.Errorf("Remove = %v", err)
	}
}

// Deliveries and images of past days are dropped, not sent late.
func TestDropBefore(t *testing.T) {
	st := storetest.Store(t)
	subscribe(t, st, 1)
	yesterday := today.AddDays(-1)
	if err := st.Enqueue(ctx, store.Pass{Today: yesterday, Batches: []store.Batch{
		batch(photo("2026-02-12.png"), yesterday, 1),
		batch(photo("2026-02-13.png"), today, 1),
	}}); err != nil {
		t.Fatal(err)
	}
	n, err := st.DropBefore(ctx, today)
	if err != nil || n != 1 {
		t.Fatalf("DropBefore = %d, %v", n, err)
	}
	if got := storetest.Int(t, st, `SELECT count(*) FROM photos WHERE day = '2026-02-13'`); got != 1 {
		t.Error("today's photo was dropped")
	}
	if got := storetest.Int(t, st, `SELECT count(*) FROM photos`); got != 1 {
		t.Error("yesterday's photo was kept")
	}
}
