package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOAuthFlow(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewUnstartedServer(nil)
	issuer := "http://" + srv.Listener.Addr().String()
	verify := func(_ context.Context, user, pw string) (bool, error) {
		return user == "@me:example.com" && pw == "correct horse battery", nil
	}
	o, err := NewOAuth(ctx, testDB(t), issuer, "@me:example.com", verify)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	o.Register(mux)
	protected := requireAuth(strings.Repeat("s", 32), o, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) }))
	mux.Handle("/mcp", protected)
	srv.Config.Handler = mux
	srv.Start()
	defer srv.Close()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	noRedirect := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// Unauthenticated request points at the resource metadata.
	resp, _ := http.Post(srv.URL+"/mcp", "application/json", nil)
	if resp.StatusCode != 401 || !strings.Contains(resp.Header.Get("WWW-Authenticate"), "resource_metadata=") {
		t.Fatalf("unauthenticated: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}

	// Discovery.
	var meta map[string]any
	resp, _ = http.Get(srv.URL + "/.well-known/oauth-authorization-server")
	_ = json.NewDecoder(resp.Body).Decode(&meta)
	if meta["token_endpoint"] != issuer+"/token" {
		t.Fatalf("metadata: %v", meta)
	}

	// Dynamic client registration.
	if resp, _ := http.Post(srv.URL+"/register", "application/json", strings.NewReader(`{"redirect_uris":["http://evil.example/cb"]}`)); resp.StatusCode != 400 {
		t.Errorf("non-https redirect should be rejected, got %d", resp.StatusCode)
	}
	resp, _ = http.Post(srv.URL+"/register", "application/json", strings.NewReader(`{"client_name":"Test","redirect_uris":["https://client.example/cb"]}`))
	var reg map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&reg)
	clientID, _ := reg["client_id"].(string)
	if resp.StatusCode != 201 || clientID == "" {
		t.Fatalf("register: %d %v", resp.StatusCode, reg)
	}

	verifier := "verifier-verifier-verifier-verifier-verifier"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	authQ := url.Values{"client_id": {clientID}, "redirect_uri": {"https://client.example/cb"}, "response_type": {"code"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "state": {"xyz"}}

	resp, _ = noRedirect.Get(srv.URL + "/authorize?" + authQ.Encode())
	if resp.StatusCode != 200 {
		t.Fatalf("consent page: %d", resp.StatusCode)
	}
	cookies := resp.Cookies()
	_ = resp.Body.Close()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected consent cookies: %v", cookies)
	}
	bad := url.Values{"client_id": {clientID}, "redirect_uri": {"https://other.example/cb"}, "code_challenge": {challenge}, "csrf": {cookies[0].Value}}
	if resp, _ := noRedirect.PostForm(srv.URL+"/authorize", bad); resp.StatusCode != 400 {
		t.Errorf("unregistered redirect_uri should be rejected, got %d", resp.StatusCode)
	}

	form := url.Values{"client_id": {clientID}, "redirect_uri": {"https://client.example/cb"}, "code_challenge": {challenge},
		"code_challenge_method": {"S256"}, "state": {"xyz"}, "action": {"allow"}, "username": {"@me:example.com"}}
	if resp, _ := noRedirect.PostForm(srv.URL+"/authorize", form); resp.StatusCode != 403 {
		t.Errorf("consent without a CSRF value: got %d", resp.StatusCode)
	}
	form.Set("csrf", cookies[0].Value)
	form.Set("password", "wrong")
	if resp, _ := noRedirect.PostForm(srv.URL+"/authorize", form); resp.StatusCode != 401 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("wrong password: got %d with headers %v", resp.StatusCode, resp.Header)
	}
	form.Set("password", "correct horse battery")
	resp, _ = noRedirect.PostForm(srv.URL+"/authorize", form)
	loc, _ := url.Parse(resp.Header.Get("Location"))
	code := loc.Query().Get("code")
	if resp.StatusCode != 302 || code == "" || loc.Query().Get("state") != "xyz" || loc.Host != "client.example" {
		t.Fatalf("authorize: %d %s", resp.StatusCode, loc)
	}

	token := func(v url.Values) (int, map[string]any) {
		resp, _ := http.PostForm(srv.URL+"/token", v)
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	exchange := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID}, "redirect_uri": {"https://client.example/cb"}, "code_verifier": {"wrong-verifier"}}
	if st, _ := token(exchange); st != 400 {
		t.Errorf("wrong PKCE verifier: %d", st)
	}
	// The code is single use, so the failed attempt burned it; get a new one.
	resp, _ = noRedirect.PostForm(srv.URL+"/authorize", form)
	loc, _ = url.Parse(resp.Header.Get("Location"))
	exchange.Set("code", loc.Query().Get("code"))
	exchange.Set("code_verifier", verifier)
	st, tok := token(exchange)
	access, _ := tok["access_token"].(string)
	refresh, _ := tok["refresh_token"].(string)
	if st != 200 || access == "" || refresh == "" {
		t.Fatalf("token exchange: %d %v", st, tok)
	}
	if st, _ := token(exchange); st != 400 {
		t.Errorf("code reuse should fail, got %d", st)
	}

	call := func(bearer string) int {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, _ := http.DefaultClient.Do(req)
		return resp.StatusCode
	}
	if c := call(access); c != 200 {
		t.Errorf("OAuth access token rejected: %d", c)
	}
	if c := call(strings.Repeat("s", 32)); c != 200 {
		t.Errorf("static token rejected: %d", c)
	}
	if c := call("nope"); c != 401 {
		t.Errorf("garbage token accepted: %d", c)
	}

	st, tok2 := token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}})
	if st != 200 || tok2["access_token"] == "" || tok2["refresh_token"] == refresh {
		t.Fatalf("refresh: %d %v", st, tok2)
	}
	if st, _ := token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}}); st != 400 {
		t.Errorf("refresh tokens should rotate, old one still worked: %d", st)
	}
	if c := call(tok2["access_token"].(string)); c != 401 {
		t.Errorf("access token from replayed grant still accepted: %d", c)
	}
	if st, _ := token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok2["refresh_token"].(string)}, "client_id": {clientID}}); st != 400 {
		t.Errorf("replacement refresh token survived replay: %d", st)
	}
}

func TestOAuthUpgradeAndConcurrentRefresh(t *testing.T) {
	ctx := t.Context()
	db := testDB(t)
	for _, query := range []string{
		`CREATE TABLE mcp_oauth_clients (client_id TEXT PRIMARY KEY, name TEXT NOT NULL, redirect_uris TEXT NOT NULL, created INTEGER NOT NULL)`,
		`CREATE TABLE mcp_oauth_tokens (hash TEXT PRIMARY KEY, kind TEXT NOT NULL, client_id TEXT NOT NULL, expires INTEGER NOT NULL)`,
		`INSERT INTO mcp_oauth_clients VALUES ('existing', 'Test', '["https://example.test/callback"]', 1)`,
	} {
		if _, err := db.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	access, refresh := randomToken(), randomToken()
	expires := time.Now().Add(time.Hour).Unix()
	for kind, token := range map[string]string{"access": access, "refresh": refresh} {
		if _, err := db.Exec(ctx, `INSERT INTO mcp_oauth_tokens VALUES ($1, $2, 'existing', $3)`, hashToken(token), kind, expires); err != nil {
			t.Fatal(err)
		}
	}
	o, err := NewOAuth(ctx, db, "https://example.test", "@me:example.test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.getClient(ctx, "existing"); err != nil || !o.ValidAccessToken(ctx, access) {
		t.Fatalf("OAuth upgrade lost an existing registration or token: %v", err)
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {"existing"}}.Encode()
	results := make(chan *httptest.ResponseRecorder, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			r := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(form))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			o.handleToken(w, r)
			results <- w
		}()
	}
	close(start)
	statuses := map[int]int{}
	for range 2 {
		w := <-results
		statuses[w.Code]++
	}
	if statuses[http.StatusOK] != 1 || statuses[http.StatusBadRequest] != 1 {
		t.Fatalf("unexpected concurrent refresh results: %v", statuses)
	}
	var active int
	err = db.QueryRow(ctx, `SELECT count(*) FROM mcp_oauth_tokens WHERE family != '' AND kind IN ('access', 'refresh')`).Scan(&active)
	if err != nil || active != 0 {
		t.Fatalf("revoked grant still has %d active tokens: %v", active, err)
	}
}

func TestOAuthRegistrationCapacity(t *testing.T) {
	ctx := t.Context()
	db := testDB(t)
	o, err := NewOAuth(ctx, db, "https://example.test", "@me:example.test", nil)
	if err != nil {
		t.Fatal(err)
	}
	created := time.Now().Unix()
	if _, err := db.Exec(ctx, `WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n + 1 FROM seq WHERE n < $1)
		INSERT INTO mcp_oauth_clients SELECT 'pending-' || n, '', '[]', $2 FROM seq`, maxPendingClients, created); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO mcp_oauth_clients VALUES ('approved', '', '[]', 0)`); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	o.handleRegister(w, httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(`{"redirect_uris":["https://example.test/callback"]}`)))
	if w.Code != http.StatusCreated {
		t.Fatalf("registration at capacity: %d %s", w.Code, w.Body)
	}
	var pending int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE created > 0`).Scan(&pending); err != nil || pending != maxPendingClients {
		t.Fatalf("pending registrations = %d, want %d: %v", pending, maxPendingClients, err)
	}
	if _, err := o.getClient(ctx, "pending-1"); err != sql.ErrNoRows {
		t.Fatalf("oldest pending registration: %v", err)
	}
	if _, err := o.getClient(ctx, "approved"); err != nil {
		t.Fatalf("approved client was evicted: %v", err)
	}
	w = httptest.NewRecorder()
	o.issueTokens(w, ctx, "pending-1", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("evicted registration issued tokens: %d %s", w.Code, w.Body)
	}
}

func TestRefreshTokenRotationIsAtomic(t *testing.T) {
	ctx, db := t.Context(), testDB(t)
	o, err := NewOAuth(ctx, db, "https://mcp.example.test", "@me:example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	refresh := func(token, client string) (int, string) {
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token}, "client_id": {client}}
		r := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		o.handleToken(w, r)
		var out struct {
			Refresh string `json:"refresh_token"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.Refresh
	}
	w := httptest.NewRecorder()
	o.issueTokens(w, ctx, "client", "")
	var issued struct {
		Refresh string `json:"refresh_token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &issued); err != nil || issued.Refresh == "" {
		t.Fatalf("issue tokens: %v %s", err, w.Body)
	}

	// Another client can neither use nor revoke the token.
	if code, _ := refresh(issued.Refresh, "other"); code != http.StatusBadRequest {
		t.Errorf("another client's refresh: %d", code)
	}
	// When the new pair can't be stored, the old token stays valid.
	if _, err := db.Exec(ctx, `CREATE TRIGGER fail BEFORE INSERT ON mcp_oauth_tokens BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if code, _ := refresh(issued.Refresh, "client"); code != http.StatusInternalServerError {
		t.Errorf("refresh with a failing database: %d", code)
	}
	if _, err := db.Exec(ctx, `DROP TRIGGER fail`); err != nil {
		t.Fatal(err)
	}

	// Of several simultaneous requests, exactly one rotates the token.
	codes := make([]int, 8)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() { codes[i], _ = refresh(issued.Refresh, "client") })
	}
	wg.Wait()
	succeeded := 0
	for _, code := range codes {
		switch code {
		case http.StatusOK:
			succeeded++
		case http.StatusBadRequest:
		default:
			t.Errorf("unexpected status %d", code)
		}
	}
	if succeeded != 1 {
		t.Errorf("%d of %d simultaneous refreshes succeeded, want 1", succeeded, len(codes))
	}
}
