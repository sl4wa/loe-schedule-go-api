package api

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/sl4wa/loe-schedule-go-api/internal/store/storetest"
)

func TestMain(m *testing.M) { os.Exit(storetest.Main(m, "api_test")) }

// A change from the bot must invalidate the API client's ETag.
func TestIntegration(t *testing.T) {
	st := storetest.Store(t) // skips without TEST_DATABASE_URL
	storetest.Exec(t, st, `INSERT INTO schedule_days (day, body) VALUES ($1, $2)`, "2026-02-13", groupsText)

	s := New(st, okOutages, token, slog.New(slog.DiscardHandler))
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	do := func(method, path string, headers map[string]string, body string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, strings.TrimSpace(string(data))
	}
	expect := func(resp *http.Response, body string, status int) {
		t.Helper()
		if resp.StatusCode != status {
			t.Fatalf("%s %s = %d %s, want %d", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, body, status)
		}
	}

	// Schedule: the saved day, its ETag, 304, the image; another day is 404.
	resp, body := do("GET", "/schedule/2026-02-13", nil, "")
	expect(resp, body, 200)
	if !strings.Contains(body, `"group":"1.1","outages":[{"from":"07:00","to":"10:00"}`) {
		t.Errorf("schedule = %s", body)
	}
	resp, body = do("GET", "/schedule/2026-02-13", map[string]string{"If-None-Match": resp.Header.Get("ETag")}, "")
	expect(resp, body, 304)
	resp, body = do("GET", "/schedule/2026-02-13/groups/1.1/image", nil, "")
	expect(resp, body, 200)
	if !strings.HasPrefix(body, "\x89PNG") {
		t.Errorf("image is not a PNG: %d bytes", len(body))
	}
	resp, body = do("GET", "/schedule/2026-02-14", nil, "")
	expect(resp, body, 404)

	const group = `{"group":"2.1"}`
	resp, body = do("PUT", "/subscriptions/42", nil, group)
	expect(resp, body, 201)
	if loc := resp.Header.Get("Location"); loc != "/subscriptions/42" {
		t.Errorf("Location = %q", loc)
	}
	resp, body = do("PUT", "/subscriptions/42", nil, group)
	expect(resp, body, 200)
	if got := resp.Header.Get("ETag"); got != `"1"` {
		t.Errorf("retry ETag = %q", got)
	}
	resp, body = do("PUT", "/subscriptions/42", nil, `{}`)
	expect(resp, body, 409)

	resp, body = do("GET", "/subscriptions/42", nil, "")
	expect(resp, body, 200)
	etag := resp.Header.Get("ETag")
	if etag != `"1"` || body != `{"chat_id":42,"group":"2.1"}` {
		t.Errorf("GET = %s %s", etag, body)
	}

	resp, body = do("PATCH", "/subscriptions/42", map[string]string{"If-Match": etag}, `{"group": null}`)
	expect(resp, body, 200)
	if got := resp.Header.Get("ETag"); got != `"2"` || body != `{"chat_id":42,"group":null}` {
		t.Errorf("PATCH = %s %s", got, body)
	}
	if v := storetest.Int(t, st, `SELECT version FROM subscriptions WHERE chat_id = 42`); v != 2 {
		t.Errorf("version column = %d, want 2", v)
	}

	// The bot changes the group after the client read version 2.
	if _, err := st.SetGroup(t.Context(), 42, "3.1"); err != nil {
		t.Fatal(err)
	}
	resp, body = do("PUT", "/subscriptions/42", nil, group)
	expect(resp, body, 409)
	resp, body = do("PATCH", "/subscriptions/42", map[string]string{"If-Match": `"2"`}, `{"group": "1.1"}`)
	expect(resp, body, 412)
	if u, _, err := st.User(t.Context(), 42); err != nil || u.Group != "3.1" {
		t.Errorf("the bot's change was overwritten: group %q, %v", u.Group, err)
	}
	resp, body = do("PATCH", "/subscriptions/42", nil, `{"group": "1.1"}`)
	expect(resp, body, 428)

	resp, body = do("DELETE", "/subscriptions/42", nil, "")
	expect(resp, body, 204)
	resp, body = do("GET", "/subscriptions/42", nil, "")
	expect(resp, body, 404)

	// The token guards subscriptions only.
	req, _ := http.NewRequest("GET", srv.URL+"/subscriptions/42", nil)
	if r, err := srv.Client().Do(req); err != nil || r.StatusCode != 401 {
		t.Errorf("GET without token = %v, %v", r, err)
	} else {
		r.Body.Close()
	}
}

func TestConcurrentPut(t *testing.T) {
	h := newTestServer(storetest.Store(t), okOutages).Handler()
	const clients = 8
	results := make(chan int, clients)
	for range clients {
		go func() {
			req := httptest.NewRequest("PUT", "/subscriptions/42", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Header().Get("ETag") != `"1"` {
				t.Errorf("unexpected response %d %v", w.Code, w.Header())
			}
			results <- w.Code
		}()
	}
	counts := map[int]int{}
	for range clients {
		counts[<-results]++
	}
	if counts[201] != 1 || counts[200] != clients-1 {
		t.Errorf("statuses = %v", counts)
	}
}
