package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestOAuthServiceWaitsForDataDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires SIGTERM")
	}
	if err := prepareSQLCipher(t.Context()); errors.Is(err, errNoSQLCipher) {
		t.Skip("subprocess runs the encrypted deployment")
	} else if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "data")
	lock, err := lockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "MATRIX_MCP_TEST_SERVER=1", "DATA_DIR="+dir,
		"LISTEN_ADDR="+addr, "MATRIX_HOMESERVER=http://127.0.0.1:9", "MATRIX_SERVER_NAME=example.test",
		"PICKLE_KEY=fixture-pickle", "PUBLIC_URL=https://mcp.example.test", "DATABASE_ENCRYPTION=required", "DATABASE_KEY="+strings.Repeat("ab", 32))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	get := func(path string) (int, string) {
		resp, err := client.Get("http://" + addr + path)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	wait := func(path string, status int, want string) {
		t.Helper()
		var code int
		var body string
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			code, body = get(path)
			if code == status && strings.Contains(body, want) {
				return
			}
		}
		t.Fatalf("%s: wanted %d %q, got %d %q", path, status, want, code, body)
	}
	wait("/livez", 200, "ok")
	wait("/healthz", 503, "waiting for another instance")
	wait("/mcp", 503, "not ready")
	probe := exec.CommandContext(t.Context(), os.Args[0], "healthcheck")
	probe.Env = append(os.Environ(), "MATRIX_MCP_TEST_SERVER=1", "LISTEN_ADDR="+addr)
	if output, err := probe.CombinedOutput(); err != nil {
		t.Fatalf("container healthcheck should pass while readiness is 503: %v: %s", err, output)
	}
	if _, err := os.Stat(filepath.Join(dir, "oauth.db")); !os.IsNotExist(err) {
		t.Fatalf("OAuth database opened before lock: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	wait("/healthz", 200, "ok")
	wait("/.well-known/oauth-protected-resource/mcp", 200, "https://mcp.example.test/mcp")
	wait("/mcp", 401, "unauthorized")
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("server did not stop")
	}
	next, err := lockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = next.Close()
}
