package main

import (
	"strings"
	"testing"
)

func setOAuthConfig(t *testing.T) {
	t.Helper()
	t.Setenv("MATRIX_HOMESERVER", "http://matrix-synapse:8008")
	t.Setenv("MATRIX_SERVER_NAME", "example.test")
	t.Setenv("PUBLIC_URL", "https://mcp.example.test")
	t.Setenv("PICKLE_KEY", "test-pickle")
	t.Setenv("DATABASE_KEY", testDatabaseKey)
	t.Setenv("DATABASE_ENCRYPTION", "")
}

func TestOAuthConfig(t *testing.T) {
	setOAuthConfig(t)
	if cfg, err := loadConfig(); err != nil || cfg.DBEncryption != "required" {
		t.Fatalf("OAuth configuration = %+v, %v", cfg, err)
	}
	for _, origin := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080"} {
		t.Run(origin, func(t *testing.T) {
			t.Setenv("PUBLIC_URL", origin)
			if _, err := loadConfig(); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, tc := range []struct{ name, value string }{
		{"PUBLIC_URL", "http://mcp.example.test"},
		{"PUBLIC_URL", "https://mcp.example.test/path"},
		{"PUBLIC_URL", "https://mcp.example.test?"},
		{"MATRIX_HOMESERVER", ""},
		{"MATRIX_HOMESERVER", "https://user:password@matrix.example.test"},
		{"MATRIX_SERVER_NAME", ""},
		{"MATRIX_SERVER_NAME", "@user:matrix.example.test"},
		{"PICKLE_KEY", ""},
		{"DATABASE_KEY", ""},
	} {
		t.Run(tc.name+"/"+tc.value, func(t *testing.T) {
			t.Setenv(tc.name, tc.value)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("configuration error = %v, want %s error", err, tc.name)
			}
		})
	}
}
