package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
)

func TestSetTyping(t *testing.T) {
	cli, err := mautrix.NewClient("https://example.test", "@me:example.test", "synthetic-token")
	if err != nil {
		t.Fatal(err)
	}
	cli.StateStore = mautrix.NewMemoryStateStore()
	var calls []string
	hideFails := false
	cli.Client.Transport = roomPolicyTransport(func(req *http.Request) (*http.Response, error) {
		// The path below the room, whichever room it is.
		_, path, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/_matrix/client/v3/rooms/"), "/")
		status, body := 200, `{}`
		switch {
		case path == "state":
			body = `[{"type":"m.room.member","state_key":"@me:example.test","content":{"membership":"join"}}]`
		case path == "messages":
			body = `{"chunk":[]}`
		case req.Method == http.MethodGet && path == "state/m.room.encryption/":
			// send_file checks the homeserver before uploading to a room without cached encryption.
			status, body = http.StatusNotFound, `{"errcode":"M_NOT_FOUND"}`
		case path == "typing/@me:example.test":
			var in mautrix.ReqTyping
			if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
				t.Error(err)
			}
			calls = append(calls, fmt.Sprintf("typing %v %d", in.Typing, in.Timeout))
			if hideFails && !in.Typing {
				status, body = 403, `{"errcode":"M_FORBIDDEN","error":"no"}`
			}
		case strings.HasPrefix(path, "send/m.room.message/"):
			calls = append(calls, "send")
			body = `{"event_id":"$sent"}`
		case strings.HasSuffix(path, "/upload"):
			body = `{"content_uri":"mxc://example.test/file"}`
		default:
			t.Errorf("unexpected Matrix call: %s %s", req.Method, req.URL)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": {"application/json"}}, Request: req}, nil
	})
	app := &App{store: testStore(t), cli: cli, log: zerolog.Nop(), waiters: map[int]*waiter{}}
	app.rooms = NewRoomCache(app)
	app.ready.Store(true)
	_, call := connectTestTools(t.Context(), t, app)
	room := allowedRoom.String()
	check := func(want ...string) {
		t.Helper()
		if !slices.Equal(calls, want) {
			t.Fatalf("got %q, want %q", calls, want)
		}
		calls = nil
	}

	// Sending to another room keeps the indicator.
	call("set_typing", map[string]any{"room": room}, false)
	call("send_message", map[string]any{"room": "!other:example.test", "text": "hi"}, false)
	call("send_message", map[string]any{"room": room, "text": "hi"}, false)
	check("typing true 60000", "send", "send", "typing false 0")

	call("set_typing", map[string]any{"room": room}, false)
	call("send_file", map[string]any{"room": room, "base64_data": "eA=="}, false)
	check("typing true 60000", "send", "typing false 0")

	// Without the indicator, sending makes no typing request.
	call("send_message", map[string]any{"room": room, "text": "hi"}, false)
	check("send")

	call("set_typing", map[string]any{"room": room, "timeout_seconds": 30}, false)
	call("set_typing", map[string]any{"room": room, "timeout_seconds": 900}, false)
	call("set_typing", map[string]any{"room": room, "stop": true}, false)
	call("send_message", map[string]any{"room": room, "text": "hi"}, false)
	check("typing true 30000", "typing true 120000", "typing false 0", "send")

	// An indicator that timed out needs no request, which could hide one shown by another device.
	app.typing.Store(allowedRoom, time.Now().Add(-time.Second))
	call("send_message", map[string]any{"room": room, "text": "hi"}, false)
	check("send")

	// The message was sent, so failing to hide the indicator isn't an error.
	hideFails = true
	call("set_typing", map[string]any{"room": room}, false)
	call("send_message", map[string]any{"room": room, "text": "hi"}, false)
	check("typing true 60000", "send", "typing false 0")
}
