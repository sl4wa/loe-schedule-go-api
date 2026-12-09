package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestRequireEnv(t *testing.T) {
	const key = "TEST_REQUIRED"
	t.Setenv(key, "value")
	if got, err := requireEnv(key); err != nil || got != "value" {
		t.Fatalf("requireEnv = %q, %v", got, err)
	}
	t.Setenv(key, "")
	if _, err := requireEnv(key); err == nil || !strings.Contains(err.Error(), key) {
		t.Errorf("empty variable: expected error naming %s, got %v", key, err)
	}
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	if _, err := requireEnv(key); err == nil || !strings.Contains(err.Error(), key) {
		t.Errorf("unset variable: expected error naming %s, got %v", key, err)
	}
}

func TestEnvDuration(t *testing.T) {
	const key = "TEST_DURATION"
	const def = 20 * time.Second
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"", def},
		{"500ms", 500 * time.Millisecond},
		{"1m15s", 75 * time.Second},
	} {
		t.Setenv(key, tc.value)
		if got, err := envDuration(key, def); err != nil || got != tc.want {
			t.Errorf("envDuration(%q) = %v, %v, want %v", tc.value, got, err, tc.want)
		}
	}
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	if got, err := envDuration(key, def); err != nil || got != def {
		t.Errorf("unset variable: got %v, %v, want %v", got, err, def)
	}
	for _, value := range []string{"soon", "20", "0s", "-1s"} {
		t.Setenv(key, value)
		if _, err := envDuration(key, def); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("envDuration(%q): expected error naming %s, got %v", value, key, err)
		}
	}
}
