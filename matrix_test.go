package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

func testMatrixSession(user, device, token string) matrixSession {
	return matrixSession{matrixIdentity: matrixIdentity{id.UserID(user), id.DeviceID(device)}, AccessToken: token}
}

func TestNewAppWithMatrixAccessToken(t *testing.T) {
	const user = "@bot:example.test"
	const device = "MCPDEVICE"
	var mu sync.Mutex
	var keys *mautrix.DeviceKeys
	var uploads, queries int

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		var deviceID id.DeviceID = device
		var userID id.UserID = user
		switch r.Header.Get("Authorization") {
		case "Bearer test-original-session", "Bearer test-renewed-session", "Bearer test-rejected-upload":
		case "Bearer test-other-device":
			deviceID = "OTHERDEVICE"
		case "Bearer test-other-account":
			userID = "@other:example.test"
		default:
			t.Error("request did not use the configured Matrix token")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"errcode":"M_UNKNOWN_TOKEN"}`)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/_matrix/client/v3/account/whoami":
			_ = json.NewEncoder(w).Encode(mautrix.RespWhoami{UserID: userID, DeviceID: deviceID})
		case r.Method == http.MethodPost && r.URL.Path == "/_matrix/client/v3/keys/query":
			queries++
			resp := mautrix.RespQueryKeys{DeviceKeys: map[id.UserID]map[id.DeviceID]mautrix.DeviceKeys{}}
			if keys != nil {
				resp.DeviceKeys[user] = map[id.DeviceID]mautrix.DeviceKeys{device: *keys}
			}
			_ = json.NewEncoder(w).Encode(resp)
		case r.Method == http.MethodPost && r.URL.Path == "/_matrix/client/v3/keys/upload":
			var upload mautrix.ReqUploadKeys
			if err := json.NewDecoder(r.Body).Decode(&upload); err != nil || upload.DeviceKeys == nil {
				t.Errorf("expected a device key upload, decode error: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if upload.DeviceKeys.UserID != user || upload.DeviceKeys.DeviceID != device {
				t.Error("uploaded keys for an unexpected Matrix identity")
			}
			if r.Header.Get("Authorization") == "Bearer test-rejected-upload" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"errcode":"M_FORBIDDEN"}`)
				return
			}
			keys = upload.DeviceKeys
			uploads++
			_, _ = io.WriteString(w, `{"one_time_key_counts":{"signed_curve25519":50}}`)
		default:
			t.Errorf("unexpected Matrix request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	cfg := Config{Homeserver: server.URL, ServerName: "example.test", PickleKey: "test-pickle", DataDir: t.TempDir()}
	session := testMatrixSession(user, device, "test-rejected-upload")
	if app, err := NewApp(t.Context(), cfg, session, context.Background(), zerolog.Nop()); err == nil {
		app.Close()
		t.Fatal("application accepted a failed key upload")
	} else if !strings.Contains(err.Error(), "failed to share keys") {
		t.Fatalf("expected key upload to fail, got %v", err)
	}
	session = testMatrixSession("@other:example.test", device, "test-other-account")
	if app, err := NewApp(t.Context(), cfg, session, context.Background(), zerolog.Nop()); err == nil {
		app.Close()
		t.Fatal("application reused the crypto store for a different user")
	} else if !strings.Contains(err.Error(), "store belongs to a different Matrix account or device") {
		t.Fatalf("expected a data directory user mismatch, got %v", err)
	}

	dirName := "with?query#fragment%25"
	if runtime.GOOS == "windows" {
		dirName = "with#fragment%25"
	}
	session.User, cfg.DataDir = user, filepath.Join(t.TempDir(), dirName)
	if err := os.Mkdir(cfg.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"test-original-session", "test-renewed-session"} {
		session.AccessToken = token
		app, err := NewApp(t.Context(), cfg, session, context.Background(), zerolog.Nop())
		if err != nil {
			t.Fatal(err)
		}
		if app.cli.UserID != user || app.cli.DeviceID != device {
			t.Error("application did not bind the Matrix session to the whoami identity")
		}
		app.Close()
	}
	session.Device, session.AccessToken = "OTHERDEVICE", "test-other-device"
	if app, err := NewApp(t.Context(), cfg, session, context.Background(), zerolog.Nop()); err == nil {
		app.Close()
		t.Fatal("application reused the crypto store for a different device")
	} else if !strings.Contains(err.Error(), "store belongs to a different Matrix account or device") {
		t.Fatalf("expected a crypto store device mismatch, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "matrix-mcp.db")); err != nil {
		t.Fatalf("database not created at the literal filesystem path: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if queries != 3 || uploads != 1 {
		t.Errorf("expected three key queries and one successful upload, got %d queries and %d successful uploads", queries, uploads)
	}
}

func TestMatrixTokenIdentityValidation(t *testing.T) {
	for _, tc := range []struct {
		name, response, wantError string
		status                    int
	}{
		{name: "different user", response: `{"user_id":"@other:example.test","device_id":"DEVICE"}`, status: 200, wantError: "session revoked"},
		{name: "no device", response: `{"user_id":"@bot:example.test"}`, status: 200, wantError: "session revoked"},
		{name: "empty response", response: `null`, status: 200, wantError: "session revoked"},
		{name: "invalid token", response: `{"errcode":"M_UNKNOWN_TOKEN"}`, status: 401, wantError: "session revoked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.response)
			}))
			t.Cleanup(server.Close)
			_, err := verifyMatrixSession(t.Context(), Config{Homeserver: server.URL, ServerName: "example.test"},
				testMatrixSession("@bot:example.test", "MCPDEVICE", "test-session"))
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("expected error containing %q, got %v", tc.wantError, err)
			}
		})
	}
}

// newFakeHomeserver serves the requests NewApp makes in token mode for one
// Matrix device. Setting whoamiDown makes session verification fail.
func newFakeHomeserver(t *testing.T, user id.UserID, device id.DeviceID) (server *httptest.Server, whoamiDown *atomic.Bool) {
	t.Helper()
	whoamiDown = &atomic.Bool{}
	var mu sync.Mutex
	var keys *mautrix.DeviceKeys
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/_matrix/client/v3/account/whoami":
			if whoamiDown.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"errcode":"M_UNKNOWN"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(mautrix.RespWhoami{UserID: user, DeviceID: device})
		case r.Method == http.MethodPost && r.URL.Path == "/_matrix/client/v3/keys/query":
			resp := mautrix.RespQueryKeys{DeviceKeys: map[id.UserID]map[id.DeviceID]mautrix.DeviceKeys{}}
			if keys != nil {
				resp.DeviceKeys[user] = map[id.DeviceID]mautrix.DeviceKeys{device: *keys}
			}
			_ = json.NewEncoder(w).Encode(resp)
		case r.Method == http.MethodPost && r.URL.Path == "/_matrix/client/v3/keys/upload":
			var upload mautrix.ReqUploadKeys
			if err := json.NewDecoder(r.Body).Decode(&upload); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if upload.DeviceKeys != nil {
				keys = upload.DeviceKeys
			}
			_, _ = io.WriteString(w, `{"one_time_key_counts":{"signed_curve25519":50}}`)
		default:
			t.Errorf("unexpected Matrix request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server, whoamiDown
}

func TestFailedStartDoesNotCreateDatabase(t *testing.T) {
	const user, device = "@bot:example.test", "MCPDEVICE"
	server, whoamiDown := newFakeHomeserver(t, user, device)
	cfg := Config{Homeserver: server.URL, ServerName: "example.test", PickleKey: "test-pickle", DataDir: t.TempDir()}
	session := testMatrixSession(user, device, "test-session")
	dbPath := filepath.Join(cfg.DataDir, "matrix-mcp.db")

	whoamiDown.Store(true)
	if app, err := NewApp(t.Context(), cfg, session, context.Background(), zerolog.Nop()); err == nil {
		app.Close()
		t.Fatal("application started without a verified Matrix session")
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed start left a database behind: %v", err)
	}

	// An empty database from an older build still counts as fresh, so the
	// store is bound to the token's device before crypto initialization.
	db, _, err := openDatabase(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	whoamiDown.Store(false)
	app, err := NewApp(t.Context(), cfg, session, context.Background(), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if got, err := app.store.GetKV(t.Context(), "matrix_device_id"); err != nil || got != device {
		t.Fatalf("store bound to device %q, %v", got, err)
	}
}
