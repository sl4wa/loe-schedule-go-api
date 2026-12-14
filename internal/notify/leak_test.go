package notify

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sl4wa/loe-schedule-go-api/internal/store"
)

// The sender's workers leave no goroutine behind and stop at once, whether
// a run finishes, is cancelled while workers wait for a rate-limit token or
// a 429 pause, or stops on a queue error. synctest.Test fails when a goroutine started in
// it is still blocked at the end; its fake clock makes the hour-long waits
// below instant.
func TestRunLeavesNoGoroutines(t *testing.T) {
	errQueue := errors.New("queue is down")
	tests := []struct {
		name     string
		interval time.Duration // between sends
		timeout  time.Duration // 0: no deadline
		tg       func() *fakeTelegram
		failAt   int // the Deliver call that fails; 0: none
		wantErr  error
	}{
		{name: "finished", interval: time.Second},
		{
			name: "cancelled waiting for a token", interval: time.Hour, timeout: 90 * time.Minute,
			wantErr: context.DeadlineExceeded,
		},
		{
			name: "cancelled in a 429 pause", timeout: 30 * time.Minute,
			tg: func() *fakeTelegram {
				return &fakeTelegram{limited: map[int64]int{1000: 1}, retryAfter: time.Hour}
			},
			wantErr: context.DeadlineExceeded,
		},
		{name: "queue error", interval: time.Second, failAt: 3, wantErr: errQueue},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var users []store.User
				for id := range int64(10) {
					users = append(users, user(1000+id, "", true))
				}
				var st Store = newMemStore(users...)
				if tt.failAt > 0 {
					st = &failingQueue{memStore: st.(*memStore), failAt: tt.failAt, err: errQueue}
				}
				tg := &fakeTelegram{}
				if tt.tg != nil {
					tg = tt.tg()
				}
				n := newTestNotifier(&fakeSource{body: fixture(t, "today")}, tg, st)
				n.Workers = 3
				n.Interval = tt.interval

				ctx := t.Context()
				if tt.timeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tt.timeout)
					defer cancel()
				}
				start := time.Now()
				if err := n.Run(ctx); !errors.Is(err, tt.wantErr) {
					t.Fatalf("Run = %v, want %v", err, tt.wantErr)
				}
				// The clock is fake, so a cancelled run stops exactly at
				// its deadline, not at the next token or after the pause.
				if elapsed := time.Since(start); tt.timeout > 0 && elapsed != tt.timeout {
					t.Errorf("Run returned %v after it started, want at the deadline, %v", elapsed, tt.timeout)
				}
				// Every goroutine Run started has returned: none is left
				// waiting on a token, a timer or the queue.
				synctest.Wait()
			})
		})
	}
}

// failingQueue fails the failAt-th call to Deliver and every one after it.
type failingQueue struct {
	*memStore
	mu     sync.Mutex
	calls  int
	failAt int
	err    error
}

func (q *failingQueue) Deliver(ctx context.Context, maxAttempts int, skip []int64, send func(store.Job) store.Result) (store.Job, bool, error) {
	q.mu.Lock()
	q.calls++
	fail := q.calls >= q.failAt
	q.mu.Unlock()
	if fail {
		return store.Job{}, false, q.err
	}
	return q.memStore.Deliver(ctx, maxAttempts, skip, send)
}
