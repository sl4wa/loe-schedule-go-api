package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sl4wa/loe-schedule-go-api/internal/outages"
	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
	"github.com/sl4wa/loe-schedule-go-api/internal/store"
)

const token = "secret-token"

var (
	today    = schedule.Date{Year: 2026, Month: time.February, Day: 13}
	tomorrow = today.AddDays(1)

	groupsText = "Графік погодинних відключень на 13.02.2026\n\n" +
		"Інформація станом на 09:30 13.02.2026\n\n" +
		"Група 1.1. Електроенергії немає з 07:00 до 10:00, з 22:00 до 24:00.\n" +
		"Група 2.1. Електроенергія є."
	announcement = "Графік погодинних відключень на 14.02.2026\n\n" +
		"Інформація станом на 19:05 13.02.2026\n\n" +
		"Увага: графік уточнюється."
)

// fakeStore keeps days and subscriptions in maps, with the same version
// rules as the PostgreSQL store: a new row is at version 1, every change
// raises it, UpdateGroup changes only the version it is given.
type fakeStore struct {
	mu    sync.Mutex
	days  map[schedule.Date]string
	users map[int64]store.User
	keys  map[string]store.IdempotencyRecord
	err   error // when set, every call fails with it
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		days: map[schedule.Date]string{today: groupsText, tomorrow: announcement},
		users: map[int64]store.User{
			42: {ChatID: 42, Group: "2.1", Version: 3},
			43: {ChatID: 43, StreetName: "Шевченка", Building: "1", Version: 1},
		},
		keys: map[string]store.IdempotencyRecord{},
	}
}

func (f *fakeStore) ScheduleDay(_ context.Context, day schedule.Date) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, ok := f.days[day]
	return body, ok, f.err
}

func (f *fakeStore) User(_ context.Context, chatID int64) (store.User, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[chatID]
	return u, ok, f.err
}

func (f *fakeStore) Subscribe(_ context.Context, chatID int64, group string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return false, f.err
	}
	if _, ok := f.users[chatID]; ok {
		return false, nil
	}
	f.users[chatID] = store.User{ChatID: chatID, Group: group, Version: 1}
	return true, nil
}

func (f *fakeStore) UpdateGroup(_ context.Context, chatID int64, version int, group string) (store.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return store.User{}, f.err
	}
	u, ok := f.users[chatID]
	if !ok || u.Version != version {
		return store.User{}, store.ErrConflict
	}
	u.Group, u.Version = group, u.Version+1
	f.users[chatID] = u
	return u, nil
}

func (f *fakeStore) Remove(_ context.Context, chatID int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return false, f.err
	}
	_, ok := f.users[chatID]
	delete(f.users, chatID)
	return ok, nil
}

func (f *fakeStore) ClaimKey(_ context.Context, key string, hash []byte) (store.IdempotencyRecord, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return store.IdempotencyRecord{}, false, f.err
	}
	if rec, ok := f.keys[key]; ok {
		return rec, false, nil
	}
	f.keys[key] = store.IdempotencyRecord{RequestHash: hash}
	return store.IdempotencyRecord{}, true, nil
}

func (f *fakeStore) SaveResponse(_ context.Context, key string, r store.SavedResponse) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	rec := f.keys[key]
	rec.Response = &r
	f.keys[key] = rec
	return nil
}

func (f *fakeStore) ReleaseKey(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if rec, ok := f.keys[key]; ok && rec.Response == nil {
		delete(f.keys, key)
	}
	return nil
}

var sampleOutages = []outages.Outage{{
	Start: "2026-02-13T08:00:00+00:00", End: "2026-02-13T16:00:00+00:00", City: "Львів",
	StreetID: "1234", Street: "Шевченка", Buildings: []string{"1", "3"}, Comment: "ремонт",
}}

func okOutages(context.Context) ([]outages.Outage, error) { return sampleOutages, nil }

func newTestServer(st Store, out OutagesFunc) *Server {
	s := New(st, out, token, slog.New(slog.DiscardHandler))
	s.Now = func() time.Time { return time.Date(2026, time.February, 13, 10, 0, 0, 0, kyiv) }
	return s
}

type routeTest struct {
	name    string
	method  string
	path    string
	auth    string // the Authorization header; "-" for none, "" for the right token
	headers map[string]string
	body    string
	store   func(*fakeStore) // changes the fake before the request
	outages OutagesFunc

	status      int
	wantBody    string            // the whole body, trimmed; "" checks only the error shape
	wantHeaders map[string]string // "" checks the header is absent
}

func runRouteTests(t *testing.T, tests []routeTest) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newFakeStore()
			if tt.store != nil {
				tt.store(st)
			}
			out := tt.outages
			if out == nil {
				out = okOutages
			}
			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			switch tt.auth {
			case "":
				req.Header.Set("Authorization", "Bearer "+token)
			case "-":
			default:
				req.Header.Set("Authorization", tt.auth)
			}
			for k, v := range tt.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			newTestServer(st, out).Handler().ServeHTTP(rec, req)

			body := strings.TrimSpace(rec.Body.String())
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tt.status, body)
			}
			switch {
			case tt.wantBody != "":
				if body != tt.wantBody {
					t.Errorf("body:\n got %s\nwant %s", body, tt.wantBody)
				}
			case tt.status >= 400:
				if !strings.HasPrefix(body, `{"error":"`) || rec.Header().Get("Content-Type") != "application/json" {
					t.Errorf("error body = %s (%s), want the JSON error", body, rec.Header().Get("Content-Type"))
				}
			}
			for k, want := range tt.wantHeaders {
				if got := rec.Header().Get(k); got != want {
					t.Errorf("%s = %q, want %q", k, got, want)
				}
			}
		})
	}
}

func TestSchedule(t *testing.T) {
	etag := contentETag(groupsText)
	failing := func(f *fakeStore) { f.err = errors.New("database is down") }
	runRouteTests(t, []routeTest{
		{
			name: "groups", method: "GET", path: "/schedule/2026-02-13", status: 200,
			wantBody: `{"date":"2026-02-13","updated":"2026-02-13T09:30:00+02:00","groups":[` +
				`{"group":"1.1","outages":[{"from":"07:00","to":"10:00"},{"from":"22:00","to":"24:00"}]},` +
				`{"group":"2.1","outages":[]}]}`,
			wantHeaders: map[string]string{"ETag": etag, "Content-Type": "application/json", "Cache-Control": "no-cache"},
		},
		{
			name: "announcement as text", method: "GET", path: "/schedule/2026-02-14", status: 200,
			wantBody: `{"date":"2026-02-14","updated":"2026-02-13T19:05:00+02:00",` +
				`"text":"Графік погодинних відключень на 14.02.2026\n\nІнформація станом на 19:05 13.02.2026\n\nУвага: графік уточнюється.","groups":[]}`,
		},
		{name: "day not kept", method: "GET", path: "/schedule/2026-02-15", status: 404},
		{name: "provider date format", method: "GET", path: "/schedule/13.02.2026", status: 400},
		{name: "no such day", method: "GET", path: "/schedule/2026-02-30", status: 400},
		{name: "date with time", method: "GET", path: "/schedule/2026-02-13T09:30", status: 400},
		{
			name: "if-none-match", method: "GET", path: "/schedule/2026-02-13",
			headers: map[string]string{"If-None-Match": etag}, status: 304,
			wantHeaders: map[string]string{"ETag": etag},
		},
		{
			name: "if-none-match weak in a list", method: "GET", path: "/schedule/2026-02-13",
			headers: map[string]string{"If-None-Match": `"other", W/` + etag}, status: 304,
		},
		{
			name: "if-none-match stale", method: "GET", path: "/schedule/2026-02-13",
			headers: map[string]string{"If-None-Match": `"other"`}, status: 200,
		},
		{name: "store fails", method: "GET", path: "/schedule/2026-02-13", store: failing, status: 500,
			wantBody: `{"error":"internal error"}`},
		{name: "public", method: "GET", path: "/schedule/2026-02-13", auth: "-", status: 200},
		{
			name: "method from the mux", method: "POST", path: "/schedule/2026-02-13", status: 405,
			wantBody: `{"error":"method not allowed"}`, wantHeaders: map[string]string{"Allow": "GET, HEAD"},
		},
		{name: "unknown path", method: "GET", path: "/schedules", status: 404, wantBody: `{"error":"not found"}`},
	})
}

func TestGroupImage(t *testing.T) {
	runRouteTests(t, []routeTest{
		{name: "invalid group", method: "GET", path: "/schedule/2026-02-13/groups/x/image", status: 400},
		{name: "invalid date", method: "GET", path: "/schedule/today/groups/1.1/image", status: 400},
		{name: "group not in schedule", method: "GET", path: "/schedule/2026-02-13/groups/9.9/image", status: 404},
		{name: "schedule without groups", method: "GET", path: "/schedule/2026-02-14/groups/1.1/image", status: 404},
		{name: "day not kept", method: "GET", path: "/schedule/2026-02-15/groups/1.1/image", status: 404},
		{name: "png suffix is not a route", method: "GET", path: "/schedule/2026-02-13/groups/1.1.png", status: 404},
	})

	rec := httptest.NewRecorder()
	newTestServer(newFakeStore(), okOutages).Handler().
		ServeHTTP(rec, httptest.NewRequest("GET", "/schedule/2026-02-13/groups/1.1/image", nil))
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" ||
		!strings.HasPrefix(rec.Body.String(), "\x89PNG\r\n") {
		t.Errorf("image: %d %s, %d bytes", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}
}

// The image's ETag changes with the group and with today, which sets the
// heading; a matching If-None-Match skips the rendering.
func TestGroupImageETag(t *testing.T) {
	get := func(s *Server, path, ifNoneMatch string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	const path = "/schedule/2026-02-13/groups/1.1/image"
	srv := newTestServer(newFakeStore(), okOutages)
	etag := get(srv, path, "").Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag")
	}
	if rec := get(srv, path, etag); rec.Code != 304 || rec.Body.Len() != 0 {
		t.Errorf("same image: %d, %d bytes; want 304 without a body", rec.Code, rec.Body.Len())
	}
	if rec := get(srv, "/schedule/2026-02-13/groups/2.1/image", etag); rec.Code != 200 {
		t.Errorf("another group with the first ETag: %d, want 200", rec.Code)
	}
	srv.Now = func() time.Time { return time.Date(2026, time.February, 14, 0, 30, 0, 0, kyiv) }
	if rec := get(srv, path, etag); rec.Code != 200 || rec.Header().Get("ETag") == etag {
		t.Errorf("next day: %d, ETag %s; want 200 with a new ETag", rec.Code, rec.Header().Get("ETag"))
	}
}

func TestOutages(t *testing.T) {
	runRouteTests(t, []routeTest{
		{
			name: "list", method: "GET", path: "/outages", auth: "-", status: 200,
			wantBody: `{"outages":[{"start":"2026-02-13T08:00:00+00:00","end":"2026-02-13T16:00:00+00:00",` +
				`"city":"Львів","street_id":"1234","street":"Шевченка","buildings":["1","3"],"comment":"ремонт"}]}`,
		},
		{
			name: "empty", method: "GET", path: "/outages", status: 200, wantBody: `{"outages":[]}`,
			outages: func(context.Context) ([]outages.Outage, error) { return nil, nil },
		},
		{
			name: "provider fails", method: "GET", path: "/outages", status: 502,
			outages: func(context.Context) ([]outages.Outage, error) { return nil, outages.ErrStatus },
		},
	})
}

func TestCreateSubscription(t *testing.T) {
	failing := func(f *fakeStore) { f.err = errors.New("database is down") }
	runRouteTests(t, []routeTest{
		{
			name: "with group", method: "POST", path: "/subscriptions", body: `{"chat_id": 50, "group": "1.1"}`,
			status: 201, wantBody: `{"chat_id":50,"group":"1.1"}`,
			wantHeaders: map[string]string{"Location": "/subscriptions/50", "ETag": `"1"`},
		},
		{
			name: "every group", method: "POST", path: "/subscriptions", body: `{"chat_id": -100}`,
			headers: map[string]string{"Content-Type": "application/json; charset=utf-8"},
			status:  201, wantBody: `{"chat_id":-100,"group":null}`,
		},
		{
			name: "null group", method: "POST", path: "/subscriptions", body: `{"chat_id": 50, "group": null}`,
			status: 201, wantBody: `{"chat_id":50,"group":null}`,
		},
		{
			name: "already subscribed", method: "POST", path: "/subscriptions", body: `{"chat_id": 42, "group": "1.1"}`,
			status: 409, wantBody: `{"error":"chat 42 is already subscribed"}`,
			wantHeaders: map[string]string{"Location": "/subscriptions/42"},
		},
		// 400: the body is not the JSON object the route takes.
		{name: "empty body", method: "POST", path: "/subscriptions", body: ``, status: 400},
		{name: "syntax error", method: "POST", path: "/subscriptions", body: `{"chat_id": 50,}`, status: 400},
		{name: "truncated", method: "POST", path: "/subscriptions", body: `{"chat_id": 50`, status: 400},
		{name: "unknown field", method: "POST", path: "/subscriptions", body: `{"chat_id": 50, "grop": "1.1"}`, status: 400,
			wantBody: `{"error":"unknown field \"grop\""}`},
		{name: "wrong type", method: "POST", path: "/subscriptions", body: `{"chat_id": "50"}`, status: 400,
			wantBody: `{"error":"field \"chat_id\" must be int64"}`},
		{name: "not an object", method: "POST", path: "/subscriptions", body: `[50]`, status: 400},
		{name: "two objects", method: "POST", path: "/subscriptions", body: `{"chat_id": 50} {"chat_id": 51}`, status: 400},
		{name: "too large", method: "POST", path: "/subscriptions", body: `{"chat_id": 50, "group": "` + strings.Repeat("1", 5000) + `"}`, status: 413},
		{name: "not json", method: "POST", path: "/subscriptions", body: `{"chat_id": 50}`,
			headers: map[string]string{"Content-Type": "text/plain"}, status: 415},
		// 422: well-formed JSON with values that are not valid.
		{name: "chat_id missing", method: "POST", path: "/subscriptions", body: `{"group": "1.1"}`, status: 422},
		{name: "chat_id zero", method: "POST", path: "/subscriptions", body: `{"chat_id": 0}`, status: 422},
		{name: "invalid group", method: "POST", path: "/subscriptions", body: `{"chat_id": 50, "group": "abc"}`, status: 422},
		{name: "empty group", method: "POST", path: "/subscriptions", body: `{"chat_id": 50, "group": ""}`, status: 422},
		{name: "store fails", method: "POST", path: "/subscriptions", body: `{"chat_id": 50}`, store: failing, status: 500},
		{name: "no token", method: "POST", path: "/subscriptions", body: `{"chat_id": 50}`, auth: "-", status: 401},
	})
}

func TestGetSubscription(t *testing.T) {
	runRouteTests(t, []routeTest{
		{
			name: "with group", method: "GET", path: "/subscriptions/42", status: 200,
			wantBody: `{"chat_id":42,"group":"2.1"}`, wantHeaders: map[string]string{"ETag": `"3"`},
		},
		{
			name: "every group with address", method: "GET", path: "/subscriptions/43", status: 200,
			wantBody: `{"chat_id":43,"group":null,"street_name":"Шевченка","building":"1"}`,
		},
		{
			name: "not modified", method: "GET", path: "/subscriptions/42",
			headers: map[string]string{"If-None-Match": `"3"`}, status: 304,
		},
		{name: "not subscribed", method: "GET", path: "/subscriptions/99", status: 404},
		{name: "invalid chat_id", method: "GET", path: "/subscriptions/abc", status: 400},
		{name: "zero chat_id", method: "GET", path: "/subscriptions/0", status: 400},
		{name: "no token", method: "GET", path: "/subscriptions/42", auth: "-", status: 401},
		{
			name: "put is not a route", method: "PUT", path: "/subscriptions/42", status: 405,
			wantHeaders: map[string]string{"Allow": "DELETE, GET, HEAD, PATCH"},
		},
	})
}

func TestPatchSubscription(t *testing.T) {
	ifMatch := func(v string) map[string]string { return map[string]string{"If-Match": v} }
	runRouteTests(t, []routeTest{
		{
			name: "set group", method: "PATCH", path: "/subscriptions/42", headers: ifMatch(`"3"`),
			body: `{"group": "1.1"}`, status: 200,
			wantBody: `{"chat_id":42,"group":"1.1"}`, wantHeaders: map[string]string{"ETag": `"4"`},
		},
		{
			name: "every group", method: "PATCH", path: "/subscriptions/42", headers: ifMatch(`"3"`),
			body: `{"group": null}`, status: 200,
			wantBody: `{"chat_id":42,"group":null}`, wantHeaders: map[string]string{"ETag": `"4"`},
		},
		{name: "without if-match", method: "PATCH", path: "/subscriptions/42", body: `{"group": "1.1"}`, status: 428},
		{name: "if-match star", method: "PATCH", path: "/subscriptions/42", headers: ifMatch(`*`), body: `{"group": "1.1"}`, status: 428},
		{name: "stale version", method: "PATCH", path: "/subscriptions/42", headers: ifMatch(`"2"`), body: `{"group": "1.1"}`, status: 412},
		{name: "weak etag", method: "PATCH", path: "/subscriptions/42", headers: ifMatch(`W/"3"`), body: `{"group": "1.1"}`, status: 412},
		{name: "not an etag", method: "PATCH", path: "/subscriptions/42", headers: ifMatch(`3`), body: `{"group": "1.1"}`, status: 412},
		{name: "not subscribed", method: "PATCH", path: "/subscriptions/99", headers: ifMatch(`"1"`), body: `{"group": "1.1"}`, status: 404},
		{name: "group missing", method: "PATCH", path: "/subscriptions/42", headers: ifMatch(`"3"`), body: `{}`, status: 422},
		{name: "invalid group", method: "PATCH", path: "/subscriptions/42", headers: ifMatch(`"3"`), body: `{"group": "2"}`, status: 422},
		{name: "chat_id in body", method: "PATCH", path: "/subscriptions/42", headers: ifMatch(`"3"`), body: `{"chat_id": 1, "group": "1.1"}`, status: 400},
		{name: "no token", method: "PATCH", path: "/subscriptions/42", headers: ifMatch(`"3"`), body: `{"group": "1.1"}`, auth: "-", status: 401},
	})
}

func TestDeleteSubscription(t *testing.T) {
	runRouteTests(t, []routeTest{
		{name: "subscribed", method: "DELETE", path: "/subscriptions/42", status: 204},
		{name: "not subscribed", method: "DELETE", path: "/subscriptions/99", status: 404},
		{name: "invalid chat_id", method: "DELETE", path: "/subscriptions/1.5", status: 400},
		{name: "no token", method: "DELETE", path: "/subscriptions/42", auth: "-", status: 401},
	})
}

// A sequence on one server: the version moves with each change, and the old
// ETag stops working.
func TestSubscriptionLifecycle(t *testing.T) {
	st := newFakeStore()
	h := newTestServer(st, okOutages).Handler()
	do := func(method, path, ifMatch, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	steps := []struct {
		method, path, ifMatch, body string
		status                      int
		etag                        string
	}{
		{"POST", "/subscriptions", "", `{"chat_id": 7}`, 201, `"1"`},
		{"PATCH", "/subscriptions/7", `"1"`, `{"group": "3.2"}`, 200, `"2"`},
		{"PATCH", "/subscriptions/7", `"1"`, `{"group": "1.1"}`, 412, ""}, // the same request again
		{"GET", "/subscriptions/7", "", "", 200, `"2"`},
		{"DELETE", "/subscriptions/7", "", "", 204, ""},
		{"DELETE", "/subscriptions/7", "", "", 404, ""}, // same state, other status
		{"PATCH", "/subscriptions/7", `"2"`, `{"group": "1.1"}`, 404, ""},
	}
	for i, s := range steps {
		rec := do(s.method, s.path, s.ifMatch, s.body)
		if rec.Code != s.status || rec.Header().Get("ETag") != s.etag {
			t.Fatalf("step %d %s %s: %d ETag %q, want %d %q; %s", i+1, s.method, s.path,
				rec.Code, rec.Header().Get("ETag"), s.status, s.etag, rec.Body)
		}
	}
	if got := st.users[7]; got != (store.User{}) {
		t.Errorf("chat 7 is still subscribed: %+v", got)
	}
}

func TestETagHelpers(t *testing.T) {
	for header, want := range map[string]bool{
		`"a"`: true, `W/"a"`: true, `"b", "a"`: true, ` "b" ,W/"a" `: true, `*`: true,
		``: false, `"b"`: false, `a`: false, `"A"`: false,
	} {
		if got := noneMatch(header, `"a"`); got != want {
			t.Errorf("noneMatch(%q) = %v, want %v", header, got, want)
		}
	}
	type result struct {
		version int
		present bool
	}
	for header, want := range map[string]result{
		`"3"`: {3, true}, ` "12" `: {12, true}, ``: {0, false}, `*`: {0, false},
		`3`: {0, true}, `W/"3"`: {0, true}, `"0"`: {0, true}, `"-1"`: {0, true}, `"a"`: {0, true}, `"`: {0, true},
	} {
		v, p := ifMatchVersion(header)
		if (result{v, p}) != want {
			t.Errorf("ifMatchVersion(%q) = %v, %v; want %+v", header, v, p, want)
		}
	}
	if contentETag("x") != contentETag("x") || contentETag("x") == contentETag("y") {
		t.Error("contentETag is not a function of the content")
	}
}

// The handlers pass the request's context to the store, so a client that
// goes away cancels its query.
func TestContextReachesStore(t *testing.T) {
	var got context.Context
	st := &ctxStore{fakeStore: newFakeStore(), seen: &got}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "GET", "/schedule/2026-02-13", nil)
	newTestServer(st, okOutages).Handler().ServeHTTP(httptest.NewRecorder(), req)
	cancel()
	if got == nil || got.Err() == nil {
		t.Error("the store did not get the request's context")
	}
}

type ctxStore struct {
	*fakeStore
	seen *context.Context
}

func (s *ctxStore) ScheduleDay(ctx context.Context, day schedule.Date) (string, bool, error) {
	*s.seen = ctx
	return s.fakeStore.ScheduleDay(ctx, day)
}

func TestIdempotencyKey(t *testing.T) {
	const body = `{"chat_id": 50, "group": "1.1"}`
	hash := sha256.Sum256([]byte(body))
	withKey := map[string]string{"Idempotency-Key": "k1"}
	saved := func(f *fakeStore) {
		f.keys["k1"] = store.IdempotencyRecord{RequestHash: hash[:], Response: &store.SavedResponse{
			Status: 201, Location: "/subscriptions/50", ETag: `"1"`, Body: []byte(`{"chat_id":50,"group":"1.1"}` + "\n"),
		}}
	}
	running := func(f *fakeStore) { f.keys["k1"] = store.IdempotencyRecord{RequestHash: hash[:]} }
	runRouteTests(t, []routeTest{
		{
			name: "new key", method: "POST", path: "/subscriptions", headers: withKey, body: body,
			status: 201, wantBody: `{"chat_id":50,"group":"1.1"}`,
			wantHeaders: map[string]string{"Idempotent-Replayed": "", "ETag": `"1"`},
		},
		{
			name: "replay", method: "POST", path: "/subscriptions", headers: withKey, body: body, store: saved,
			status: 201, wantBody: `{"chat_id":50,"group":"1.1"}`,
			wantHeaders: map[string]string{
				"Idempotent-Replayed": "true", "Location": "/subscriptions/50", "ETag": `"1"`,
				"Content-Type": "application/json",
			},
		},
		{
			name: "other body", method: "POST", path: "/subscriptions", headers: withKey, body: `{"chat_id": 51}`,
			store: saved, status: 422,
		},
		{name: "still running", method: "POST", path: "/subscriptions", headers: withKey, body: body, store: running, status: 409},
		{
			name: "key too long", method: "POST", path: "/subscriptions", body: body,
			headers: map[string]string{"Idempotency-Key": strings.Repeat("k", 256)}, status: 400,
		},
		{
			name: "longest key", method: "POST", path: "/subscriptions", body: body,
			headers: map[string]string{"Idempotency-Key": strings.Repeat("k", 255)}, status: 201,
		},
		{name: "no token", method: "POST", path: "/subscriptions", headers: withKey, body: body, auth: "-", status: 401},
		{
			name: "store fails", method: "POST", path: "/subscriptions", headers: withKey, body: body,
			store: func(f *fakeStore) { f.err = errors.New("database is down") }, status: 500,
		},
	})
}

// Retries on one server: a saved answer is replayed without subscribing
// again, a 4xx is saved too, and a 5xx releases the key.
func TestIdempotentRetries(t *testing.T) {
	st := &flakyStore{fakeStore: newFakeStore(), fails: 1}
	h := newTestServer(st, okOutages).Handler()
	post := func(key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/subscriptions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	steps := []struct {
		key, body string
		status    int
		replayed  bool
	}{
		{"a", `{"chat_id": 60}`, 500, false}, // Subscribe fails once
		{"a", `{"chat_id": 60}`, 201, false}, // released: runs again
		{"a", `{"chat_id": 60}`, 201, true},
		{"b", `{"chat_id": 60}`, 409, false}, // a new key runs: already subscribed
		{"b", `{"chat_id": 60}`, 409, true},
		{"c", `{"chat_id": 0}`, 422, false},
		{"c", `{"chat_id": 0}`, 422, true},
	}
	for i, s := range steps {
		rec := post(s.key, s.body)
		replayed := rec.Header().Get("Idempotent-Replayed") == "true"
		if rec.Code != s.status || replayed != s.replayed {
			t.Fatalf("step %d key %s: %d replayed %v, want %d %v; %s",
				i+1, s.key, rec.Code, replayed, s.status, s.replayed, rec.Body)
		}
	}
	if st.subscribes != 3 {
		t.Errorf("Subscribe called %d times, want 3: replays must not run the request", st.subscribes)
	}
}

// flakyStore fails the first fails calls to Subscribe and counts them all.
type flakyStore struct {
	*fakeStore
	fails      int
	subscribes int
}

func (s *flakyStore) Subscribe(ctx context.Context, chatID int64, group string) (bool, error) {
	s.subscribes++
	if s.fails > 0 {
		s.fails--
		return false, errors.New("database is down")
	}
	return s.fakeStore.Subscribe(ctx, chatID, group)
}
