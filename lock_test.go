package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestMain runs the real server when a test starts this binary as a child process.
func TestMain(m *testing.M) {
	if os.Getenv("MATRIX_MCP_TEST_SERVER") != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

func TestLockDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new")
	first, err := lockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := lockDataDir(dir); !errors.Is(err, errLocked) {
		if err == nil {
			_ = second.Close()
		}
		t.Fatalf("expected the second lock to fail, got %v", err)
	}
	_ = first.Close()
	again, err := lockDataDir(dir)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	_ = again.Close()

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := lockDataDir(file); err == nil || errors.Is(err, errLocked) {
		t.Errorf("an unusable directory should not look like a held lock: %v", err)
	}
}
