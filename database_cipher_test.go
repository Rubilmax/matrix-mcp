//go:build sqlcipher

package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

func TestEncryptedDatabase(t *testing.T) {
	ctx := context.Background()
	cfg := Config{DataDir: t.TempDir(), DBEncryption: "required", DBKey: testDatabaseKey}
	db, fresh, err := openDatabase(ctx, cfg)
	if err != nil || !fresh {
		t.Fatalf("new encrypted database: fresh=%v err=%v", fresh, err)
	}
	defer db.Close()
	store := &Store{db: db}
	if err := store.Init(ctx); err != nil {
		t.Fatal(err)
	}

	const marker = "matrixprivatefixturemarker"
	index := func(event, body string) {
		t.Helper()
		err := store.Index(ctx, &Message{EventID: event, RoomID: "!one:example.test",
			Sender: "@alex:example.test", SenderName: "Łukasz", TS: 42, Kind: "text", Body: body})
		if err != nil {
			t.Fatal(err)
		}
	}
	index("$first", "Zażółć "+marker)
	store.SaveActivity(ctx, "!one:example.test", &activity{TS: 42, Preview: marker})
	if _, err := db.Exec(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetKV(ctx, "test_device", "DEVICE-"+marker); err != nil {
		t.Fatal(err)
	}
	index("$second", marker+" napisany w WAL")

	// Force another connection while the first remains checked out.
	first, err := db.RawDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	var value string
	if err := db.RawDB.QueryRowContext(ctx, "SELECT value FROM mcp_kv WHERE key = 'test_device'").Scan(&value); err != nil || value != "DEVICE-"+marker {
		t.Fatalf("second connection returned %q, %v", value, err)
	}

	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(filepath.Join(cfg.DataDir, "matrix-mcp.db"+suffix))
		if err != nil {
			t.Fatal(err)
		}
		// WAL files have their own header, so the marker check is what shows
		// that WAL frames are encrypted.
		if len(data) == 0 || bytes.Contains(data, []byte(marker)) {
			t.Fatalf("matrix-mcp.db%s is empty or contains plaintext", suffix)
		}
		if suffix == "" && bytes.HasPrefix(data, []byte("SQLite format 3\x00")) {
			t.Fatal("matrix-mcp.db has a plaintext SQLite header")
		}
	}
	_ = first.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, fresh, err = openDatabase(ctx, cfg)
	if err != nil || fresh {
		t.Fatalf("reopening encrypted database: fresh=%v err=%v", fresh, err)
	}
	defer db.Close()
	store = &Store{db: db}
	hits, err := store.Search(ctx, SearchQuery{Text: "zazolc lukasz", Limit: 5})
	if err != nil || len(hits) != 1 || hits[0].EventID != "$first" || !strings.Contains(hits[0].Body, marker) {
		t.Fatalf("encrypted FTS after reopening: hits=%+v err=%v", hits, err)
	}
	hits, err = store.Search(ctx, SearchQuery{Text: marker, Limit: 5})
	if err != nil || len(hits) != 2 {
		t.Fatalf("search for entries written before and after the checkpoint: hits=%+v err=%v", hits, err)
	}
	rooms, err := store.LoadActivity(ctx)
	if got := rooms["!one:example.test"]; err != nil || got == nil || got.Preview != marker {
		t.Fatalf("activity after reopening: %+v, %v", got, err)
	}
	_ = db.Close()

	cfg.DBKey = strings.Repeat("f", 64)
	assertDatabaseOpenFails(t, cfg, "check DATABASE_KEY")
	cfg.DBKey = ""
	assertDatabaseOpenFails(t, cfg, "DATABASE_KEY is required")
	cfg.DBEncryption = ""
	assertDatabaseOpenFails(t, cfg, "")
}

func TestEncryptedDatabaseRejectsPlaintext(t *testing.T) {
	ctx := context.Background()
	cfg := Config{DataDir: t.TempDir()}
	db, _, err := openDatabase(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	store := &Store{db: db}
	if err := store.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.SetKV(ctx, "test_marker", "plaintext-kept"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	cfg.DBKey = testDatabaseKey
	assertDatabaseOpenFails(t, cfg, "migrate a plaintext database first")
	cfg.DBKey = ""
	db, _, err = openDatabase(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got, err := (&Store{db: db}).GetKV(ctx, "test_marker"); err != nil || got != "plaintext-kept" {
		t.Fatalf("plaintext database after rejected encrypted open: %q, %v", got, err)
	}
}

// TestEncryptedDatabasePinsCompatibility changes SQLCipher's process-wide
// defaults to the version 3 format and checks that matrix-mcp still creates
// and reads version 4 databases.
func TestEncryptedDatabasePinsCompatibility(t *testing.T) {
	ctx := context.Background()
	setDefault := func(version int) {
		t.Helper()
		raw, err := sql.Open("sqlite3", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		if _, err := raw.ExecContext(ctx, fmt.Sprintf("PRAGMA cipher_default_compatibility = %d", version)); err != nil {
			t.Fatal(err)
		}
		pageSize, hmac := "4096", "HMAC_SHA512"
		if version == 3 {
			pageSize, hmac = "1024", "HMAC_SHA1"
		}
		if err := checkSQLCipherDefaults(ctx, raw, pageSize, hmac); err != nil {
			t.Fatalf("setting compatibility %d: %v", version, err)
		}
	}
	t.Cleanup(func() { setDefault(4) })
	cfg := Config{DataDir: t.TempDir(), DBKey: testDatabaseKey}

	setDefault(3)
	db, _, err := openDatabase(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&Store{db: db}).Init(ctx); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	setDefault(4)
	path, err := filepath.Abs(filepath.Join(cfg.DataDir, "matrix-mcp.db"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite3", sqliteFileURI(path, url.Values{"key": {"x'" + testDatabaseKey + "'"}}))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var count int
	if err := raw.QueryRowContext(ctx, "SELECT count(*) FROM mcp_kv").Scan(&count); err != nil {
		t.Fatalf("database created under version 3 defaults is not a SQLCipher 4 database: %v", err)
	}
	_ = raw.Close()

	setDefault(3)
	db, _, err = openDatabase(ctx, cfg)
	if err != nil {
		t.Fatalf("reopening under version 3 defaults: %v", err)
	}
	_ = db.Close()
}

func TestNewAppWithEncryptedDatabase(t *testing.T) {
	const user, device = "@bot:example.test", "MCPDEVICE"
	server, _ := newFakeHomeserver(t, user, device)
	cfg := Config{
		Homeserver: server.URL, ServerName: "example.test", PickleKey: "test-pickle",
		DBEncryption: "required", DBKey: testDatabaseKey,
		DataDir: filepath.Join(t.TempDir(), "with?query#fragment%25"),
	}
	session := testMatrixSession(user, device, "test-session")
	for range 2 {
		app, err := NewApp(t.Context(), cfg, session, context.Background(), zerolog.Nop())
		if err != nil {
			t.Fatal(err)
		}
		var stored string
		if err := app.db.QueryRow(t.Context(), "SELECT device_id FROM crypto_account").Scan(&stored); err != nil || stored != device {
			t.Fatalf("crypto account in encrypted database: %q, %v", stored, err)
		}
		app.Close()
	}
	data, err := os.ReadFile(filepath.Join(cfg.DataDir, "matrix-mcp.db"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.HasPrefix(data, []byte("SQLite format 3\x00")) || bytes.Contains(data, []byte(device)) {
		t.Fatal("crypto store was written in plaintext")
	}
	cfg.DBKey, cfg.DBEncryption = "", ""
	if app, err := NewApp(t.Context(), cfg, session, context.Background(), zerolog.Nop()); err == nil {
		app.Close()
		t.Fatal("encrypted database opened without DATABASE_KEY")
	}
}

func assertDatabaseOpenFails(t *testing.T, cfg Config, wantError string) {
	t.Helper()
	db, _, err := openDatabase(context.Background(), cfg)
	if db != nil {
		_ = db.Close()
	}
	if err == nil || !strings.Contains(err.Error(), wantError) {
		t.Fatalf("opening database = %v, want error containing %q", err, wantError)
	}
	if cfg.DBKey != "" && strings.Contains(err.Error(), cfg.DBKey) {
		t.Fatal("database error disclosed key")
	}
}

func TestOAuthDatabaseEncryptsMatrixCredentials(t *testing.T) {
	hs := newOAuthHomeserver(t)
	cfg := Config{Homeserver: hs.server.URL, ServerName: "example.test", DataDir: t.TempDir(),
		DBEncryption: "required", DBKey: testDatabaseKey, PickleKey: "test-pickle"}
	db, _, err := openNamedDatabase(t.Context(), cfg, "oauth.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	accounts, err := newAccounts(t.Context(), cfg, db, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer accounts.Close()
	if _, err := accounts.authorize(t.Context(), "alice", "correct password", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(cfg.DataDir, "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	token := hs.firstAccess("alice")
	if token == "" || bytes.HasPrefix(data, []byte("SQLite format 3\x00")) || bytes.Contains(data, []byte(token)) {
		t.Fatal("Matrix session missing or stored in plaintext")
	}
}
