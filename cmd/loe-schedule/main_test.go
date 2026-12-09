package main

import (
	"strings"
	"testing"
)

func TestTelegramTimeouts(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "test")
	t.Setenv("TELEGRAM_SEND_TIMEOUT", "")
	for _, tc := range []struct{ poll, maxTime, invalid string }{
		{"", "", ""},
		{"1s", "1500ms", ""},
		{"500ms", "2s", "TELEGRAM_POLL_TIMEOUT"},
		{"2s", "2s", "TELEGRAM_POLL_MAX_TIME"},
		{"3s", "2s", "TELEGRAM_POLL_MAX_TIME"},
	} {
		t.Setenv("TELEGRAM_POLL_TIMEOUT", tc.poll)
		t.Setenv("TELEGRAM_POLL_MAX_TIME", tc.maxTime)
		_, err := newTelegram()
		if tc.invalid == "" && err != nil || tc.invalid != "" && (err == nil || !strings.Contains(err.Error(), tc.invalid)) {
			t.Errorf("poll %q, max %q: got %v, invalid setting %q", tc.poll, tc.maxTime, err, tc.invalid)
		}
	}
}

func TestAPIOutageTimeout(t *testing.T) {
	t.Setenv("API_TOKEN", "test")
	t.Setenv("OUTAGE_API_URL", "https://example.org")
	t.Setenv("DATABASE_URL", "")
	for _, v := range []string{"30s", "31s"} {
		t.Setenv("OUTAGE_FETCH_TIMEOUT", v)
		if err := runAPI(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "OUTAGE_FETCH_TIMEOUT") {
			t.Errorf("timeout %s: got %v", v, err)
		}
	}
}
