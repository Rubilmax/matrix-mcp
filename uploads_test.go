package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func put(t *testing.T, h http.Handler, path string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPut, path, body))
	return w
}

func uploadHandler(u *uploads) http.Handler {
	mux := http.NewServeMux()
	u.Register(mux)
	return mux
}

type uploadTestCrypto struct {
	mautrix.CryptoHelper
	beforeEncryption func(*event.MessageEventContent)
}

func (c uploadTestCrypto) Encrypt(_ context.Context, _ id.RoomID, _ event.Type, content any) (*event.EncryptedEventContent, error) {
	c.beforeEncryption(content.(*event.MessageEventContent))
	return &event.EncryptedEventContent{Algorithm: id.AlgorithmMegolmV1}, nil
}

// A file goes from the upload link to a room, also to a second one, and arrives
// intact in encrypted rooms.
func TestUploadAndSendFile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	jpeg := append([]byte("\xff\xd8\xff\xe0"), bytes.Repeat([]byte("picture"), 100)...)
	var mu sync.Mutex
	var media []byte
	var sent event.MessageEventContent
	var encryptedSend bool
	lastSend := func() ([]byte, event.MessageEventContent, bool) {
		mu.Lock()
		defer mu.Unlock()
		return media, sent, encryptedSend
	}
	homeserver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/upload"):
			media = body
			writeJSON(w, http.StatusOK, map[string]string{"content_uri": "mxc://example.test/file"})
		case strings.HasSuffix(r.URL.Path, "/state/m.room.encryption/") || strings.HasSuffix(r.URL.Path, "/state/m.room.encryption"):
			writeJSON(w, http.StatusNotFound, map[string]string{"errcode": "M_NOT_FOUND"})
		case strings.Contains(r.URL.Path, "/send/m.room.encrypted/"):
			encryptedSend = true
			writeJSON(w, http.StatusOK, map[string]string{"event_id": "$sent"})
		case strings.Contains(r.URL.Path, "/send/m.room.message/"):
			encryptedSend = false
			sent = event.MessageEventContent{}
			_ = json.Unmarshal(body, &sent)
			writeJSON(w, http.StatusOK, map[string]string{"event_id": "$sent"})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(homeserver.Close)
	cli, err := mautrix.NewClient(homeserver.URL, "@me:example.test", "synthetic-token")
	if err != nil {
		t.Fatal(err)
	}
	app := enabledToolsTestApp(t, Config{PublicURL: "https://mcp.example.test"})
	app.cli = cli
	cli.StateStore = mautrix.NewMemoryStateStore()
	cli.Crypto = uploadTestCrypto{beforeEncryption: func(content *event.MessageEventContent) {
		mu.Lock()
		defer mu.Unlock()
		// Match a recipient: parse the serialized plaintext after room-event decryption.
		payload, err := json.Marshal(content)
		if err != nil {
			t.Error(err)
			return
		}
		sent = event.MessageEventContent{}
		if err := json.Unmarshal(payload, &sent); err != nil {
			t.Error(err)
		}
	}}
	app.rooms.rooms[allowedRoom] = &RoomInfo{ID: allowedRoom, Name: "Plain chat", joined: true}
	app.rooms.rooms["!secret:example.test"] = &RoomInfo{ID: "!secret:example.test", Name: "Secret chat", joined: true, Encrypted: true}
	_, call := connectTestTools(ctx, t, app)

	var link struct {
		UploadID  string `json:"upload_id"`
		UploadURL string `json:"upload_url"`
		Command   string `json:"command"`
	}
	if err := json.Unmarshal([]byte(call("create_upload", map[string]any{}, false)), &link); err != nil {
		t.Fatal(err)
	}
	if want := "https://mcp.example.test/upload/" + link.UploadID + "/"; link.UploadURL != want || !strings.Contains(link.Command, want) {
		t.Fatalf("upload link = %+v, want %s", link, want)
	}
	if got := call("send_file", map[string]any{"room": "Plain chat", "upload_id": link.UploadID}, true); !strings.Contains(got, "no file has been uploaded") {
		t.Fatalf("sending before the upload: %s", got)
	}

	h := uploadHandler(app.uploads)
	path := strings.TrimPrefix(link.UploadURL, "https://mcp.example.test")
	if w := put(t, h, path+"kartka%20%C5%9Bwi%C4%85teczna.jpg", bytes.NewReader(jpeg)); w.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	if w := put(t, h, path+"other.jpg", bytes.NewReader(jpeg)); w.Code != http.StatusConflict {
		t.Fatalf("second upload to the same link: %d, want 409", w.Code)
	}

	for range 2 { // the stored file must survive being encrypted
		call("send_file", map[string]any{"room": "Secret chat", "upload_id": link.UploadID}, false)
		media, sent, encryptedSend := lastSend()
		if sent.File == nil || !encryptedSend {
			t.Fatal("the file was sent unencrypted to an encrypted room")
		}
		if got, err := sent.File.Decrypt(media); err != nil || !bytes.Equal(got, jpeg) {
			t.Fatalf("decrypted file differs from the original (%v)", err)
		}
	}
	call("send_file", map[string]any{"room": "Plain chat", "upload_id": link.UploadID, "caption": "Wesołych Świąt"}, false)
	lastMedia, lastMessage, lastEncrypted := lastSend()
	if lastEncrypted || !bytes.Equal(lastMedia, jpeg) {
		t.Fatal("the sent file differs from the original")
	}
	if lastMessage.MsgType != event.MsgImage || lastMessage.FileName != "kartka świąteczna.jpg" || lastMessage.Body != "Wesołych Świąt" || lastMessage.Info.MimeType != "image/jpeg" {
		t.Fatalf("sent message = %+v, info = %+v", lastMessage, lastMessage.Info)
	}
}

func TestUploadRejects(t *testing.T) {
	u := &uploads{}
	h := uploadHandler(u)
	id, err := u.create(nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		id   string
		body io.Reader
		size int64
		want int
	}{
		"unknown link": {"nope", strings.NewReader("x"), 1, http.StatusNotFound},
		"empty file":   {id, strings.NewReader(""), 0, http.StatusBadRequest},
		"no length":    {id, strings.NewReader("x"), -1, http.StatusLengthRequired},
		"too large":    {id, strings.NewReader("x"), maxUploadBytes + 1, http.StatusRequestEntityTooLarge},
		"interrupted":  {id, strings.NewReader("x"), 100, http.StatusBadRequest},
	} {
		r := httptest.NewRequest(http.MethodPut, "/upload/"+tc.id, tc.body)
		r.ContentLength = tc.size
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s: %d, want %d", name, w.Code, tc.want)
		}
	}
	if u.held != 0 {
		t.Fatalf("failed uploads still hold %d bytes", u.held)
	}
	if w := put(t, h, "/upload/"+id, strings.NewReader("x")); w.Code != http.StatusCreated {
		t.Fatalf("a link must still work after failed attempts: %d", w.Code)
	}
	// Uploads can only be written over HTTP, never read.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/upload/"+id, nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d, want 405", w.Code)
	}
}

func TestUploadLimits(t *testing.T) {
	u := &uploads{}
	begin := func() (string, *upload, int) {
		t.Helper()
		id, err := u.create(nil)
		if err != nil {
			t.Fatal(err)
		}
		f, status, _ := u.begin(id, maxUploadBytes)
		return id, f, status
	}
	first, firstFile, _ := begin()
	second, secondFile, _ := begin()
	if _, _, status := begin(); status != http.StatusServiceUnavailable {
		t.Fatalf("upload beyond the memory limit: %d, want 503", status)
	}
	u.finish(first, firstFile, []byte("x"), "", "", nil)
	u.markSent(nil, first)
	_, _, status := begin()
	if status != 0 {
		t.Fatalf("a sent file must make room for a new one: %d", status)
	}
	if _, _, _, err := u.get(nil, first); err == nil {
		t.Fatal("the sent file should be gone")
	}
	u.remove(second) // as the timer does, while the file is still arriving
	if _, _, status := begin(); status != http.StatusServiceUnavailable {
		t.Fatalf("memory of an unfinished upload was given away: %d, want 503", status)
	}
	if u.finish(second, secondFile, []byte("x"), "", "", nil) {
		t.Fatal("an upload that ends after the link expired must be refused")
	}
	if u.held != maxUploadBytes {
		t.Fatalf("held = %d, want %d", u.held, maxUploadBytes)
	}
	for len(u.files) < maxUploadLinks {
		if _, err := u.create(nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := u.create(nil); err == nil {
		t.Fatal("the number of open links must be limited")
	}
	for _, f := range u.files {
		f.sent = f.state == uploadWaiting
	}
	if _, err := u.create(nil); err != nil {
		t.Fatalf("links of sent files must make room: %v", err)
	}
	u.clear(nil)
	if len(u.files) != 0 {
		t.Fatalf("%d links left after clear", len(u.files))
	}
}

func TestUploadHintsFollowEnabledTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	for _, enabled := range []bool{true, false} {
		cfg := Config{EnabledTools: map[string]struct{}{"send_file": {}}}
		if enabled {
			cfg.EnabledTools["create_upload"] = struct{}{}
		}
		app := enabledToolsTestApp(t, cfg)
		app.rooms.rooms[allowedRoom] = &RoomInfo{ID: allowedRoom, Name: "Allowed chat", joined: true}
		session, call := connectTestTools(ctx, t, app)
		texts := []string{
			session.InitializeResult().Instructions,
			call("send_file", map[string]any{"room": allowedRoom.String(), "url": "http://127.0.0.1:1/photo.jpg"}, true),
		}
		for _, text := range texts {
			if strings.Contains(text, "create_upload") != enabled {
				t.Errorf("create_upload enabled = %v, but the text says: %s", enabled, text)
			}
		}
	}
}

func TestStalledUploadEndsWithItsLink(t *testing.T) {
	u := &uploads{}
	srv := httptest.NewServer(uploadHandler(u))
	t.Cleanup(srv.Close)
	id, err := u.create(nil)
	if err != nil {
		t.Fatal(err)
	}
	u.files[id].expires = time.Now().Add(200 * time.Millisecond)
	body, w := io.Pipe()
	t.Cleanup(func() { _ = w.Close() })
	go func() { _, _ = w.Write([]byte("x")) }()
	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/upload/"+id, body)
	req.ContentLength = 1 << 20
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("stalled upload: %d, want 400", resp.StatusCode)
		}
	}
	for range 100 { // the client may see the closed connection first
		u.mu.Lock()
		held := u.held
		u.mu.Unlock()
		if held == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("a stalled upload keeps its memory")
}

func TestInterruptedUploadAfterExpiry(t *testing.T) {
	u := &uploads{}
	id, err := u.create(nil)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPut, "/upload/"+id, expiringReader{u, id})
	r.ContentLength = 10
	w := httptest.NewRecorder()
	uploadHandler(u).ServeHTTP(w, r)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "expired") || u.held != 0 {
		t.Fatalf("%d %s, %d bytes held, want 404 and nothing held", w.Code, w.Body, u.held)
	}
}

// expiringReader ends early, after its link has expired.
type expiringReader struct {
	u  *uploads
	id string
}

func (e expiringReader) Read([]byte) (int, error) {
	e.u.remove(e.id)
	return 0, io.ErrUnexpectedEOF
}

func TestUploadedName(t *testing.T) {
	for raw, want := range map[string]string{
		"photo.jpg": "photo.jpg", "kartka świąteczna.jpg": "kartka świąteczna.jpg", "img[1] {a}.jpg": "img[1] {a}.jpg",
		"": "", "..": "", "a/..": "", "../../x.jpg": "x.jpg", `..\evil.exe`: "evil.exe", "a\x00b\n.jpg": "ab.jpg", "a\xff.jpg": "a.jpg",
	} {
		if got := uploadedName(raw); got != want {
			t.Errorf("uploadedName(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestUploadContentType(t *testing.T) {
	u := &uploads{}
	id, err := u.create(nil)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPut, "/upload/"+id+"/photo", strings.NewReader("\xff\xd8\xff\xe0"))
	r.Header.Set("Content-Type", "application/octet-stream; charset=binary")
	uploadHandler(u).ServeHTTP(httptest.NewRecorder(), r)
	if _, _, mime, err := (&App{uploads: &uploads{files: u.files}}).loadFile(context.Background(), SendFileIn{UploadID: id}); err != nil || mime != "image/jpeg" {
		t.Fatalf("type = %q, %v, want image/jpeg", mime, err)
	}
}

// The command that create_upload returns has to work with awkward file names and show the server's error.
func TestUploadCommand(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	app := enabledToolsTestApp(t, Config{})
	srv := httptest.NewServer(uploadHandler(app.uploads))
	t.Cleanup(srv.Close)
	app.cfg.PublicURL = srv.URL
	_, call := connectTestTools(ctx, t, app)
	name := "img[1] {a,b} żółć #1.jpg"
	file := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(file, []byte("picture"), 0o600); err != nil {
		t.Fatal(err)
	}
	var link struct {
		UploadID string `json:"upload_id"`
		Command  string `json:"command"`
	}
	if err := json.Unmarshal([]byte(call("create_upload", map[string]any{}, false)), &link); err != nil {
		t.Fatal(err)
	}
	command := strings.Replace(link.Command, "/path/to/file", file, 1)
	if out, err := exec.CommandContext(ctx, "sh", "-c", command).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v: %s", command, err, out)
	}
	if data, got, _, err := app.uploads.get(nil, link.UploadID); err != nil || got != name || string(data) != "picture" {
		t.Fatalf("stored %q as %q (%v)", data, got, err)
	}
	if out, err := exec.CommandContext(ctx, "sh", "-c", command).CombinedOutput(); err == nil || !strings.Contains(string(out), "already been used") {
		t.Fatalf("second upload: %v: %s", err, out)
	}
}
