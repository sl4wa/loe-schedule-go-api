package bot

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/sl4wa/loe-schedule-go-api/internal/store"
	"github.com/sl4wa/loe-schedule-go-api/internal/telegram"
)

// memStore is an in-memory Store. err, when set, fails every user call.
type memStore struct {
	users     map[int64]store.User
	offset    int64
	hasOffset bool
	err       error
}

func newMemStore() *memStore { return &memStore{users: map[int64]store.User{}} }

func (m *memStore) Offset(context.Context) (int64, bool, error) { return m.offset, m.hasOffset, nil }
func (m *memStore) SaveOffset(ctx context.Context, o int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.offset, m.hasOffset = o, true
	return nil
}

func (m *memStore) User(ctx context.Context, id int64) (store.User, bool, error) {
	u, ok := m.users[id]
	return u, ok, m.err
}

func (m *memStore) Subscribe(ctx context.Context, id int64, group string) (bool, error) {
	if m.err != nil {
		return false, m.err
	}
	if _, ok := m.users[id]; ok {
		return false, nil
	}
	m.users[id] = store.User{ChatID: id, Group: group}
	return true, nil
}

func (m *memStore) SetGroup(ctx context.Context, id int64, group string) (string, error) {
	if m.err != nil {
		return "", m.err
	}
	u, ok := m.users[id]
	if !ok {
		u = store.User{ChatID: id}
	}
	prev := u.Group
	u.Group = group
	m.users[id] = u
	return prev, nil
}

func (m *memStore) Remove(ctx context.Context, id int64) (bool, error) {
	if m.err != nil {
		return false, m.err
	}
	_, ok := m.users[id]
	delete(m.users, id)
	return ok, nil
}

// fakeTelegram serves one batch of updates and records the replies.
type fakeTelegram struct {
	mu      sync.Mutex
	updates []telegram.Update
	pollErr error
	sendErr error
	sent    []string
	offsets []int64
	onSend  func() // called inside SendMessage
	// sendCtxErrs is the reply context's error, after onSend.
	sendCtxErrs []error
}

func (f *fakeTelegram) GetUpdates(ctx context.Context, offset int64) ([]telegram.Update, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.offsets = append(f.offsets, offset)
	if f.pollErr != nil {
		return nil, f.pollErr
	}
	return f.updates, nil
}

func (f *fakeTelegram) SendMessage(ctx context.Context, chatID int64, text string, html bool) error {
	if f.onSend != nil {
		f.onSend()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, text)
	f.sendCtxErrs = append(f.sendCtxErrs, ctx.Err())
	return f.sendErr
}

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func update(id, chat int64, msg string) telegram.Update {
	return telegram.Update{ID: id, Message: &telegram.Message{Chat: &telegram.Chat{ID: chat}, Text: &msg}}
}

func TestHandle(t *testing.T) {
	type step struct {
		msg   string
		reply string // a prefix of the expected reply
	}
	tests := []struct {
		name      string
		before    map[int64]store.User
		steps     []step
		wantGroup string
		wantUser  bool
	}{
		{
			name:     "start, then start again",
			steps:    []step{{"/start", "Ви підписалися"}, {"/start", "Ви вже підписані"}},
			wantUser: true,
		},
		{
			name:     "start addressed to the bot",
			steps:    []step{{"/start@PowerOutageBot", "Ви підписалися"}},
			wantUser: true,
		},
		{
			name:  "a command that only starts with start",
			steps: []step{{"/started", "Не вдалося розпізнати повідомлення"}, {"/start@", "Не вдалося розпізнати повідомлення"}},
		},
		{
			name:  "free text and unknown commands",
			steps: []step{{"Стрийська", "Не вдалося розпізнати повідомлення"}, {"/subscription", "Не вдалося розпізнати"}, {"/help", "Не вдалося розпізнати"}},
		},
		{
			name:   "stop",
			before: map[int64]store.User{1: {ChatID: 1}},
			steps:  []step{{"/stop", "Ви відписалися"}, {"/stop@bot", "Ви не маєте активної підписки"}},
		},
		{
			name: "set shows usage, follows, shows group",
			steps: []step{
				{"/set", "Надішліть номер своєї групи"},
				{"/set 1.1", "Тепер ви отримуватимете графік для групи 1.1."},
				{"/set", "Ви отримуєте графік для групи 1.1."},
			},
			wantGroup: "1.1",
			wantUser:  true,
		},
		{
			name:      "set addressed with spaces",
			before:    map[int64]store.User{1: {ChatID: 1, Group: "1.1"}},
			steps:     []step{{"/set@PowerOutageBot  2.1 ", "Тепер ви отримуватимете графік для групи 2.1."}},
			wantGroup: "2.1",
			wantUser:  true,
		},
		{
			name: "invalid groups",
			steps: []step{
				{"/set abc", "Не вдалося розпізнати групу"},
				{"/set 1", "Не вдалося розпізнати групу"},
				{"/set 1.1 2.1", "Не вдалося розпізнати групу"},
				{"/settings", "Не вдалося розпізнати повідомлення"},
			},
		},
		{
			name: "bare group numbers",
			steps: []step{
				{" 2.1 ", "Тепер ви отримуватимете графік для групи 2.1."},
				{"4,2", "Тепер ви отримуватимете графік для групи 4.2."},
				{"/set 5,1", "Тепер ви отримуватимете графік для групи 5.1."},
				{"привіт", "Не вдалося розпізнати повідомлення"},
			},
			wantGroup: "5.1",
			wantUser:  true,
		},
		{
			name:     "unset",
			before:   map[int64]store.User{1: {ChatID: 1, Group: "3.2"}},
			steps:    []step{{"/unset", "Тепер ви знову отримуватимете графік усіх груп."}, {"/unset", "Ви вже отримуєте графік усіх груп."}},
			wantUser: true,
		},
		{
			name:  "unset without subscription",
			steps: []step{{"/unset", "Ви не маєте активної підписки."}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newMemStore()
			for id, u := range tt.before {
				st.users[id] = u
			}
			b := New(&fakeTelegram{}, st, discard())
			for _, s := range tt.steps {
				reply, err := b.Handle(context.Background(), 1, s.msg)
				if err != nil {
					t.Fatalf("Handle(%q): %v", s.msg, err)
				}
				if !strings.HasPrefix(reply, s.reply) {
					t.Errorf("Handle(%q) = %q, want prefix %q", s.msg, reply, s.reply)
				}
			}
			u, ok := st.users[1]
			if ok != tt.wantUser || u.Group != tt.wantGroup {
				t.Errorf("user = %+v, %v; want group %q, subscribed %v", u, ok, tt.wantGroup, tt.wantUser)
			}
		})
	}
}

func TestHandleStoreErrors(t *testing.T) {
	st := newMemStore()
	st.err = errors.New("disk full")
	b := New(&fakeTelegram{}, st, discard())
	for _, msg := range []string{"/start", "/set 1.1", "/unset"} {
		if _, err := b.Handle(context.Background(), 1, msg); err == nil {
			t.Errorf("Handle(%q) hid a store error", msg)
		}
	}
	// These answer with the generic error instead.
	for _, msg := range []string{"/stop", "/set"} {
		if reply, err := b.Handle(context.Background(), 1, msg); err != nil || !strings.HasPrefix(reply, "Сталася помилка") {
			t.Errorf("Handle(%q) = %q, %v", msg, reply, err)
		}
	}
}

func TestPollAdvancesOffset(t *testing.T) {
	st := newMemStore()
	tg := &fakeTelegram{updates: []telegram.Update{
		update(100, 42, "/start"),
		{ID: 101}, // an update without a message, such as an edit
		update(102, 42, "/stop"),
	}}
	if err := New(tg, st, discard()).Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st.offset != 103 || len(tg.sent) != 2 {
		t.Errorf("offset %d, sent %q", st.offset, tg.sent)
	}
	if _, ok := st.users[42]; ok {
		t.Error("start then stop left a subscription")
	}

	// The next poll asks from the saved offset.
	tg.updates = nil
	New(tg, st, discard()).Poll(context.Background())
	if got := tg.offsets[len(tg.offsets)-1]; got != 103 {
		t.Errorf("polled from %d, want 103", got)
	}
}

func TestPollSendFailureStillAdvances(t *testing.T) {
	st := newMemStore()
	sendErr := &telegram.APIError{Method: "sendMessage", Status: 500, Description: "boom"}
	tg := &fakeTelegram{updates: []telegram.Update{update(20, 45, "/start"), update(21, 46, "/start")}, sendErr: sendErr}
	err := New(tg, st, discard()).Poll(context.Background())
	var apiErr *telegram.APIError
	if !errors.As(err, &apiErr) || apiErr.Description != "boom" {
		t.Errorf("Poll = %v, want the send error", err)
	}
	if st.offset != 22 || len(st.users) != 2 {
		t.Errorf("offset %d, users %v", st.offset, st.users)
	}
}

func TestPollHandlerFailureKeepsUpdate(t *testing.T) {
	st := newMemStore()
	st.err = errors.New("disk full")
	tg := &fakeTelegram{updates: []telegram.Update{update(30, 45, "/start")}}
	if err := New(tg, st, discard()).Poll(context.Background()); !errors.Is(err, errHandler) {
		t.Errorf("Poll = %v, want errHandler", err)
	}
	if st.hasOffset {
		t.Error("the offset moved past an update that was not handled")
	}
}

func TestRunOnceReturnsPollError(t *testing.T) {
	b := New(&fakeTelegram{pollErr: errors.New("timeout")}, newMemStore(), discard())
	b.Once = true
	if err := b.Run(context.Background()); err == nil {
		t.Error("Run with Once hid a poll error")
	}
}

// A shutdown during an update finishes it: the reply is sent with a context
// that is not cancelled, the offset is saved and the next update waits.
func TestRunShutdownFinishesCurrentUpdate(t *testing.T) {
	st := newMemStore()
	ctx, cancel := context.WithCancel(context.Background())
	tg := &fakeTelegram{
		updates: []telegram.Update{update(1, 42, "/start"), update(2, 43, "/start")},
		onSend:  cancel, // SIGTERM arrives while the first reply is being sent
	}
	if err := New(tg, st, discard()).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(tg.sent) != 1 || tg.sendCtxErrs[0] != nil {
		t.Errorf("sent %q; reply context err %v", tg.sent, tg.sendCtxErrs)
	}
	if _, ok := st.users[42]; !ok {
		t.Error("the update being handled at shutdown did not subscribe")
	}
	if st.offset != 2 {
		t.Errorf("offset = %d, want 2", st.offset)
	}
	if _, ok := st.users[43]; ok {
		t.Error("the update after the shutdown was handled")
	}
}

func TestParseCommand(t *testing.T) {
	tests := []struct {
		in, name, rest string
		ok             bool
	}{
		{"/start", "start", "", true},
		{"/set@Bot 1.1", "set", " 1.1", true},
		{"/set\t1.1", "set", "\t1.1", true},
		{"/started", "started", "", true},
		{"/start@", "", "", false},
		{"/start!", "", "", false},
		{"/", "", "", false},
		{"start", "", "", false},
	}
	for _, tt := range tests {
		name, rest, ok := parseCommand(tt.in)
		if name != tt.name || rest != tt.rest || ok != tt.ok {
			t.Errorf("parseCommand(%q) = %q, %q, %v", tt.in, name, rest, ok)
		}
	}
}
