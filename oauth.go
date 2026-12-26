package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.mau.fi/util/dbutil"
)

const (
	accessTokenTTL      = time.Hour
	refreshTokenTTL     = 60 * 24 * time.Hour
	authCodeTTL         = 5 * time.Minute
	consentTTL          = 10 * time.Minute
	registrationTTL     = 24 * time.Hour
	maxPendingClients   = 1024
	maxOAuthPending     = 2048
	maxConcurrentLogins = 8
	oauthScope          = "matrix"
	consentCookie       = "__Host-matrix-mcp-oauth"
)

type OAuth struct {
	db               *dbutil.Database
	accounts         *accounts
	issuer           string
	resource         string
	originProtection *http.CrossOriginProtection
	loginSlots       chan struct{}

	mu      sync.Mutex
	pending map[string]consentRequest
	codes   map[string]authCode
}

type authRequest struct {
	ClientID, ClientName                        string
	RedirectURI, RedirectHost, State, Challenge string
}

type consentRequest struct {
	authRequest
	browserHash string
	expires     time.Time
}

type authCode struct {
	authRequest
	identity matrixIdentity
	expires  time.Time
}

type oauthClient struct {
	ID           string   `json:"client_id"`
	Name         string   `json:"client_name,omitempty"`
	RedirectURIs []string `json:"redirect_uris"`
}

type oauthToken struct {
	matrixIdentity
	grant, clientID, resource string
	expires                   int64
	used                      bool
}

var errInvalidGrant = errors.New("invalid OAuth grant")

func NewOAuth(ctx context.Context, accounts *accounts, issuer string) (*OAuth, error) {
	if !validIssuerURL(issuer) {
		return nil, errors.New("invalid OAuth issuer origin")
	}
	originProtection := http.NewCrossOriginProtection()
	if err := originProtection.AddTrustedOrigin(issuer); err != nil {
		return nil, err
	}
	db := accounts.db
	err := db.DoTxn(ctx, nil, func(ctx context.Context) error {
		for _, query := range []string{
			`CREATE TABLE IF NOT EXISTS oauth_clients (
				client_id TEXT PRIMARY KEY, name TEXT NOT NULL, redirect_uris TEXT NOT NULL, created INTEGER NOT NULL DEFAULT 0
			)`,
			`CREATE TABLE IF NOT EXISTS oauth_tokens (
				hash TEXT PRIMARY KEY, kind TEXT NOT NULL, grant_id TEXT NOT NULL, client_id TEXT NOT NULL,
				user_id TEXT NOT NULL, device_id TEXT NOT NULL, resource TEXT NOT NULL, expires INTEGER NOT NULL,
				used INTEGER NOT NULL DEFAULT 0
			)`,
			`CREATE INDEX IF NOT EXISTS oauth_grant_tokens ON oauth_tokens(grant_id)`,
			`CREATE INDEX IF NOT EXISTS oauth_device_tokens ON oauth_tokens(user_id, device_id)`,
			`CREATE INDEX IF NOT EXISTS oauth_token_expiry ON oauth_tokens(expires)`,
		} {
			if _, err := db.Exec(ctx, query); err != nil {
				return err
			}
		}
		var hasCreated bool
		if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pragma_table_info('oauth_clients') WHERE name = 'created')`).Scan(&hasCreated); err != nil {
			return err
		}
		if !hasCreated {
			if _, err := db.Exec(ctx, `ALTER TABLE oauth_clients ADD COLUMN created INTEGER NOT NULL DEFAULT 0`); err != nil {
				return err
			}
		}
		_, err := db.Exec(ctx, `CREATE INDEX IF NOT EXISTS oauth_pending_clients ON oauth_clients(created) WHERE created > 0`)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &OAuth{db: db, accounts: accounts, issuer: issuer, resource: issuer + "/mcp",
		originProtection: originProtection, loginSlots: make(chan struct{}, maxConcurrentLogins),
		pending: make(map[string]consentRequest), codes: make(map[string]authCode)}, nil
}

func randomToken() string {
	var bytes [32]byte
	rand.Read(bytes[:])
	return base64.RawURLEncoding.EncodeToString(bytes[:])
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (o *OAuth) resourceMetadataURL() string {
	return o.issuer + "/.well-known/oauth-protected-resource/mcp"
}

func (o *OAuth) Handler() http.Handler {
	mux := http.NewServeMux()
	resourceMeta := func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"resource":                 o.resource,
			"authorization_servers":    []string{o.issuer},
			"bearer_methods_supported": []string{"header"},
			"scopes_supported":         []string{oauthScope},
			"resource_name":            "Matrix MCP",
		})
	}
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", resourceMeta)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", resourceMeta)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                 o.issuer,
			"authorization_endpoint": o.issuer + "/authorize",
			"authorization_response_iss_parameter_supported": true,
			"token_endpoint":                        o.issuer + "/token",
			"registration_endpoint":                 o.issuer + "/register",
			"response_types_supported":              []string{"code"},
			"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"none"},
			"scopes_supported":                      []string{oauthScope},
		})
	})
	mux.HandleFunc("POST /register", o.handleRegister)
	mux.HandleFunc("GET /authorize", o.handleAuthorizeForm)
	mux.HandleFunc("POST /authorize", o.handleAuthorizeSubmit)
	mux.HandleFunc("POST /token", o.handleToken)
	mux.Handle("/mcp", o.originProtection.Handler(http.HandlerFunc(o.serveMCP)))
	if o.accounts.cfg.toolAvailable("create_upload") {
		o.accounts.uploads.Register(mux)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		var ready int
		if err := o.db.QueryRow(r.Context(), "SELECT 1").Scan(&ready); err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

func validRedirectURI(raw string, applicationType string) bool {
	u, err := url.Parse(raw)
	if err != nil || !publicHTTPURL(u) || strings.Contains(raw, "#") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return u.Scheme == "https" || applicationType == "native" && (host == "localhost" || host == "127.0.0.1" || host == "::1")
}

func validIssuerURL(raw string) bool {
	if !validRedirectURI(raw, "native") || strings.ContainsAny(raw, "\"\\") {
		return false
	}
	u, _ := url.Parse(raw)
	return u.Path == "" && !u.ForceQuery && u.RawQuery == ""
}

func (o *OAuth) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name            string   `json:"client_name"`
		RedirectURIs    []string `json:"redirect_uris"`
		ApplicationType string   `json:"application_type"`
		AuthMethod      string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON")
		return
	}
	if req.AuthMethod != "" && req.AuthMethod != "none" ||
		req.ApplicationType != "" && req.ApplicationType != "web" && req.ApplicationType != "native" {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "public web or native clients only")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 10 {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "1 to 10 redirect_uris required")
		return
	}
	for _, uri := range req.RedirectURIs {
		if !validRedirectURI(uri, req.ApplicationType) {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect URIs must use HTTPS or native loopback HTTP")
			return
		}
	}
	client := oauthClient{ID: randomToken(), Name: req.Name[:min(200, len(req.Name))], RedirectURIs: req.RedirectURIs}
	uris, _ := json.Marshal(client.RedirectURIs)
	now := time.Now()
	err := o.db.DoTxn(r.Context(), nil, func(ctx context.Context) error {
		if _, err := o.db.Exec(ctx, `DELETE FROM oauth_clients WHERE created > 0 AND created < $1`, now.Add(-registrationTTL).Unix()); err != nil {
			return err
		}
		var pending int
		if err := o.db.QueryRow(ctx, `SELECT count(*) FROM oauth_clients WHERE created > 0`).Scan(&pending); err != nil {
			return err
		}
		if pending >= maxPendingClients {
			if _, err := o.db.Exec(ctx, `DELETE FROM oauth_clients WHERE rowid IN
				(SELECT rowid FROM oauth_clients WHERE created > 0 ORDER BY created, rowid LIMIT $1)`,
				pending-maxPendingClients+1); err != nil {
				return err
			}
		}
		_, err := o.db.Exec(ctx, `INSERT INTO oauth_clients (client_id, name, redirect_uris, created) VALUES ($1, $2, $3, $4)`,
			client.ID, client.Name, string(uris), now.Unix())
		return err
	})
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", "could not register client")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  client.ID,
		"client_name":                client.Name,
		"redirect_uris":              client.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
		"client_id_issued_at":        now.Unix(),
	})
}

func (o *OAuth) getClient(ctx context.Context, clientID string) (oauthClient, error) {
	var client oauthClient
	var uris string
	err := o.db.QueryRow(ctx, `SELECT client_id, name, redirect_uris FROM oauth_clients
		WHERE client_id = $1 AND (created = 0 OR created >= $2)`, clientID, time.Now().Add(-registrationTTL).Unix()).
		Scan(&client.ID, &client.Name, &uris)
	if err == nil {
		err = json.Unmarshal([]byte(uris), &client.RedirectURIs)
	}
	return client, err
}

func duplicateParameters(values url.Values) bool {
	for _, entries := range values {
		if len(entries) != 1 {
			return true
		}
	}
	return false
}

func (o *OAuth) redirect(w http.ResponseWriter, r *http.Request, request authRequest, values url.Values) {
	target, _ := url.Parse(request.RedirectURI)
	query := target.Query()
	for key, entries := range values {
		query[key] = entries
	}
	if request.State != "" {
		query.Set("state", request.State)
	}
	query.Set("iss", o.issuer)
	target.RawQuery = query.Encode()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, target.String(), http.StatusSeeOther)
}

func (o *OAuth) redirectError(w http.ResponseWriter, r *http.Request, request authRequest, code string) {
	o.redirect(w, r, request, url.Values{"error": {code}})
}

func (o *OAuth) handleAuthorizeForm(w http.ResponseWriter, r *http.Request) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || duplicateParameters(values) {
		http.Error(w, "invalid authorization request", http.StatusBadRequest)
		return
	}
	client, err := o.getClient(r.Context(), values.Get("client_id"))
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "unknown OAuth client", http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, "could not look up OAuth client", http.StatusServiceUnavailable)
		return
	}
	redirect := values.Get("redirect_uri")
	var target *url.URL
	for _, registered := range client.RedirectURIs {
		if redirect == registered {
			target, _ = url.Parse(redirect)
			break
		}
	}
	if target == nil {
		http.Error(w, "redirect_uri does not match the registered client", http.StatusBadRequest)
		return
	}
	request := authRequest{ClientID: client.ID, ClientName: client.Name, RedirectURI: redirect, RedirectHost: target.Host,
		State: values.Get("state"), Challenge: values.Get("code_challenge")}
	challenge, err := base64.RawURLEncoding.Strict().DecodeString(request.Challenge)
	scope := strings.TrimSpace(values.Get("scope"))
	switch {
	case values.Get("response_type") != "code":
		o.redirectError(w, r, request, "unsupported_response_type")
	case values.Get("code_challenge_method") != "S256" || err != nil || len(challenge) != sha256.Size:
		o.redirectError(w, r, request, "invalid_request")
	case values.Get("resource") != o.resource:
		o.redirectError(w, r, request, "invalid_target")
	case scope != "" && scope != oauthScope:
		o.redirectError(w, r, request, "invalid_scope")
	default:
		var browser string
		name, secure := o.consentCookie()
		if cookie, err := r.Cookie(name); err == nil && len(cookie.Value) == 43 {
			browser = cookie.Value
		} else {
			browser = randomToken()
		}
		http.SetCookie(w, &http.Cookie{Name: name, Value: browser, Path: "/", Secure: secure, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: int(consentTTL.Seconds())})
		o.consent(w, request, browser, http.StatusOK, "")
	}
}

func (o *OAuth) consentCookie() (name string, secure bool) {
	if strings.HasPrefix(o.issuer, "https://") {
		return consentCookie, true
	}
	return "matrix-mcp-oauth", false
}

func (o *OAuth) consent(w http.ResponseWriter, request authRequest, browser string, status int, message string) {
	transaction := randomToken()
	now := time.Now()
	o.mu.Lock()
	for key, entry := range o.pending {
		if !now.Before(entry.expires) {
			delete(o.pending, key)
		}
	}
	full := len(o.pending) >= maxOAuthPending
	if !full {
		o.pending[hashToken(transaction)] = consentRequest{request, hashToken(browser), now.Add(consentTTL)}
	}
	o.mu.Unlock()
	if full {
		http.Error(w, "too many pending sign-ins", http.StatusServiceUnavailable)
		return
	}
	renderConsent(w, status, request, transaction, message)
}

func (o *OAuth) handleAuthorizeSubmit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	name, _ := o.consentCookie()
	browser, cookieErr := r.Cookie(name)
	if err := r.ParseForm(); err != nil || cookieErr != nil || duplicateParameters(r.PostForm) {
		http.Error(w, "invalid consent or expired sign-in", http.StatusBadRequest)
		return
	}
	key := hashToken(r.PostForm.Get("transaction"))
	o.mu.Lock()
	pending, ok := o.pending[key]
	authorizedBrowser := ok && time.Now().Before(pending.expires) &&
		subtle.ConstantTimeCompare([]byte(pending.browserHash), []byte(hashToken(browser.Value))) == 1
	if authorizedBrowser {
		delete(o.pending, key)
	}
	o.mu.Unlock()
	if !authorizedBrowser {
		http.Error(w, "invalid consent or expired sign-in", http.StatusBadRequest)
		return
	}
	switch r.PostForm.Get("action") {
	case "deny":
		o.redirectError(w, r, pending.authRequest, "access_denied")
		return
	case "allow":
	default:
		http.Error(w, "invalid consent decision", http.StatusBadRequest)
		return
	}
	if _, err := o.getClient(r.Context(), pending.ClientID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			o.redirectError(w, r, pending.authRequest, "invalid_client")
		} else {
			o.redirectError(w, r, pending.authRequest, "temporarily_unavailable")
		}
		return
	}
	select {
	case o.loginSlots <- struct{}{}:
		defer func() { <-o.loginSlots }()
	default:
		w.Header().Set("Retry-After", "5")
		o.consent(w, pending.authRequest, browser.Value, http.StatusTooManyRequests, "Too many sign-ins in progress. Try again shortly.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 50*time.Second)
	defer cancel()
	identity, err := o.accounts.authorize(ctx, strings.TrimSpace(r.PostForm.Get("username")),
		r.PostForm.Get("password"), strings.TrimSpace(r.PostForm.Get("recovery_key")))
	switch {
	case errors.Is(err, errInvalidLogin):
		o.consent(w, pending.authRequest, browser.Value, http.StatusUnauthorized, errInvalidLogin.Error())
		return
	case errors.Is(err, errLoginLimited):
		o.consent(w, pending.authRequest, browser.Value, http.StatusTooManyRequests, errLoginLimited.Error())
		return
	case err != nil:
		o.accounts.log.Warn().Msg("Matrix OAuth sign-in unavailable")
		o.consent(w, pending.authRequest, browser.Value, http.StatusServiceUnavailable, "Matrix sign-in is temporarily unavailable.")
		return
	}
	code := randomToken()
	now := time.Now()
	o.mu.Lock()
	for key, entry := range o.codes {
		if !now.Before(entry.expires) {
			delete(o.codes, key)
		}
	}
	full := len(o.codes) >= maxOAuthPending
	if !full {
		o.codes[hashToken(code)] = authCode{pending.authRequest, identity, now.Add(authCodeTTL)}
	}
	o.mu.Unlock()
	if full {
		o.redirectError(w, r, pending.authRequest, "temporarily_unavailable")
		return
	}
	o.redirect(w, r, pending.authRequest, url.Values{"code": {code}})
}

func (o *OAuth) handleToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil || duplicateParameters(r.PostForm) {
		oauthError(w, http.StatusBadRequest, "invalid_request", "invalid token request")
		return
	}
	form := r.PostForm
	clientID := form.Get("client_id")
	if clientID == "" {
		clientID, _, _ = r.BasicAuth()
	}
	requestedResource := form.Get("resource")
	var access, refresh string
	var err error
	switch form.Get("grant_type") {
	case "authorization_code":
		if requestedResource != o.resource {
			oauthError(w, http.StatusBadRequest, "invalid_target", "resource must identify this MCP endpoint")
			return
		}
		access, refresh, err = o.exchangeCode(r.Context(), clientID, form)
	case "refresh_token":
		// If omitted, refresh retains the issued audience under RFC 8707.
		if requestedResource != "" && requestedResource != o.resource {
			oauthError(w, http.StatusBadRequest, "invalid_target", "resource must identify this MCP endpoint")
			return
		}
		if scope := strings.TrimSpace(form.Get("scope")); scope != "" && scope != oauthScope {
			oauthError(w, http.StatusBadRequest, "invalid_scope", "unsupported scope")
			return
		}
		access, refresh, err = o.rotateTokens(r.Context(), clientID, form.Get("refresh_token"))
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "use authorization_code or refresh_token")
		return
	}
	switch {
	case errors.Is(err, errInvalidGrant), errors.Is(err, errSessionRevoked):
		oauthError(w, http.StatusBadRequest, "invalid_grant", "grant is expired, revoked or invalid")
	case err != nil:
		w.Header().Set("Retry-After", "5")
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "could not issue tokens")
	default:
		w.Header().Set("Pragma", "no-cache")
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token": access, "token_type": "Bearer", "expires_in": int(accessTokenTTL.Seconds()),
			"refresh_token": refresh, "scope": oauthScope,
		})
	}
}

func validVerifier(verifier string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	for _, c := range verifier {
		if c < 'a' || c > 'z' {
			if (c < 'A' || c > 'Z') && (c < '0' || c > '9') && !strings.ContainsRune("-._~", c) {
				return false
			}
		}
	}
	return true
}

func (o *OAuth) exchangeCode(ctx context.Context, clientID string, form url.Values) (string, string, error) {
	verifier := form.Get("code_verifier")
	sum := sha256.Sum256([]byte(verifier))
	key := hashToken(form.Get("code"))
	o.mu.Lock()
	code, ok := o.codes[key]
	o.mu.Unlock()
	if !ok || !time.Now().Before(code.expires) || clientID != code.ClientID ||
		form.Get("redirect_uri") != code.RedirectURI || !validVerifier(verifier) ||
		subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(code.Challenge)) != 1 {
		return "", "", errInvalidGrant
	}
	if err := o.accounts.check(ctx, code.identity); err != nil {
		return "", "", err
	}
	o.mu.Lock()
	_, ok = o.codes[key]
	delete(o.codes, key)
	o.mu.Unlock()
	if !ok || !time.Now().Before(code.expires) {
		return "", "", errInvalidGrant
	}
	token := oauthToken{matrixIdentity: code.identity, grant: randomToken(), clientID: clientID, resource: o.resource}
	access, refresh := randomToken(), randomToken()
	err := o.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		result, err := o.db.Exec(ctx, `UPDATE oauth_clients SET created = 0
			WHERE client_id = $1 AND (created = 0 OR created >= $2)`, clientID, time.Now().Add(-registrationTTL).Unix())
		if err != nil {
			return err
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if updated != 1 {
			return errInvalidGrant
		}
		return o.insertTokens(ctx, token, access, refresh)
	})
	return access, refresh, err
}

func (o *OAuth) loadToken(ctx context.Context, hash, kind string) (oauthToken, error) {
	var token oauthToken
	err := o.db.QueryRow(ctx, `SELECT grant_id, client_id, user_id, device_id, resource, expires, used
		FROM oauth_tokens WHERE hash = $1 AND kind = $2`, hash, kind).
		Scan(&token.grant, &token.clientID, &token.User, &token.Device, &token.resource, &token.expires, &token.used)
	if errors.Is(err, sql.ErrNoRows) {
		err = errInvalidGrant
	}
	return token, err
}

func (o *OAuth) rotateTokens(ctx context.Context, clientID, refreshToken string) (string, string, error) {
	hash := hashToken(refreshToken)
	token, err := o.loadToken(ctx, hash, "refresh")
	if err != nil {
		return "", "", err
	}
	if token.clientID != clientID || token.resource != o.resource || time.Now().Unix() >= token.expires {
		return "", "", errInvalidGrant
	}
	if !token.used {
		if err := o.accounts.check(ctx, token.matrixIdentity); err != nil {
			return "", "", err
		}
	}
	access, refresh := randomToken(), randomToken()
	replayed := false
	err = o.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		current, err := o.loadToken(ctx, hash, "refresh")
		if err != nil {
			return err
		}
		if time.Now().Unix() >= current.expires {
			return errInvalidGrant
		}
		if current.used {
			replayed = true
			_, err := o.db.Exec(ctx, `DELETE FROM oauth_tokens WHERE grant_id = $1`, current.grant)
			return err
		}
		if _, err := o.db.Exec(ctx, `UPDATE oauth_tokens SET used = 1 WHERE hash = $1`, hash); err != nil {
			return err
		}
		return o.insertTokens(ctx, current, access, refresh)
	})
	if err == nil && replayed {
		err = errInvalidGrant
	}
	return access, refresh, err
}

func (o *OAuth) insertTokens(ctx context.Context, token oauthToken, access, refresh string) error {
	var active bool
	if err := o.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM matrix_sessions WHERE user_id = $1 AND device_id = $2)`,
		token.User, token.Device).Scan(&active); err != nil {
		return err
	}
	if !active {
		return errInvalidGrant
	}
	now := time.Now()
	if _, err := o.db.Exec(ctx, `DELETE FROM oauth_tokens WHERE expires <= $1`, now.Unix()); err != nil {
		return err
	}
	_, err := o.db.Exec(ctx, `INSERT INTO oauth_tokens (hash, kind, grant_id, client_id, user_id, device_id, resource, expires)
		VALUES ($1, 'access', $3, $4, $5, $6, $7, $8), ($2, 'refresh', $3, $4, $5, $6, $7, $9)`,
		hashToken(access), hashToken(refresh), token.grant, token.clientID, token.User, token.Device, token.resource,
		now.Add(accessTokenTTL).Unix(), now.Add(refreshTokenTTL).Unix())
	return err
}

func (o *OAuth) unauthorized(w http.ResponseWriter, invalidToken bool) {
	challenge := `Bearer resource_metadata="` + o.resourceMetadataURL() + `", scope="` + oauthScope + `"`
	if invalidToken {
		challenge += `, error="invalid_token"`
	}
	w.Header().Set("WWW-Authenticate", challenge)
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

func (o *OAuth) serveMCP(w http.ResponseWriter, r *http.Request) {
	scheme, raw, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(r.Header.Values("Authorization")) != 1 || len(raw) != 43 {
		o.unauthorized(w, ok)
		return
	}
	token, err := o.loadToken(r.Context(), hashToken(raw), "access")
	if errors.Is(err, errInvalidGrant) || err == nil && (token.resource != o.resource || token.expires <= time.Now().Unix()) {
		o.unauthorized(w, true)
		return
	}
	if err == nil {
		var runtime *accountRuntime
		runtime, err = o.accounts.acquire(r.Context(), token.matrixIdentity)
		if err == nil {
			defer runtime.calls.Done()
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			stop := context.AfterFunc(runtime.ctx, cancel)
			defer stop()
			runtime.handler.ServeHTTP(w, r.WithContext(ctx))
			return
		}
	}
	if errors.Is(err, errSessionRevoked) {
		o.unauthorized(w, true)
		return
	}
	w.Header().Set("Retry-After", "5")
	o.accounts.log.Warn().Stringer("user_id", token.User).Msg("Matrix OAuth request temporarily unavailable")
	http.Error(w, "Matrix account temporarily unavailable", http.StatusServiceUnavailable)
}
