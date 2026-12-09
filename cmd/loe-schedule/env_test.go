package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadDotEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	data := "# comment\n\nTEST_DOTENV_A=from-file\nexport TEST_DOTENV_B=\"quoted value\"\nTEST_DOTENV_C=from-file\nTEST_DOTENV_URL=https://x/api?page=1&type=a\n"
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_DOTENV_C", "from-env")
	for _, k := range []string{"TEST_DOTENV_A", "TEST_DOTENV_B", "TEST_DOTENV_URL"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}

	if err := loadDotEnv(path); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"TEST_DOTENV_A":   "from-file",
		"TEST_DOTENV_B":   "quoted value",
		"TEST_DOTENV_C":   "from-env", // the environment wins
		"TEST_DOTENV_URL": "https://x/api?page=1&type=a",
	} {
		if got := os.Getenv(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if err := loadDotEnv(filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Errorf("a missing .env: %v", err)
	}
}

func TestSeconds(t *testing.T) {
	t.Setenv("TEST_SECONDS", "")
	if d, err := seconds("TEST_SECONDS", 20); d != 20*time.Second || err != nil {
		t.Errorf("default = %v, %v", d, err)
	}
	t.Setenv("TEST_SECONDS", "0.5")
	if d, err := seconds("TEST_SECONDS", 20); d != 500*time.Millisecond || err != nil {
		t.Errorf("0.5 = %v, %v", d, err)
	}
	t.Setenv("TEST_SECONDS", "soon")
	if _, err := seconds("TEST_SECONDS", 20); err == nil {
		t.Error("accepted a word")
	}
}
