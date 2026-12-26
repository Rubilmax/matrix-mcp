package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	lockPollInterval  = 250 * time.Millisecond
	lockRetryInterval = 10 * time.Second
)

// errLocked means that another process holds the lock.
var errLocked = errors.New("data directory is in use by another instance")

// lockDataDir locks dir for this process. The operating system releases the lock
// when the file is closed or the process ends, however it ends, so the file
// itself stays in place: deleting it would let two processes hold "the" lock.
func lockDataDir(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return lockFile(filepath.Join(dir, "matrix-mcp.lock"))
}

func lockError(path string, err error) error {
	return fmt.Errorf("lock %s: %w", path, err)
}
