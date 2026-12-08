package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const allowedRoom id.RoomID = "!allowed:example.test"
const excludedRoom id.RoomID = "!excluded:example.test"

func TestBridgePolicyConfig(t *testing.T) {
	setOAuthConfig(t)
	t.Setenv("EXCLUDED_ROOM_IDS", excludedRoom.String())
	t.Setenv("BRIDGE_BOT_USER_IDS", "@custom:example.test, @other:example.test")
	t.Setenv("BRIDGE_COMMAND_PREFIXES", "/BrIdGe, +command")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	app := &App{cfg: cfg}
	if !app.isBridgeBot("@custom:example.test") || app.isBridgeBot("@custom:elsewhere.test") {
		t.Fatal("configured bot should match its full Matrix user ID")
	}
	if err := app.checkBridgeCommandText("/BRIDGE login"); err == nil {
		t.Fatal("configured command prefix should match case-insensitively")
	}
	for _, test := range []struct{ key, value string }{
		{"BRIDGE_BOT_USER_IDS", "custom:example.test"},
		{"BRIDGE_BOT_USER_IDS", "@custom"},
		{"BRIDGE_BOT_USER_IDS", "@custom:"},
		{"BRIDGE_BOT_USER_IDS", "@:example.test"},
		{"BRIDGE_BOT_USER_IDS", "@custom:example.test, @other bot:example.test"},
		{"BRIDGE_COMMAND_PREFIXES", "/bridge,,+command"},
	} {
		t.Run(test.value, func(t *testing.T) {
			t.Setenv(test.key, test.value)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), test.key) {
				t.Fatalf("configuration error = %v, want %s error", err, test.key)
			}
		})
	}
}

func TestBridgeCommandText(t *testing.T) {
	app := &App{cfg: Config{ExcludedRoomIDs: roomExclusions{excludedRoom: {}}, BridgeCommandPrefixes: []string{"/bridge"}}}
	for _, body := range []string{
		"!!! congrats",
		"!wa login",
		"  !wa login",
		"/BRIDGE login",
		"> <@alice:example.test> earlier message\n\n!wa login",
		"\n\n> <@alice:example.test> earlier message\n> second line\n\n!wa start-chat 123",
		"\n> <@alice:example.test> quote\n\n  /bridge logout",
	} {
		if err := app.checkBridgeCommandText(body); err == nil {
			t.Errorf("command body %q was allowed", body)
		}
	}
	for _, body := range []string{"hello there", "wait!", "> quoted text\n\nordinary reply", ""} {
		if err := app.checkBridgeCommandText(body); err != nil {
			t.Errorf("ordinary body %q was blocked: %v", body, err)
		}
	}
	unrestricted := &App{cfg: Config{BridgeCommandPrefixes: []string{"/bridge"}}}
	if err := unrestricted.checkBridgeCommandText("!wa login"); err != nil {
		t.Fatalf("command check without exclusions: %v", err)
	}
}

func TestParseRoomExclusions(t *testing.T) {
	exclusions, err := parseRoomExclusions(" !excluded:example.test, !serverless, !serverless ")
	if err != nil || len(exclusions) != 2 || !exclusions.contains(excludedRoom) || !exclusions.contains("!serverless") {
		t.Fatalf("got %v, %v", exclusions, err)
	}
	for _, invalid := range []string{"#alias:example.test", "room name", "!", "!room:", "!:example.test", "!good:example.test,", "!with space:example.test"} {
		if _, err := parseRoomExclusions(invalid); err == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
	if exclusions, err := parseRoomExclusions("  "); err != nil || len(exclusions) != 0 {
		t.Fatalf("blank policy: %v, %v", exclusions, err)
	}
}

func TestRoomExclusionsPurgeAcrossRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "matrix-mcp.db")
	open := func(policy roomExclusions) *Store {
		t.Helper()
		db, err := dbutil.NewWithDialect("file:"+path+"?_txlock=immediate", "sqlite3-fk-wal")
		if err != nil {
			t.Fatal(err)
		}
		s := &Store{db: db, exclusions: policy}
		if err := s.Init(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return s
	}

	allowed := &Message{EventID: "$allowed", RoomID: allowedRoom.String(), Body: "shared allowed", TS: 1}
	excluded := &Message{EventID: "$excluded", RoomID: excludedRoom.String(), Body: "shared excluded", TS: 2}

	original := open(nil)
	for _, m := range []*Message{allowed, excluded} {
		roomID := id.RoomID(m.RoomID)
		if err := original.Index(ctx, m); err != nil {
			t.Fatal(err)
		}
		original.SaveActivity(ctx, roomID, &activity{TS: m.TS, Preview: m.Body})
		if err := original.MarkBackfilled(ctx, roomID); err != nil {
			t.Fatal(err)
		}
	}
	if err := original.db.Close(); err != nil {
		t.Fatal(err)
	}

	s := open(roomExclusions{excludedRoom: {}, "!empty:example.test": {}})
	for _, query := range []SearchQuery{{Text: "shared", Limit: 1}, {Limit: 1}} {
		hits, err := s.Search(ctx, query)
		if err != nil || len(hits) != 1 || hits[0].EventID != allowed.EventID {
			t.Fatalf("search before purge: %+v, %v", hits, err)
		}
	}
	for range 2 {
		if err := s.PurgeExcludedRooms(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Index(ctx, excluded); err != nil {
		t.Fatal(err)
	}
	s.SaveActivity(ctx, excludedRoom, &activity{Preview: excluded.Body})
	if err := s.MarkBackfilled(ctx, excludedRoom); err == nil {
		t.Fatal("excluded room's backfill marker accepted")
	}
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen without the policy to verify physical table rows are absent
	// independently of the search and write guards.
	reopened := open(nil)
	hits, err := reopened.Search(ctx, SearchQuery{Text: "shared", Limit: 10})
	if err != nil || len(hits) != 1 || hits[0].EventID != allowed.EventID {
		t.Fatalf("search after reopen: %+v, %v", hits, err)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM mcp_messages WHERE event_id = $1`,
		`SELECT COUNT(*) FROM mcp_messages_fts WHERE event_id = $1`,
	} {
		var n int
		if err := reopened.db.QueryRow(ctx, q, excluded.EventID).Scan(&n); err != nil || n != 0 {
			t.Fatalf("excluded rows for %s: %d, %v", q, n, err)
		}
	}
	if act, err := reopened.LoadActivity(ctx); err != nil || len(act) != 1 || act[allowedRoom] == nil {
		t.Fatalf("activity after reopen: %+v, %v", act, err)
	}
	if marker, err := reopened.GetKV(ctx, "backfilled:"+excludedRoom.String()); err != nil || marker != "" {
		t.Fatalf("excluded backfill marker after reopen: %q, %v", marker, err)
	}
	if marker, err := reopened.GetKV(ctx, "backfilled:"+allowedRoom.String()); err != nil || marker == "" {
		t.Fatalf("allowed backfill marker after reopen: %q, %v", marker, err)
	}
}

// TestPurgeExcludedRoomWithoutMessages covers a room with a preview and a backfill
// marker but no indexed messages, where the purge skips the message and FTS deletes.
func TestPurgeExcludedRoomWithoutMessages(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "matrix-mcp.db")
	db, err := dbutil.NewWithDialect("file:"+path+"?_txlock=immediate", "sqlite3-fk-wal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	plain := &Store{db: db}
	if err := plain.Init(ctx); err != nil {
		t.Fatal(err)
	}
	allowed := &Message{EventID: "$allowed", RoomID: allowedRoom.String(), Body: "kept message", TS: 1}
	if err := plain.Index(ctx, allowed); err != nil {
		t.Fatal(err)
	}
	for _, roomID := range []id.RoomID{allowedRoom, excludedRoom} {
		plain.SaveActivity(ctx, roomID, &activity{TS: 2, Preview: "preview"})
		if err := plain.MarkBackfilled(ctx, roomID); err != nil {
			t.Fatal(err)
		}
	}

	policy := &Store{db: db, exclusions: roomExclusions{excludedRoom: {}}}
	if err := policy.PurgeExcludedRooms(ctx); err != nil {
		t.Fatal(err)
	}
	if act, err := plain.LoadActivity(ctx); err != nil || len(act) != 1 || act[allowedRoom] == nil {
		t.Fatalf("activity after purge: %+v, %v", act, err)
	}
	if marker, err := plain.GetKV(ctx, "backfilled:"+excludedRoom.String()); err != nil || marker != "" {
		t.Fatalf("excluded backfill marker after purge: %q, %v", marker, err)
	}
	if marker, err := plain.GetKV(ctx, "backfilled:"+allowedRoom.String()); err != nil || marker == "" {
		t.Fatalf("allowed backfill marker after purge: %q, %v", marker, err)
	}
	if hits, err := plain.Search(ctx, SearchQuery{Text: "kept", Limit: 10}); err != nil || len(hits) != 1 {
		t.Fatalf("allowed message after purge: %+v, %v", hits, err)
	}
}

// connectTestTools serves app's MCP tools in memory and returns a client session
// and a helper that calls a tool and checks whether it reported an error.
func connectTestTools(ctx context.Context, t *testing.T, app *App) (*mcp.ClientSession, func(string, map[string]any, bool) string) {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "matrix-mcp-test", Version: "test"}, nil)
	registerTools(server, app)
	st, ct := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "matrix-mcp-test-client", Version: "test"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, func(name string, args map[string]any, wantErr bool) string {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError != wantErr {
			t.Fatalf("%s error = %v, want %v, content: %v", name, res.IsError, wantErr, res.Content)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}
}

// TestEventRoomCheck covers the room check for fetched events without exclusions:
// a foreign room_id is rejected and a missing one is accepted.
func TestEventRoomCheck(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	cli, err := mautrix.NewClient("https://example.test", "@me:example.test", "synthetic-token")
	if err != nil {
		t.Fatal(err)
	}
	cli.StateStore = mautrix.NewMemoryStateStore()
	message := func(roomID, eventID, body string) string {
		return `{"type":"m.room.message","room_id":"` + roomID + `","event_id":"` + eventID + `","sender":"@alice:example.test",
			"origin_server_ts":1,"content":{"msgtype":"m.text","body":"` + body + `"}}`
	}
	cli.Client.Transport = roomPolicyTransport(func(req *http.Request) (*http.Response, error) {
		var body string
		switch strings.TrimPrefix(req.URL.Path, "/_matrix/client/v3/") {
		case "rooms/!allowed:example.test/state":
			body = `[{"type":"m.room.member","state_key":"@me:example.test","content":{"membership":"join"}}]`
		case "rooms/!allowed:example.test/event/$foreign":
			body = message("!other:example.test", "$foreign", "foreign text")
		case "rooms/!allowed:example.test/event/$noroom":
			body = message("", "$noroom", "no room text")
		case "rooms/!allowed:example.test/context/$foreign":
			body = `{"event":` + message("!other:example.test", "$foreign", "foreign context") + `}`
		case "rooms/!allowed:example.test/context/$noroom":
			body = `{"event":` + message("", "$noroom", "roomless context") + `}`
		default:
			t.Errorf("unexpected Matrix call: %s %s", req.Method, req.URL)
			return nil, fmt.Errorf("unexpected Matrix request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": {"application/json"}}}, nil
	})
	app := &App{store: testStore(t), cli: cli, log: zerolog.Nop(), waiters: map[int]*waiter{}}
	app.rooms = NewRoomCache(app)
	app.ready.Store(true)
	_, call := connectTestTools(ctx, t, app)

	if got := call("get_message_context", map[string]any{"room": allowedRoom, "message_id": "$foreign"}, true); !strings.Contains(got, errEventRoomMismatch.Error()) {
		t.Fatalf("get_message_context with a foreign event: %s", got)
	}
	if got := call("download_media", map[string]any{"room": allowedRoom, "message_id": "$foreign"}, true); !strings.Contains(got, errEventRoomMismatch.Error()) {
		t.Fatalf("download_media with a foreign event: %s", got)
	}
	if got := call("get_message_context", map[string]any{"room": allowedRoom, "message_id": "$noroom"}, false); !strings.Contains(got, "roomless context") {
		t.Fatalf("get_message_context without room_id: %s", got)
	}
	// A text message has no attachment, so the room check must pass and the media check fail.
	if got := call("download_media", map[string]any{"room": allowedRoom, "message_id": "$noroom"}, true); strings.Contains(got, errEventRoomMismatch.Error()) {
		t.Fatalf("download_media rejected an event without room_id: %s", got)
	}
}

func TestBridgeNamespaces(t *testing.T) {
	app := &App{cfg: Config{ExcludedRoomIDs: roomExclusions{excludedRoom: {}}}}
	for _, user := range []id.UserID{"@meta_1:example.test", "@facebook_1:example.test", "@_discord_1:example.test", "@Telegram_1:example.test", "@irc_nick:example.test"} {
		if err := app.checkInvitees([]id.UserID{user}); err == nil {
			t.Errorf("bridge user %s was allowed", user)
		}
	}
	for _, alias := range []id.RoomAlias{"#_discord_1_2:example.test", "#meta_1:example.test", "#irc_#chan:example.test"} {
		if err := app.checkRoomAlias(alias); err == nil {
			t.Errorf("bridge alias %s was allowed", alias)
		}
	}
	if err := app.checkInvitees([]id.UserID{"@bob:example.test", "@metadata:example.test"}); err != nil {
		t.Errorf("ordinary users were blocked: %v", err)
	}
	if err := app.checkRoomAlias("#general:example.test"); err != nil {
		t.Errorf("ordinary alias was blocked: %v", err)
	}
}

func TestCachedBridgeAlias(t *testing.T) {
	ctx := context.Background()
	app := &App{cfg: Config{ExcludedRoomIDs: roomExclusions{excludedRoom: {}}}, store: testStore(t), log: zerolog.Nop()}
	cli, err := mautrix.NewClient("https://example.test", "@me:example.test", "synthetic-token")
	if err != nil {
		t.Fatal(err)
	}
	cli.Client.Transport = roomPolicyTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/_matrix/client/v3/rooms/!unique:example.test/aliases" {
			t.Fatalf("unexpected alias lookup: %s", req.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"aliases":["#unrelated:example.test"]}`)), Header: http.Header{}}, nil
	})
	app.cli = cli
	app.rooms = NewRoomCache(app)
	for roomID, info := range map[id.RoomID]*RoomInfo{
		"!family:example.test":   {Alias: "#whatsapp_family:example.test", joined: true},
		"!impostor:example.test": {Alias: "#whatsapp_family:example.test", joined: true},
		"!left:example.test":     {Alias: "#whatsapp_left:example.test"},
		"!unique:example.test":   {Alias: "#whatsapp_unique:example.test", joined: true},
		excludedRoom:             {Alias: "#whatsapp_private:example.test", joined: true},
	} {
		info.ID = roomID
		app.rooms.rooms[roomID] = info
	}
	for alias, want := range map[string]string{
		"#whatsapp_family:example.test":  "2 joined rooms claim",
		"#whatsapp_unique:example.test":  "pass the room ID",
		"#whatsapp_left:example.test":    "pass the room ID",
		"#whatsapp_private:example.test": "pass the room ID",
	} {
		if target, err := app.resolveRoomTarget(ctx, alias); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s resolved to %v, %v; want error containing %q", alias, target, err, want)
		}
	}
}

func TestUnderscoreBridgeUsers(t *testing.T) {
	app := &App{}
	if network, isBot := networkOf("@_discord_bot:example.test"); network != "discord" || !isBot || !app.isBridgeBot("@_discord_bot:example.test") {
		t.Fatalf("@_discord_bot = %q, %v", network, isBot)
	}
	if network, isBot := networkOf("@_discord_123:example.test"); network != "discord" || isBot {
		t.Fatalf("@_discord_123 = %q, %v", network, isBot)
	}
	if !app.isBridgeBot("@_metabot:example.test") || app.isBridgeBot("@_discord_123:example.test") {
		t.Fatal("bridge bot detection should ignore leading underscores and skip ghosts")
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type roomPolicyTransport func(*http.Request) (*http.Response, error)

func (f roomPolicyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestRoomExclusionsMCP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	s := testStore(t)
	s.exclusions = roomExclusions{excludedRoom: {}}
	cli, err := mautrix.NewClient("https://example.test", "@me:example.test", "synthetic-token")
	if err != nil {
		t.Fatal(err)
	}
	stateStore := mautrix.NewMemoryStateStore()
	cli.StateStore = stateStore
	var writes, invites atomic.Int32
	var portal, encrypted, newMember atomic.Bool
	portal.Store(true)
	cli.Client.Transport = roomPolicyTransport(func(req *http.Request) (*http.Response, error) {
		const prefix = "/_matrix/client/v3/"
		path := strings.TrimPrefix(req.URL.Path, prefix)
		var body string
		switch {
		case path == "joined_rooms":
			body = `{"joined_rooms":["!allowed:example.test","!excluded:example.test","!ghosts:example.test","!upgraded:example.test"]}`
		case path == "rooms/!upgraded:example.test/state":
			body = `[{"type":"m.room.create","state_key":"","content":{"predecessor":{"room_id":"!excluded:example.test"}}},
				{"type":"m.room.member","state_key":"@me:example.test","content":{"membership":"join"}}]`
		case path == "rooms/!allowed:example.test/event/$foreign":
			body = `{"type":"m.room.message","room_id":"!excluded:example.test","event_id":"$foreign","sender":"@alice:example.test",
				"origin_server_ts":1,"content":{"msgtype":"m.image","body":"secret.png","url":"mxc://example.test/secret"}}`
		case path == "rooms/!allowed:example.test/context/$foreign":
			body = `{"event":{"type":"m.room.message","room_id":"!excluded:example.test","event_id":"$foreign","sender":"@alice:example.test",
				"origin_server_ts":1,"content":{"msgtype":"m.text","body":"excluded context"}}}`
		case path == "rooms/!allowed:example.test/context/$after":
			body = `{"event":{"type":"m.room.message","room_id":"!allowed:example.test","event_id":"$history","sender":"@alice:example.test",
				"origin_server_ts":1,"content":{"msgtype":"m.text","body":"allowed context"}},
				"events_after":[{"type":"m.room.message","room_id":"!excluded:example.test","event_id":"$foreign","sender":"@alice:example.test",
				"origin_server_ts":2,"content":{"msgtype":"m.text","body":"excluded context"}}]}`
		case path == "rooms/!allowed:example.test/context/$history":
			body = `{"event":{"type":"m.room.message","room_id":"!allowed:example.test","event_id":"$history","sender":"@alice:example.test",
				"origin_server_ts":1,"content":{"msgtype":"m.text","body":"allowed context"}}}`
		case path == "rooms/!ghosts:example.test/aliases":
			body = `{"aliases":["#whatsapp_group:example.test"]}`
		case path == "rooms/!ghosts:example.test/state":
			// A group chat with a bridge ghost but no bridge bot or portal state.
			body = `[{"type":"m.room.name","state_key":"","content":{"name":"Ghost group"}},
				{"type":"m.room.canonical_alias","state_key":"","content":{"alias":"#whatsapp_group:example.test"}},
				{"type":"m.room.member","state_key":"@me:example.test","content":{"membership":"join"}},
				{"type":"m.room.member","state_key":"@whatsapp_123:example.test","content":{"membership":"join"}}]`
		case path == "rooms/!ghosts:example.test/joined_members" || path == "rooms/!allowed:example.test/joined_members":
			body = `{"joined":{}}`
		case req.Method == http.MethodPut && strings.HasPrefix(path, "rooms/!ghosts:example.test/send/m.room.message/"):
			writes.Add(1)
			body = `{"event_id":"$ghost-sent"}`
		case req.Method == http.MethodPost && path == "rooms/!allowed:example.test/invite":
			invites.Add(1)
			body = `{}`
		case path == "rooms/!allowed:example.test/state":
			body = `[{"type":"m.room.name","state_key":"","content":{"name":"Allowed chat"}},
				{"type":"m.room.member","room_id":"!allowed:example.test","state_key":"@me:example.test","content":{"membership":"join"}},
				{"type":"m.room.member","room_id":"!allowed:example.test","state_key":"@slackbot:example.test","content":{"membership":"join"}}`
			if portal.Load() {
				body += `,{"type":"m.bridge","state_key":"portal","sender":"@slackbot:example.test","content":{
					"bridgebot":"@slackbot:example.test","channel":{"id":"fixture"}}}`
			}
			if encrypted.Load() {
				body += `,{"type":"m.room.encryption","state_key":"","content":{"algorithm":"m.megolm.v1.aes-sha2"}}`
			}
			if newMember.Load() {
				body += `,{"type":"m.room.member","room_id":"!allowed:example.test","state_key":"@new:example.test","content":{"membership":"invite"}}`
			}
			body += "]"
		case path == "directory/room/#private:example.test":
			body = `{"room_id":"!excluded:example.test","servers":["example.test"]}`
		case path == "directory/room/#allowed:example.test":
			body = `{"room_id":"!allowed:example.test","servers":["example.test"]}`
		case path == "rooms/!allowed:example.test/messages":
			body = `{"chunk":[{"type":"m.room.message","event_id":"$history","sender":"@alice:example.test",
				"origin_server_ts":12345,"content":{"msgtype":"m.text","body":"allowed history"}}]}`
		case req.Method == http.MethodPut && strings.HasPrefix(path, "rooms/!allowed:example.test/send/m.room.message/"):
			writes.Add(1)
			body = `{"event_id":"$sent"}`
		case req.Method == http.MethodPost && path == "join/!ghosts:example.test" && len(req.URL.Query()["via"]) == 0:
			body = `{"room_id":"!ghosts:example.test"}`
		case req.Method == http.MethodPost && path == "join/!allowed:example.test" && req.URL.Query().Get("via") == "example.test":
			body = `{"room_id":"!allowed:example.test"}`
		default:
			t.Errorf("unexpected Matrix call: %s %s", req.Method, req.URL)
			return nil, fmt.Errorf("unexpected Matrix request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": {"application/json"}}}, nil
	})
	logs := &lockedBuffer{}
	app := &App{cfg: Config{ExcludedRoomIDs: s.exclusions, BackfillPerRoom: 1, BridgeCommandPrefixes: []string{"/bridge"}}, store: s, cli: cli, log: zerolog.New(logs), waiters: map[int]*waiter{}}
	app.rooms = NewRoomCache(app)
	app.rooms.LoadAll(ctx)
	if _, err := app.rooms.load(ctx, "!upgraded:example.test", false); err != nil {
		t.Fatal(err)
	}
	if got := logs.String(); strings.Count(got, "!upgraded:example.test") != 1 || !strings.Contains(got, "EXCLUDED_ROOM_IDS") {
		t.Fatalf("want one warning for a room upgraded from an excluded room: %s", got)
	}
	app.rooms.AddInvite(excludedRoom)
	app.ready.Store(true)
	session, call := connectTestTools(ctx, t, app)

	for _, ref := range []string{excludedRoom.String(), "#private:example.test", "Private chat"} {
		for _, action := range []string{"get_room", "read_messages", "join_room", "leave_room", "backfill_room", "wait_for_messages"} {
			call(action, map[string]any{"room": ref}, true)
		}
		call("send_message", map[string]any{"room": ref, "text": "never sent"}, true)
		call("send_file", map[string]any{"room": ref, "base64_data": "eA=="}, true)
		call("download_media", map[string]any{"room": ref, "message_id": "$excluded"}, true)
	}
	call("download_media", map[string]any{"room": allowedRoom, "message_id": "$raw", "event": map[string]any{"room_id": allowedRoom}}, true)
	// Events returned for a permitted room must actually belong to it.
	if got := call("download_media", map[string]any{"room": allowedRoom, "message_id": "$foreign"}, true); !strings.Contains(got, errEventRoomMismatch.Error()) {
		t.Fatalf("download_media with a foreign event: %s", got)
	}
	for _, eventID := range []string{"$foreign", "$after"} {
		if got := call("get_message_context", map[string]any{"room": allowedRoom, "message_id": eventID}, true); strings.Contains(got, "excluded context") {
			t.Fatalf("get_message_context leaked a foreign event: %s", got)
		}
	}
	if got := call("get_message_context", map[string]any{"room": allowedRoom, "message_id": "$history"}, false); !strings.Contains(got, "allowed context") {
		t.Fatalf("get_message_context: %s", got)
	}
	// Bridge-namespace aliases are rejected before any directory lookup or join.
	for _, alias := range []string{"#telegram_123:example.test", "#irc_#chan:example.test", "#WhatsApp_456:example.test", "#_discord_1_2:example.test"} {
		call("join_room", map[string]any{"room": alias}, true)
		if got := call("get_room", map[string]any{"room": alias}, true); !strings.Contains(got, "pass the room ID") {
			t.Fatalf("get_room %s: %s", alias, got)
		}
	}
	// A joined room's bridge alias is verified by room ID; other aliases still use the directory.
	if got := call("get_room", map[string]any{"room": "#whatsapp_group:example.test"}, false); !strings.Contains(got, "!ghosts:example.test") {
		t.Fatalf("get_room by a joined room's alias: %s", got)
	}
	if got := call("get_room", map[string]any{"room": "#allowed:example.test"}, false); !strings.Contains(got, allowedRoom.String()) {
		t.Fatalf("get_room by a plain alias: %s", got)
	}
	for _, name := range []string{"matrix_api", "decrypt_events", "bridge_command"} {
		if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name}); err == nil {
			t.Errorf("restricted tool %s is callable", name)
		}
	}
	if got := call("list_rooms", nil, false); !strings.Contains(got, allowedRoom.String()) || strings.Contains(got, excludedRoom.String()) {
		t.Fatalf("list_rooms: %s", got)
	}
	call("join_room", map[string]any{"room": "#allowed:example.test"}, false)
	if got := call("read_messages", map[string]any{"room": "Allowed chat"}, false); !strings.Contains(got, "allowed history") {
		t.Fatalf("read_messages: %s", got)
	}
	call("send_message", map[string]any{"room": allowedRoom, "text": "hello portal"}, false)
	call("send_message", map[string]any{"room": allowedRoom, "text": "!slack start-chat someone"}, true)
	call("send_message", map[string]any{"room": allowedRoom, "text": "/BrIdGe login"}, true)
	call("edit_message", map[string]any{"room": allowedRoom, "message_id": "$sent", "text": "!slack start-chat someone"}, true)
	call("send_file", map[string]any{"room": allowedRoom, "base64_data": "eA==", "caption": "!slack login"}, true)
	call("send_file", map[string]any{"room": allowedRoom, "base64_data": "eA==", "filename": "!slack login", "caption": "ordinary caption"}, true)

	// Appservices also receive events from rooms that only contain their ghosts.
	call("send_message", map[string]any{"room": "Ghost group", "text": "!wa login"}, true)
	call("send_message", map[string]any{"room": "Ghost group", "text": "> <@whatsapp_123:example.test> hi\n\n!wa login"}, true)
	call("send_message", map[string]any{"room": "Ghost group", "text": "ordinary group message"}, false)
	// A joined room's bridge alias is verified by room ID for sends and joins too.
	call("send_message", map[string]any{"room": "#whatsapp_group:example.test", "text": "sent by alias"}, false)
	if got := call("join_room", map[string]any{"room": "#whatsapp_group:example.test"}, false); !strings.Contains(got, "!ghosts:example.test") {
		t.Fatalf("join_room by a joined room's alias: %s", got)
	}

	// Bridge bots and recognized ghosts can't be invited; other users can.
	for _, user := range []string{"@slackbot:example.test", "@whatsapp_456:example.test", "@metabot:example.test", "@irc_nick:example.test"} {
		call("invite_user", map[string]any{"room": allowedRoom, "user_id": user}, true)
		call("create_room", map[string]any{"name": "new", "invite": []string{"@bob:example.test", user}}, true)
	}
	call("invite_user", map[string]any{"room": allowedRoom, "user_id": "@bob:example.test"}, false)
	if got := invites.Load(); got != 1 {
		t.Fatalf("Matrix invites = %d, want 1", got)
	}

	// The live send check must not write /state results into the crypto state store;
	// /sync owns membership and encryption updates there.
	encrypted.Store(true)
	newMember.Store(true)
	if _, err := app.resolveSendRoom(ctx, allowedRoom.String()); err != nil {
		t.Fatal(err)
	}
	if member, err := stateStore.TryGetMember(ctx, allowedRoom, "@new:example.test"); err != nil || member != nil {
		t.Fatalf("live send check wrote membership to the state store: %v, %v", member, err)
	}

	// A send must refresh the bridge state instead of trusting the prior portal snapshot.
	portal.Store(false)
	call("send_message", map[string]any{"room": allowedRoom, "text": "unprefixed command"}, true)
	call("edit_message", map[string]any{"room": allowedRoom, "message_id": "$sent", "text": "command"}, true)
	call("send_file", map[string]any{"room": allowedRoom, "base64_data": "eA=="}, true)
	if got := writes.Load(); got != 3 {
		t.Fatalf("Matrix sends = %d, want 3", got)
	}

	newEvent := func(room id.RoomID, eventID, body string) *event.Event {
		return &event.Event{RoomID: room, ID: id.EventID(eventID), Timestamp: 23456, Sender: "@alice:example.test", Type: event.EventMessage,
			Content: event.Content{Parsed: &event.MessageEventContent{MsgType: event.MsgText, Body: body}}}
	}
	// Wait through MCP, then dispatch two timeline events as the syncer would.
	done := make(chan string, 1)
	go func() {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "wait_for_messages", Arguments: map[string]any{"timeout_seconds": 4}})
		if err != nil || res.IsError {
			done <- fmt.Sprintf("wait error: %v, %v", res, err)
			return
		}
		done <- res.Content[0].(*mcp.TextContent).Text
	}()
	for {
		app.waitMu.Lock()
		waiting := len(app.waiters) > 0
		app.waitMu.Unlock()
		if waiting {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("wait_for_messages did not register a waiter")
		case <-time.After(time.Millisecond):
		}
	}
	app.onEvent(ctx, newEvent(excludedRoom, "$excluded", "shared excluded live"))
	app.onEvent(ctx, newEvent(allowedRoom, "$allowed", "shared allowed live"))
	if got := <-done; !strings.Contains(got, "allowed live") || strings.Contains(got, "excluded live") {
		t.Fatalf("wait_for_messages: %s", got)
	}
	if got := call("search_messages", map[string]any{"query": "shared"}, false); !strings.Contains(got, "allowed live") || strings.Contains(got, "excluded live") {
		t.Fatalf("search_messages: %s", got)
	}
}
