package main

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testDatabaseKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestDatabaseEncryptionConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, mode, key, pickleKey string
		wantError                  bool
	}{
		{name: "plain"},
		{name: "key opts in", key: testDatabaseKey},
		{name: "required with key", mode: "required", key: testDatabaseKey},
		{name: "missing", mode: "required", wantError: true},
		{name: "invalid mode", mode: "maybe", wantError: true},
		{name: "invalid length", key: "short", wantError: true},
		{name: "invalid hexadecimal", key: strings.Repeat("x", 64), wantError: true},
		{name: "shared pickle key", key: testDatabaseKey, pickleKey: testDatabaseKey, wantError: true},
		{name: "shared pickle key in other case", key: testDatabaseKey, pickleKey: strings.ToUpper(testDatabaseKey), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateDatabaseKey(tc.mode, tc.key, tc.pickleKey)
			if (err != nil) != tc.wantError {
				t.Fatalf("configuration error = %v, want error %v", err, tc.wantError)
			}
			if err != nil && tc.key != "" && strings.Contains(err.Error(), tc.key) {
				t.Fatal("configuration error disclosed key")
			}
		})
	}
}

func TestDatabaseEncryptionRejectsSQLiteWithoutCipher(t *testing.T) {
	ctx := context.Background()
	sqlite, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer sqlite.Close()
	var version string
	err = sqlite.QueryRowContext(ctx, "PRAGMA cipher_version").Scan(&version)
	if err == nil {
		t.Skip("SQLCipher is available in this build")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	dir := t.TempDir()
	db, _, err := openDatabase(ctx, Config{DataDir: dir, DBKey: testDatabaseKey})
	if !errors.Is(err, errNoSQLCipher) {
		if db != nil {
			_ = db.Close()
		}
		t.Fatalf("opening without SQLCipher = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "matrix-mcp.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("database should not have been created by plain SQLite: %v", err)
	}
}

func TestDatabaseConfigurationFailsAtStartup(t *testing.T) {
	setOAuthConfig(t)
	for _, tc := range []struct{ mode, key string }{
		{mode: "required"},
		{mode: "yes", key: testDatabaseKey},
		{key: "not-a-key"},
	} {
		t.Setenv("DATABASE_ENCRYPTION", tc.mode)
		t.Setenv("DATABASE_KEY", tc.key)
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "DATABASE_") {
			t.Errorf("loadConfig with DATABASE_ENCRYPTION=%q = %v, want a database configuration error", tc.mode, err)
		}
	}
}

func TestSQLiteFileURI(t *testing.T) {
	query := url.Values{"_txlock": {"immediate"}}
	for path, want := range map[string]string{
		"/data/matrix-mcp.db":                    "file:/data/matrix-mcp.db?_txlock=immediate",
		"C:/Users/mcp/data/matrix-mcp.db":        "file:C:/Users/mcp/data/matrix-mcp.db?_txlock=immediate",
		"/srv/with?query#fragment%25 dir/mcp.db": "file:/srv/with%3Fquery%23fragment%2525%20dir/mcp.db?_txlock=immediate",
	} {
		if got := sqliteFileURI(path, query); got != want {
			t.Errorf("sqliteFileURI(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestOpenDatabaseReportsEmptyDatabaseAsFresh(t *testing.T) {
	ctx := context.Background()
	cfg := Config{DataDir: t.TempDir()}
	open := func() bool {
		t.Helper()
		db, fresh, err := openDatabase(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return fresh
	}
	if !open() {
		t.Fatal("new database is not fresh")
	}
	// A start that failed after opening leaves an empty file behind.
	if !open() {
		t.Fatal("empty database left by an earlier start is not fresh")
	}
	db, _, err := openDatabase(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&Store{db: db}).Init(ctx); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if open() {
		t.Fatal("initialized database is fresh")
	}
}
