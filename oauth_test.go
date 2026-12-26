package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

const oauthIssuer = "https://mcp.example.test"
const oauthRedirect = "https://obot.example.test/oauth/mcp/callback"
const testVerifier = "abcdefghijklmnopqrstuvwxyz0123456789-._~ABCDE"

var transactionInput = regexp.MustCompile(`name="transaction" value="([^"]+)"`)

type oauthTestClient struct {
	t       *testing.T
	handler http.Handler
	id      string
}

type testTokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
}

func (c oauthTestClient) request(method, path, body string, headers map[string]string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, oauthIssuer+path, strings.NewReader(body))
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	res := httptest.NewRecorder()
	c.handler.ServeHTTP(res, req)
	return res
}

func (c *oauthTestClient) register() {
	c.t.Helper()
	res := c.request("POST", "/register", `{"client_name":"Obot","redirect_uris":["`+oauthRedirect+`"],"token_endpoint_auth_method":"none"}`, nil, nil)
	var client oauthClient
	if err := json.Unmarshal(res.Body.Bytes(), &client); err != nil || res.Code != http.StatusCreated || client.ID == "" {
		c.t.Fatalf("client registration = %d, %s", res.Code, res.Body)
	}
	c.id = client.ID
}

func (c oauthTestClient) authorizeQuery() url.Values {
	challenge := sha256.Sum256([]byte(testVerifier))
	return url.Values{
		"client_id": {c.id}, "redirect_uri": {oauthRedirect}, "response_type": {"code"}, "state": {"gateway-state"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"},
		"resource": {oauthIssuer + "/mcp"},
	}
}

func (c oauthTestClient) consent() (*http.Cookie, url.Values) {
	c.t.Helper()
	res := c.request("GET", "/authorize?"+c.authorizeQuery().Encode(), "", nil, nil)
	match := transactionInput.FindStringSubmatch(res.Body.String())
	cookies := res.Result().Cookies()
	if res.Code != http.StatusOK || len(match) != 2 || len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly {
		c.t.Fatalf("consent page = %d, %s", res.Code, res.Body)
	}
	return cookies[0], url.Values{"transaction": {match[1]}, "action": {"allow"}, "password": {"correct password"}}
}

func (c oauthTestClient) post(path string, form url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
	return c.request("POST", path, form.Encode(), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, cookie)
}

func (c oauthTestClient) code(user string) string {
	c.t.Helper()
	cookie, form := c.consent()
	form.Set("username", user)
	res := c.post("/authorize", form, cookie)
	location, err := url.Parse(res.Header().Get("Location"))
	if res.Code != http.StatusSeeOther || err != nil || location.Query().Get("code") == "" ||
		location.Query().Get("state") != "gateway-state" || location.Query().Get("iss") != oauthIssuer {
		c.t.Fatalf("authorize = %d, %s, %q", res.Code, res.Body, location)
	}
	return location.Query().Get("code")
}

func (c oauthTestClient) exchangeForm(code string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {c.id},
		"redirect_uri": {oauthRedirect}, "code_verifier": {testVerifier}, "resource": {oauthIssuer + "/mcp"}}
}

func (c oauthTestClient) tokens(res *httptest.ResponseRecorder) testTokens {
	c.t.Helper()
	var response testTokens
	if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil || res.Code != http.StatusOK || response.Access == "" || response.Refresh == "" {
		c.t.Fatalf("token exchange = %d, %s", res.Code, res.Body)
	}
	return response
}

func (c oauthTestClient) refreshForm(token string) url.Values {
	return url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token}, "client_id": {c.id}}
}

func (c oauthTestClient) call(bearer, method, params string) *httptest.ResponseRecorder {
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)
	return c.request("POST", "/mcp", body, map[string]string{
		"Authorization": "Bearer " + bearer, "Content-Type": "application/json",
		"Accept": "application/json, text/event-stream", "MCP-Protocol-Version": "2025-11-25",
	}, nil)
}

func (c oauthTestClient) tool(bearer, name, args string) (string, bool) {
	c.t.Helper()
	res := c.call(bearer, "tools/call", fmt.Sprintf(`{"name":%q,"arguments":%s}`, name, args))
	body := res.Body.String()
	if strings.HasPrefix(body, "event:") {
		_, body, _ = strings.Cut(body, "data: ")
	}
	var reply struct {
		Result *struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string
			}
		}
	}
	err := json.Unmarshal([]byte(body), &reply)
	if res.Code != http.StatusOK || err != nil || reply.Result == nil || len(reply.Result.Content) != 1 {
		c.t.Fatalf("%s = %d, %s", name, res.Code, res.Body)
	}
	return reply.Result.Content[0].Text, reply.Result.IsError
}

func (c oauthTestClient) ready(bearer string) map[string]any {
	c.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, failed := c.tool(bearer, "status", "{}")
		var result map[string]any
		if err := json.Unmarshal([]byte(raw), &result); failed || err != nil {
			c.t.Fatalf("status = %v, %s", failed, raw)
		}
		if result["ready"] == true {
			return result
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.t.Fatal("Matrix sync never became ready")
	return nil
}

func wantHTTP(t *testing.T, res *httptest.ResponseRecorder, status int, contains string) {
	t.Helper()
	if res.Code != status || !strings.Contains(res.Body.String()+res.Header().Get("Location"), contains) {
		t.Fatalf("HTTP %d, body %s, redirect %q. Want %d and %q", res.Code, res.Body, res.Header().Get("Location"), status, contains)
	}
}

func TestOAuthMultiUser(t *testing.T) {
	matrix := newOAuthHomeserver(t)
	db := testDB(t)
	cfg := Config{Homeserver: matrix.server.URL, ServerName: "example.test", PickleKey: "test-pickle", DataDir: t.TempDir(), DeviceName: "Matrix MCP"}
	start := func() (*accounts, oauthTestClient) {
		t.Helper()
		accounts, err := newAccounts(t.Context(), cfg, db, zerolog.Nop())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(accounts.Close)
		oauth, err := NewOAuth(t.Context(), accounts, oauthIssuer)
		if err != nil {
			t.Fatal(err)
		}
		return accounts, oauthTestClient{t: t, handler: oauth.Handler()}
	}
	accounts, client := start()
	wantHTTP(t, client.request("POST", "/mcp", "", map[string]string{
		"Origin": "https://untrusted.example.test", "Sec-Fetch-Site": "cross-site",
	}, nil), http.StatusForbidden, "")
	resp := client.request("POST", "/mcp", "", nil, nil)
	wantHTTP(t, resp, http.StatusUnauthorized, "")
	if !strings.Contains(resp.Header().Get("WWW-Authenticate"), "resource_metadata=\""+oauthIssuer+"/.well-known/oauth-protected-resource/mcp\"") {
		t.Fatal("MCP challenge missing resource discovery")
	}
	wantHTTP(t, client.request("GET", "/.well-known/oauth-protected-resource/mcp", "", nil, nil), 200, oauthIssuer+"/mcp")
	wantHTTP(t, client.request("GET", "/.well-known/oauth-authorization-server", "", nil, nil), 200, oauthIssuer+"/token")
	wantHTTP(t, client.request("GET", "/healthz", "", nil, nil), 200, "ok")
	wantHTTP(t, client.request("POST", "/register", `{"redirect_uris":["http://other.example/cb"]}`, nil, nil), 400, "invalid_redirect_uri")
	client.register()

	bad := client.authorizeQuery()
	bad.Set("redirect_uri", "https://evil.example/callback")
	wantHTTP(t, client.request("GET", "/authorize?"+bad.Encode(), "", nil, nil), 400, "redirect_uri does not match")
	bad = client.authorizeQuery()
	bad.Set("resource", oauthIssuer+"/wrong")
	wantHTTP(t, client.request("GET", "/authorize?"+bad.Encode(), "", nil, nil), 303, "invalid_target")

	cookie, consent := client.consent()
	consent.Set("username", "alice")
	wantHTTP(t, client.post("/authorize", consent, nil), 400, "invalid consent")
	wrongCookie := *cookie
	wrongCookie.Value = randomToken()
	wantHTTP(t, client.post("/authorize", consent, &wrongCookie), 400, "invalid consent")
	consent.Set("password", "wrong")
	wantHTTP(t, client.post("/authorize", consent, cookie), 401, "wrong Matrix")
	wantHTTP(t, client.post("/authorize", consent, cookie), 400, "invalid consent")
	cookie, consent = client.consent()
	consent.Set("action", "deny")
	wantHTTP(t, client.post("/authorize", consent, cookie), 303, "access_denied")
	for _, user := range []string{"guest", "foreign", "mismatch"} {
		cookie, consent := client.consent()
		consent.Set("username", user)
		wantHTTP(t, client.post("/authorize", consent, cookie), 401, "wrong Matrix")
	}

	aliceCode := client.code("alice")
	exchange := client.exchangeForm(aliceCode)
	exchange.Set("resource", "https://other.example/mcp")
	wantHTTP(t, client.post("/token", exchange, nil), 400, "invalid_target")
	exchange = client.exchangeForm(aliceCode)
	exchange.Set("redirect_uri", "https://evil.example/callback")
	wantHTTP(t, client.post("/token", exchange, nil), 400, "invalid_grant")
	exchange = client.exchangeForm(aliceCode)
	exchange.Set("code_verifier", strings.Repeat("x", 43))
	wantHTTP(t, client.post("/token", exchange, nil), 400, "invalid_grant")
	alice := client.tokens(client.post("/token", client.exchangeForm(aliceCode), nil))
	wantHTTP(t, client.post("/token", client.exchangeForm(aliceCode), nil), 400, "invalid_grant")
	var created int64
	if err := db.QueryRow(t.Context(), `SELECT created FROM oauth_clients WHERE client_id = $1`, client.id).Scan(&created); err != nil || created != 0 {
		t.Fatalf("approved OAuth client still pending: %d, %v", created, err)
	}
	bob := client.tokens(client.post("/token", client.exchangeForm(client.code("bob")), nil))
	for _, bearer := range []string{strings.Repeat("a", 43), alice.Refresh, matrix.firstAccess("alice")} {
		wantHTTP(t, client.call(bearer, "tools/list", "{}"), 401, "unauthorized")
	}
	wantHTTP(t, client.call(alice.Access, "tools/list", "{}"), 200, "list_rooms")
	statusA, statusB := client.ready(alice.Access), client.ready(bob.Access)
	if statusA["user_id"] != "@alice:example.test" || statusB["user_id"] != "@bob:example.test" || statusA["device_id"] == statusB["device_id"] {
		t.Fatalf("wrong Matrix identities: %v, %v", statusA, statusB)
	}
	for user, tokens := range map[string]testTokens{"alice": alice, "bob": bob} {
		rooms, failed := client.tool(tokens.Access, "list_rooms", "{}")
		if failed || !strings.Contains(rooms, "!"+user+":example.test") {
			t.Fatalf("%s rooms = %s", user, rooms)
		}
		search, failed := client.tool(tokens.Access, "search_messages", `{"query":"isolation"}`)
		if failed || !strings.Contains(search, user+" isolation") {
			t.Fatalf("%s search = %s", user, search)
		}
		sent, failed := client.tool(tokens.Access, "send_message", fmt.Sprintf(`{"room":"!%s:example.test","text":"hello"}`, user))
		if failed || !strings.Contains(sent, "$sent-"+user) {
			t.Fatalf("%s send = %s", user, sent)
		}
	}

	secondAlice := client.tokens(client.post("/token", client.exchangeForm(client.code("alice")), nil))
	if current := client.ready(secondAlice.Access); current["device_id"] != statusA["device_id"] || matrix.deviceCount("alice") != 1 {
		t.Fatalf("repeat consent failed to reuse Matrix device: %v", current)
	}
	accounts.Close()
	_, restarted := start()
	restarted.id = client.id
	if a, b := restarted.ready(alice.Access), restarted.ready(bob.Access); a["device_id"] != statusA["device_id"] || b["device_id"] != statusB["device_id"] {
		t.Fatalf("restart changed Matrix devices: %v, %v", a, b)
	}
	for user, token := range map[string]string{"alice": alice.Access, "bob": bob.Access} {
		search, failed := restarted.tool(token, "search_messages", `{"query":"isolation"}`)
		if failed || !strings.Contains(search, user+" isolation") {
			t.Fatalf("%s search after restart = %s", user, search)
		}
	}
	matrix.setWhoamiDown(true)
	wantHTTP(t, restarted.call(alice.Access, "tools/list", "{}"), 503, "temporarily unavailable")
	wantHTTP(t, restarted.post("/token", restarted.refreshForm(alice.Refresh), nil), 503, "temporarily_unavailable")
	matrix.setWhoamiDown(false)
	if _, err := db.Exec(t.Context(), `CREATE TRIGGER reject_token_insert BEFORE INSERT ON oauth_tokens BEGIN SELECT RAISE(ABORT, 'fixture failure'); END`); err != nil {
		t.Fatal(err)
	}
	wantHTTP(t, restarted.post("/token", restarted.refreshForm(alice.Refresh), nil), 503, "temporarily_unavailable")
	if _, err := db.Exec(t.Context(), `DROP TRIGGER reject_token_insert`); err != nil {
		t.Fatal(err)
	}

	var refreshed [2]*httptest.ResponseRecorder
	var attempts sync.WaitGroup
	for i := range refreshed {
		attempts.Go(func() { refreshed[i] = restarted.post("/token", restarted.refreshForm(alice.Refresh), nil) })
	}
	attempts.Wait()
	if refreshed[0].Code != 200 {
		refreshed[0], refreshed[1] = refreshed[1], refreshed[0]
	}
	rotated := restarted.tokens(refreshed[0])
	wantHTTP(t, refreshed[1], 400, "invalid_grant")
	wantHTTP(t, restarted.call(rotated.Access, "tools/list", "{}"), 401, "unauthorized")
	wantHTTP(t, restarted.call(alice.Access, "tools/list", "{}"), 401, "unauthorized")
	wantHTTP(t, restarted.call(secondAlice.Access, "tools/list", "{}"), 200, "list_rooms")

	matrix.revoke("alice")
	wantHTTP(t, restarted.call(secondAlice.Access, "tools/list", "{}"), 401, "unauthorized")
	wantHTTP(t, restarted.post("/token", restarted.refreshForm(secondAlice.Refresh), nil), 400, "invalid_grant")
	wantHTTP(t, restarted.call(bob.Access, "tools/list", "{}"), 200, "list_rooms")
	bobRotated := restarted.tokens(restarted.post("/token", restarted.refreshForm(bob.Refresh), nil))
	wantHTTP(t, restarted.call(bobRotated.Access, "tools/list", "{}"), 200, "list_rooms")
	aliceAgain := restarted.tokens(restarted.post("/token", restarted.exchangeForm(restarted.code("alice")), nil))
	if current := restarted.ready(aliceAgain.Access); current["device_id"] == statusA["device_id"] {
		t.Fatalf("reauthorization reused revoked device: %v", current)
	}
}

func TestOAuthRegistrationCapacity(t *testing.T) {
	ctx := t.Context()
	db := testDB(t)
	if _, err := db.Exec(ctx, `CREATE TABLE oauth_clients (client_id TEXT PRIMARY KEY, name TEXT NOT NULL, redirect_uris TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO oauth_clients VALUES ('existing', '', '[]')`); err != nil {
		t.Fatal(err)
	}
	accounts, err := newAccounts(ctx, Config{}, db, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer accounts.Close()
	oauth, err := NewOAuth(ctx, accounts, oauthIssuer)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	if _, err := db.Exec(ctx, `INSERT INTO oauth_clients VALUES ('expired', '', '[]', $1)`, now.Add(-2*registrationTTL).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n < $1)
		INSERT INTO oauth_clients SELECT 'pending-' || n, '', '[]', $2 FROM seq`, maxPendingClients, now.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := oauth.getClient(ctx, "expired"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired registration lookup = %v", err)
	}
	client := oauthTestClient{t: t, handler: oauth.Handler()}
	client.register()
	var pending int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM oauth_clients WHERE created > 0`).Scan(&pending); err != nil || pending != maxPendingClients {
		t.Fatalf("pending registrations = %d, want %d: %v", pending, maxPendingClients, err)
	}
	if _, err := oauth.getClient(ctx, "pending-1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("oldest pending registration lookup = %v", err)
	}
	if _, err := oauth.getClient(ctx, "existing"); err != nil {
		t.Fatalf("existing approved registration lost: %v", err)
	}
}

type oauthHomeserver struct {
	server     *httptest.Server
	mu         sync.Mutex
	sessions   map[string]matrixIdentity
	keys       map[matrixIdentity]mautrix.DeviceKeys
	nextDevice int
	whoamiDown bool
}

func newOAuthHomeserver(t *testing.T) *oauthHomeserver {
	t.Helper()
	hs := &oauthHomeserver{sessions: make(map[string]matrixIdentity), keys: make(map[matrixIdentity]mautrix.DeviceKeys)}
	hs.server = httptest.NewServer(http.HandlerFunc(hs.serveHTTP))
	t.Cleanup(hs.server.Close)
	return hs
}

func (hs *oauthHomeserver) firstAccess(user string) string {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	for token, session := range hs.sessions {
		if session.User == id.UserID("@"+user+":example.test") {
			return token
		}
	}
	return ""
}

func (hs *oauthHomeserver) deviceCount(user string) int {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	count := 0
	for _, session := range hs.sessions {
		if session.User == id.UserID("@"+user+":example.test") {
			count++
		}
	}
	return count
}

func (hs *oauthHomeserver) revoke(user string) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	for token, session := range hs.sessions {
		if session.User == id.UserID("@"+user+":example.test") {
			delete(hs.sessions, token)
		}
	}
}

func (hs *oauthHomeserver) setWhoamiDown(down bool) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	hs.whoamiDown = down
}

func (hs *oauthHomeserver) serveHTTP(w http.ResponseWriter, r *http.Request) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	fail := func(status int, errcode string) { writeJSON(w, status, map[string]string{"errcode": errcode}) }
	if r.URL.Path == "/_matrix/client/v3/login" {
		var login mautrix.ReqLogin
		if err := json.NewDecoder(r.Body).Decode(&login); err != nil || login.Password != "correct password" {
			fail(403, "M_FORBIDDEN")
			return
		}
		user := id.UserID("@" + login.Identifier.User + ":example.test")
		if login.Identifier.User == "foreign" {
			user = "@foreign:elsewhere.test"
		}
		hs.nextDevice++
		device := id.DeviceID(fmt.Sprintf("MCPDEVICE%02d", hs.nextDevice))
		token := randomToken()
		hs.sessions[token] = matrixIdentity{user, device}
		writeJSON(w, 200, mautrix.RespLogin{UserID: user, DeviceID: device, AccessToken: token})
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	session, ok := hs.sessions[token]
	if !ok {
		fail(401, "M_UNKNOWN_TOKEN")
		return
	}
	local, _, _ := session.User.Parse()
	room := "!" + local + ":example.test"
	switch {
	case strings.HasSuffix(r.URL.Path, "/account/whoami"):
		if hs.whoamiDown {
			fail(503, "M_UNKNOWN")
			return
		}
		device := session.Device
		if local == "mismatch" {
			device = "WRONG"
		}
		writeJSON(w, 200, map[string]any{"user_id": session.User, "device_id": device, "is_guest": local == "guest"})
	case strings.HasSuffix(r.URL.Path, "/logout"):
		delete(hs.sessions, token)
		writeJSON(w, 200, map[string]string{})
	case strings.HasSuffix(r.URL.Path, "/keys/query"):
		keys := map[id.UserID]map[id.DeviceID]mautrix.DeviceKeys{}
		if deviceKeys, found := hs.keys[session]; found {
			keys[session.User] = map[id.DeviceID]mautrix.DeviceKeys{session.Device: deviceKeys}
		}
		writeJSON(w, 200, mautrix.RespQueryKeys{DeviceKeys: keys})
	case strings.HasSuffix(r.URL.Path, "/keys/upload"):
		var upload mautrix.ReqUploadKeys
		if err := json.NewDecoder(r.Body).Decode(&upload); err != nil {
			fail(400, "M_BAD_JSON")
			return
		}
		if upload.DeviceKeys != nil {
			hs.keys[session] = *upload.DeviceKeys
		}
		writeJSON(w, 200, map[string]any{"one_time_key_counts": map[string]int{"signed_curve25519": 50}})
	case strings.HasSuffix(r.URL.Path, "/filter"):
		writeJSON(w, 200, map[string]string{"filter_id": "1"})
	case strings.HasSuffix(r.URL.Path, "/sync"):
		if r.URL.Query().Get("since") != "" {
			hs.mu.Unlock()
			select {
			case <-r.Context().Done():
			case <-time.After(100 * time.Millisecond):
			}
			hs.mu.Lock()
		}
		_, _ = fmt.Fprintf(w, `{"next_batch":"next","rooms":{"join":{%q:{"timeline":{"events":[{"type":"m.room.message","event_id":"$indexed","sender":%q,"origin_server_ts":1700000000000,"content":{"msgtype":"m.text","body":%q}}]}}}}}`, room, session.User, local+" isolation")
	case strings.HasSuffix(r.URL.Path, "/joined_rooms"):
		writeJSON(w, 200, map[string][]string{"joined_rooms": {room}})
	case strings.HasSuffix(r.URL.Path, "/rooms/"+room+"/state"):
		writeJSON(w, 200, []any{map[string]any{"type": "m.room.member", "sender": session.User, "state_key": session.User,
			"content": map[string]string{"membership": "join"}}})
	case strings.Contains(r.URL.Path, "/rooms/"+room+"/send/"):
		writeJSON(w, 200, map[string]string{"event_id": "$sent-" + local})
	default:
		fail(404, "M_NOT_FOUND")
	}
}
