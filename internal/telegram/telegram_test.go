package telegram

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const token = "123:secret-token"

func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return New(token, Options{BaseURL: srv.URL, SendTimeout: time.Second, PollMaxTime: time.Second})
}

func TestErrorClassification(t *testing.T) {
	tests := []struct {
		name          string
		status        int
		body          string
		wantErr       bool
		wantForbidden bool
		wantRejected  bool
		wantRetry     time.Duration
	}{
		{name: "ok", status: 200, body: `{"ok":true,"result":{}}`},
		{name: "blocked", status: 403, body: `{"ok":false,"description":"Forbidden: bot was blocked by the user"}`, wantErr: true, wantForbidden: true},
		{name: "forbidden description", status: 400, body: `{"ok":false,"description":"forbidden: user is deactivated"}`, wantErr: true, wantForbidden: true},
		{name: "chat not found", status: 400, body: `{"ok":false,"description":"Bad Request: chat not found"}`, wantErr: true, wantRejected: true},
		{name: "rate limit", status: 429, body: `{"ok":false,"description":"Too Many Requests"}`, wantErr: true},
		{name: "rate limit with retry_after", status: 429, body: `{"ok":false,"description":"Too Many Requests: retry after 7","parameters":{"retry_after":7}}`, wantErr: true, wantRetry: 7 * time.Second},
		{name: "ok false", status: 200, body: `{"ok":false}`, wantErr: true},
		{name: "not json", status: 502, body: `<html>`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				io.WriteString(w, tt.body)
			})
			err := c.SendMessage(context.Background(), 42, "hi", false)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got := errors.Is(err, ErrForbidden); got != tt.wantForbidden {
				t.Errorf("errors.Is(err, ErrForbidden) = %v", got)
			}
			if got := errors.Is(err, ErrRejected); got != tt.wantRejected {
				t.Errorf("errors.Is(err, ErrRejected) = %v", got)
			}
			var apiErr *APIError
			if tt.wantErr && (!errors.As(err, &apiErr) || apiErr.Status != tt.status || apiErr.RetryAfter != tt.wantRetry) {
				t.Errorf("err = %#v, want an *APIError with status %d, retry after %v", err, tt.status, tt.wantRetry)
			}
		})
	}
}

func TestSendMessageForm(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot"+token+"/sendMessage" || r.Method != http.MethodPost {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		r.ParseForm()
		if r.Form.Get("chat_id") != "-100" || r.Form.Get("text") != "a & b" ||
			r.Form.Get("parse_mode") != "HTML" || r.Form.Get("disable_web_page_preview") != "true" {
			t.Errorf("form = %v", r.Form)
		}
		io.WriteString(w, `{"ok":true,"result":{}}`)
	})
	if err := c.SendMessage(context.Background(), -100, "a & b", true); err != nil {
		t.Fatal(err)
	}
}

func TestSendPhotoUploadsThenReusesFileID(t *testing.T) {
	var uploads, reuses int
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		if r.FormValue("caption") != "<b>cap</b>" || r.FormValue("show_caption_above_media") != "true" {
			t.Errorf("form = %v", r.MultipartForm.Value)
		}
		if f, hdr, err := r.FormFile("photo"); err == nil {
			data, _ := io.ReadAll(f)
			if hdr.Filename != "2026-02-13.png" || string(data) != "PNG" {
				t.Errorf("upload %s = %q", hdr.Filename, data)
			}
			uploads++
		} else if r.FormValue("photo") == "fid" {
			reuses++
		}
		io.WriteString(w, `{"ok":true,"result":{"photo":[{"file_id":"thumb"},{"file_id":"fid"}]}}`)
	})
	id, err := c.SendPhoto(context.Background(), 1, Photo{Name: "2026-02-13.png", Data: []byte("PNG")}, "<b>cap</b>")
	if err != nil || id != "fid" {
		t.Fatalf("upload = %q, %v", id, err)
	}
	if _, err := c.SendPhoto(context.Background(), 2, Photo{FileID: id}, "<b>cap</b>"); err != nil {
		t.Fatal(err)
	}
	if uploads != 1 || reuses != 1 {
		t.Errorf("uploads %d, reuses %d", uploads, reuses)
	}
}

func TestGetUpdates(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") != "50" || r.URL.Query().Get("timeout") != "60" {
			t.Errorf("query = %v", r.URL.Query())
		}
		io.WriteString(w, `{"ok":true,"result":[
			{"update_id":50,"message":{"chat":{"id":42},"text":"/start"}},
			{"update_id":51,"edited_message":{"chat":{"id":42},"text":"x"}}]}`)
	})
	updates, err := c.GetUpdates(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(updates) != 2 || *updates[0].Message.Text != "/start" || updates[0].Message.Chat.ID != 42 ||
		updates[1].Message != nil {
		t.Errorf("updates = %+v", updates)
	}
}

func TestTokenStaysOutOfErrors(t *testing.T) {
	c := New(token, Options{BaseURL: "http://127.0.0.1:1", SendTimeout: time.Second})
	err := c.SendMessage(context.Background(), 1, "x", false)
	if err == nil {
		t.Fatal("expected a connection error")
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Errorf("token leaked: %v", err)
	}
}

func TestContextCancelsCall(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.SendMessage(ctx, 1, "x", false); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}
