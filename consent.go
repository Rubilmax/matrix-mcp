package main

import (
	"html/template"
	"net/http"
)

var consentTmpl = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Authorize Matrix MCP</title>
<style>
:root{color-scheme:light dark;--bg:#f6f7f9;--card:#fff;--fg:#111;--muted:#666;--accent:#0b7a5a;--border:#ddd}
@media (prefers-color-scheme:dark){:root{--bg:#101214;--card:#1a1d21;--fg:#eee;--muted:#9aa;--accent:#2fb486;--border:#333}}
body{margin:0;min-height:100vh;display:grid;place-items:center;background:var(--bg);color:var(--fg);font:16px/1.5 system-ui,sans-serif}
main{width:min(420px,calc(100% - 32px));background:var(--card);border:1px solid var(--border);border-radius:14px;padding:28px}
h1{font-size:20px;margin:0 0 8px}p{margin:0 0 16px;color:var(--muted)}b{color:var(--fg)}
input{margin-bottom:10px;width:100%;box-sizing:border-box;padding:10px 12px;border:1px solid var(--border);border-radius:8px;background:transparent;color:var(--fg);font:inherit}
.row{display:flex;flex-direction:row-reverse;gap:10px;margin-top:16px}button{flex:1;padding:10px;border-radius:8px;border:1px solid var(--border);font:inherit;cursor:pointer;background:transparent;color:var(--fg)}
button.primary{background:var(--accent);border-color:var(--accent);color:#fff}.err{color:#d33;margin:0 0 12px}
</style></head><body><main>
<h1>Connect to Matrix MCP</h1>
<p><b>{{if .ClientName}}{{.ClientName}}{{else}}An app{{end}}</b> wants full access to your Matrix chats, including sending messages. After approving you will be sent to <b>{{.RedirectHost}}</b>.</p>
{{if .Error}}<p class="err">{{.Error}}</p>{{end}}
<form method="post" action="/authorize">
<input type="hidden" name="transaction" value="{{.Transaction}}">
<label for="username">Matrix username</label>
<input id="username" name="username" autocomplete="username" autocapitalize="none" spellcheck="false">
<label for="password">Matrix password</label>
<input id="password" type="password" name="password" autocomplete="current-password">
<details><summary>Decrypt older messages</summary>
<label for="recovery_key">Matrix recovery key (optional)</label>
<input id="recovery_key" type="password" name="recovery_key" autocomplete="off">
</details>
<div class="row"><button class="primary" name="action" value="allow">Allow</button><button name="action" value="deny">Deny</button></div>
</form></main></body></html>`))

func renderConsent(w http.ResponseWriter, status int, ar authRequest, transaction, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	// Browsers can apply form-action to redirects. The handler checks the exact registered callback.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'self' https: http://localhost:* http://127.0.0.1:* http://[::1]:*; base-uri 'none'")
	w.WriteHeader(status)
	_ = consentTmpl.Execute(w, struct {
		authRequest
		Transaction, Error string
	}{ar, transaction, message})
}
