package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/mattn/go-sqlite3"
	"go.mau.fi/util/dbutil"
	"go.mau.fi/util/dbutil/litestream"
)

func validateDatabaseKey(mode, key, pickleKey string) error {
	switch mode {
	case "":
	case "required":
		if key == "" {
			return errors.New("DATABASE_KEY is required when DATABASE_ENCRYPTION=required")
		}
	default:
		return errors.New("DATABASE_ENCRYPTION must be empty or required")
	}
	if key == "" {
		return nil
	}
	if len(key) != 64 {
		return errors.New("DATABASE_KEY must contain exactly 64 hexadecimal characters")
	}
	if _, err := hex.DecodeString(key); err != nil {
		return errors.New("DATABASE_KEY must contain exactly 64 hexadecimal characters")
	}
	// Hex is case-insensitive, so differently cased copies are the same key.
	if strings.EqualFold(key, pickleKey) {
		return errors.New("DATABASE_KEY and PICKLE_KEY must be different")
	}
	return nil
}

// sqliteFileURI keeps the "file:" + path form. A file:// URL would treat a
// Windows drive letter as an authority and SQLite would reject it.
func sqliteFileURI(path string, query url.Values) string {
	return "file:" + (&url.URL{Path: filepath.ToSlash(path)}).EscapedPath() + "?" + query.Encode()
}

// openDatabase opens matrix-mcp.db and reports whether it was empty, so the
// caller can tell a new store from one left behind by a failed start.
func openDatabase(ctx context.Context, cfg Config) (_ *dbutil.Database, fresh bool, err error) {
	return openNamedDatabase(ctx, cfg, "matrix-mcp.db")
}

func openNamedDatabase(ctx context.Context, cfg Config, name string) (_ *dbutil.Database, fresh bool, err error) {
	if err := validateDatabaseKey(cfg.DBEncryption, cfg.DBKey, cfg.PickleKey); err != nil {
		return nil, false, err
	}
	path, err := filepath.Abs(filepath.Join(cfg.DataDir, name))
	if err != nil {
		return nil, false, err
	}
	query := url.Values{"_txlock": {"immediate"}}
	var db *dbutil.Database
	if cfg.DBKey == "" {
		db, err = dbutil.NewWithDialect(sqliteFileURI(path, query), "sqlite3-fk-wal")
	} else {
		if err := prepareSQLCipher(ctx); err != nil {
			return nil, false, err
		}
		// SQLCipher applies the URI key in sqlite3_open_v2, before go-sqlite3
		// issues its first schema-reading pragma. ConnectHook alone is too late.
		query.Set("key", "x'"+cfg.DBKey+"'")
		raw := sql.OpenDB(&cipherConnector{
			dsn:    sqliteFileURI(path, query),
			driver: &sqlite3.SQLiteDriver{ConnectHook: checkCipherConnection},
		})
		db, err = dbutil.NewWithDB(raw, "sqlite3")
		if err != nil {
			_ = raw.Close()
		}
	}
	if err != nil {
		return nil, false, err
	}
	// Force opening and key validation before crypto upgrades or login.
	var count int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM sqlite_master").Scan(&count); err != nil {
		_ = db.Close()
		return nil, false, err
	}
	return db, count == 0, nil
}

var errNoSQLCipher = errors.New("database encryption requires a SQLCipher-backed build with an active key")

func prepareSQLCipher(ctx context.Context) error {
	// Probe the build before passing the real file to the driver. Plain SQLite
	// accepts unknown URI parameters and could otherwise open an unkeyed file.
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		return err
	}
	defer db.Close()
	var version string
	err = db.QueryRowContext(ctx, "PRAGMA cipher_version").Scan(&version)
	if errors.Is(err, sql.ErrNoRows) || err == nil && version == "" {
		return errNoSQLCipher
	}
	if err != nil {
		return err
	}
	var fts5 bool
	if err := db.QueryRowContext(ctx, "SELECT sqlite_compileoption_used('ENABLE_FTS5')").Scan(&fts5); err != nil {
		return err
	}
	if !fts5 {
		return errors.New("SQLCipher was built without SQLite FTS5 support")
	}
	// Pin the SQLCipher 4 format so a later library with different defaults
	// still opens existing databases. go-sqlite3 reads the first page before
	// ConnectHook runs, so the process-wide default is the only setting that
	// applies to every pooled connection.
	if _, err := db.ExecContext(ctx, "PRAGMA cipher_default_compatibility = 4"); err != nil {
		return err
	}
	return checkSQLCipherDefaults(ctx, db, "4096", "HMAC_SHA512")
}

// checkSQLCipherDefaults reads back settings that differ between SQLCipher
// formats. SQLite ignores unknown pragmas, so a library that dropped
// cipher_default_compatibility would otherwise fail silently.
func checkSQLCipherDefaults(ctx context.Context, db *sql.DB, pageSize, hmac string) error {
	var gotPageSize, gotHMAC string
	if err := db.QueryRowContext(ctx, "PRAGMA cipher_default_page_size").Scan(&gotPageSize); err != nil {
		return fmt.Errorf("read SQLCipher default page size: %w", err)
	}
	if err := db.QueryRowContext(ctx, "PRAGMA cipher_default_hmac_algorithm").Scan(&gotHMAC); err != nil {
		return fmt.Errorf("read SQLCipher default HMAC algorithm: %w", err)
	}
	if gotPageSize != pageSize || gotHMAC != hmac {
		return fmt.Errorf("SQLCipher defaults are page size %s and %s, want %s and %s", gotPageSize, gotHMAC, pageSize, hmac)
	}
	return nil
}

type cipherConnector struct {
	dsn    string
	driver *sqlite3.SQLiteDriver
}

func (c *cipherConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err == nil || errors.Is(err, errNoSQLCipher) {
		return conn, err
	}
	// The driver receives a secret-bearing URI. Report a safe error even
	// if the driver or library were to include the URI in its error text.
	var sqliteErr sqlite3.Error
	if errors.As(err, &sqliteErr) {
		// Code.Error() is SQLite's fixed text for the result code, never the DSN.
		reason := sqliteErr.Code.Error()
		if sqliteErr.Code == sqlite3.ErrNotADB || sqliteErr.Code == sqlite3.ErrCorrupt {
			return nil, fmt.Errorf("cannot read encrypted database (%s): check DATABASE_KEY or migrate a plaintext database first", reason)
		}
		return nil, fmt.Errorf("cannot open encrypted database: %s (SQLite error %d)", reason, sqliteErr.ExtendedCode)
	}
	return nil, errors.New("cannot open encrypted database")
}

func (c *cipherConnector) Driver() driver.Driver {
	return c.driver
}

func checkCipherConnection(conn *sqlite3.SQLiteConn) error {
	// cipher_provider yields a row only when this connection is keyed.
	provider, err := conn.Query("PRAGMA cipher_provider", nil)
	if err != nil {
		return err
	}
	var row [1]driver.Value
	err = provider.Next(row[:])
	_ = provider.Close()
	if errors.Is(err, io.EOF) || err == nil && (row[0] == nil || row[0] == "") {
		return errNoSQLCipher
	}
	if err != nil {
		return err
	}
	for name, fn := range litestream.Functions {
		if err := conn.RegisterFunc(name, fn, true); err != nil {
			return err
		}
	}
	if err := litestream.DoSetTrace(conn); err != nil {
		return err
	}
	// Match dbutil's sqlite3-fk-wal dialect used for plaintext databases.
	for _, pragma := range []string{
		"PRAGMA busy_timeout = 5000",
		"PRAGMA foreign_keys = ON",
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA temp_store = MEMORY",
	} {
		if _, err := conn.Exec(pragma, nil); err != nil {
			return err
		}
	}
	return nil
}
