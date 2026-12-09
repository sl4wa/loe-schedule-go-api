package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestChainOrder(t *testing.T) {
	var order []string
	mark := func(name string) Middleware {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, name)
				next.ServeHTTP(w, r)
			})
		}
	}
	h := chain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { order = append(order, "handler") }),
		mark("a"), mark("b"))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if got := strings.Join(order, " "); got != "a b handler" {
		t.Errorf("order = %q, want a b handler", got)
	}
}

func TestLogRequests(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		status  float64
		level   string
	}{
		{"writes nothing", func(http.ResponseWriter, *http.Request) {}, 200, "INFO"},
		{"body only", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) }, 200, "INFO"},
		{"not found", func(w http.ResponseWriter, _ *http.Request) { writeError(w, 404, "no") }, 404, "INFO"},
		{"server error", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }, 503, "ERROR"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, nil))
			logRequests(log)(tt.handler).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("DELETE", "/subscriptions/42?x=1", nil))

			var rec map[string]any
			if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
				t.Fatalf("log line %q: %v", buf.String(), err)
			}
			if rec["msg"] != "request" || rec["level"] != tt.level || rec["method"] != "DELETE" ||
				rec["path"] != "/subscriptions/42" || rec["status"] != tt.status {
				t.Errorf("log = %v", rec)
			}
			if _, ok := rec["duration"].(float64); !ok {
				t.Errorf("no duration in %v", rec)
			}
		})
	}
}

func TestRecoverPanics(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		status  int
		body    string
	}{
		{
			name:    "before writing",
			handler: func(http.ResponseWriter, *http.Request) { panic("boom") },
			status:  500, body: `{"error":"internal error"}`,
		},
		{
			// The status is on the wire already; only the log tells.
			name: "after writing",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusAccepted)
				panic("boom")
			},
			status: 202, body: ``,
		},
		{
			name:    "no panic",
			handler: func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, map[string]int{"a": 1}) },
			status:  200, body: `{"a":1}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			h := recoverPanics(slog.New(slog.NewTextHandler(&buf, nil)))(tt.handler)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
			if rec.Code != tt.status || strings.TrimSpace(rec.Body.String()) != tt.body {
				t.Errorf("got %d %q, want %d %q", rec.Code, rec.Body, tt.status, tt.body)
			}
			if panicked := tt.status != 200; panicked != strings.Contains(buf.String(), "panic=boom") {
				t.Errorf("log = %q", buf.String())
			}
		})
	}

	t.Run("abort handler", func(t *testing.T) {
		defer func() {
			if v := recover(); v != http.ErrAbortHandler {
				t.Errorf("recovered %v, want http.ErrAbortHandler re-raised", v)
			}
		}()
		h := recoverPanics(slog.New(slog.DiscardHandler))(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		}))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	})
}

func TestRequireToken(t *testing.T) {
	tests := []struct {
		name   string
		token  string
		header string
		status int
	}{
		{"valid", "s3cret", "Bearer s3cret", 200},
		{"scheme is case-insensitive", "s3cret", "bearer s3cret", 200},
		{"missing", "s3cret", "", 401},
		{"wrong token", "s3cret", "Bearer s3cre", 401},
		{"longer token", "s3cret", "Bearer s3cret2", 401},
		{"basic scheme", "s3cret", "Basic czNjcmV0", 401},
		{"no token after scheme", "s3cret", "Bearer", 401},
		{"empty token configured", "", "Bearer ", 401},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := requireToken(tt.token)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
			req := httptest.NewRequest("GET", "/subscriptions/1", nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d", rec.Code, tt.status)
			}
			if challenge := rec.Header().Get("WWW-Authenticate"); (tt.status == 401) != strings.HasPrefix(challenge, "Bearer") {
				t.Errorf("WWW-Authenticate = %q", challenge)
			}
		})
	}
}

func TestJSONMuxErrors(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /thing", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusTeapot, "from the handler")
	})
	h := jsonMuxErrors(mux)
	tests := []struct {
		method, path string
		status       int
		body         string
	}{
		{"GET", "/thing", 418, `{"error":"from the handler"}`},
		{"DELETE", "/thing", 405, `{"error":"method not allowed"}`},
		{"GET", "/other", 404, `{"error":"not found"}`},
	}
	for _, tt := range tests {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tt.method, tt.path, nil))
		if rec.Code != tt.status || strings.TrimSpace(rec.Body.String()) != tt.body ||
			rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("%s %s = %d %q (%s), want %d %s", tt.method, tt.path,
				rec.Code, rec.Body, rec.Header().Get("Content-Type"), tt.status, tt.body)
		}
	}
}
