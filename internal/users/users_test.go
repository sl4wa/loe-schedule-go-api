package users

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/sl4wa/loe-schedule-go-api/internal/store"
	"github.com/sl4wa/loe-schedule-go-api/internal/telegram"
)

type fakeStore []store.User

func (f fakeStore) Users(context.Context) ([]store.User, error) { return f, nil }

// fakeTelegram returns the profiles it holds and rejects other chats.
type fakeTelegram map[int64]telegram.Chat

func (f fakeTelegram) GetChat(ctx context.Context, id int64) (telegram.Chat, error) {
	chat, ok := f[id]
	if !ok {
		return telegram.Chat{}, telegram.ErrRejected
	}
	return chat, nil
}

func TestReport(t *testing.T) {
	tests := []struct {
		name     string
		users    fakeStore
		profiles fakeTelegram
		want     string
		wantLog  string
	}{
		{
			name: "alignment counts characters",
			users: fakeStore{
				{ChatID: 1, StreetName: "Вул", Building: "1"},
				{ChatID: 20},
			},
			profiles: fakeTelegram{
				1:  {ID: 1, Username: "u", FirstName: "Київ"},
				20: {ID: 20, FirstName: "A"},
			},
			want: "Chat ID  Username  Name  Street  Building\n" +
				"-------  --------  ----  ------  --------\n" +
				"1        @u        Київ  Вул     1       \n" +
				"20       -         A     -       -       \n" +
				"\nTotal Users: 2\n",
		},
		{
			name:  "invisible characters and missing profiles",
			users: fakeStore{{ChatID: 100, StreetName: "Street", Building: "10"}, {ChatID: 200}, {ChatID: 300}, {ChatID: 700}},
			profiles: fakeTelegram{
				100: {ID: 100, Username: "first", FirstName: "J\u200bo\u200ch\u200dn\u200e\u200f\u2060\u00ad\ufeff\u3164", LastName: "Doe"},
				300: {ID: 300, FirstName: "Jane"},
				700: {ID: 700, Username: "@rawuser", FirstName: "\u200b", LastName: "\ufeff"},
			},
			want: "Chat ID  Username  Name      Street  Building\n" +
				"-------  --------  --------  ------  --------\n" +
				"100      @first    John Doe  Street  10      \n" +
				"300      -         Jane      -       -       \n" +
				"700      @rawuser  -         -       -       \n" +
				"\nTotal Users: 3\n",
			wantLog: "chat=200",
		},
		{name: "no users", want: "No users found.\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out, logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, nil))
			if err := Report(context.Background(), &out, tt.profiles, tt.users, log); err != nil {
				t.Fatal(err)
			}
			if out.String() != tt.want {
				t.Errorf("got:\n%s\nwant:\n%s", out.String(), tt.want)
			}
			if !strings.Contains(logs.String(), tt.wantLog) {
				t.Errorf("log %q does not mention %q", logs.String(), tt.wantLog)
			}
		})
	}
}

func TestReportStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := Report(ctx, io.Discard, fakeTelegram{}, fakeStore{{ChatID: 1}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != context.Canceled {
		t.Errorf("Report = %v, want context.Canceled", err)
	}
}
