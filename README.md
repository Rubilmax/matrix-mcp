# matrix-mcp

A remote [MCP](https://modelcontextprotocol.io) server that gives AI agents full access to a Matrix account, including **end-to-end encrypted** rooms and chats bridged from Messenger, Instagram, WhatsApp, Discord, iMessage and other [mautrix](https://github.com/mautrix) bridges.

It logs in as its own Matrix device, decrypts messages, and keeps a local full-text index, so an agent can search and read your chats, send messages, and manage rooms and bridges.

- **E2EE.** Built on [mautrix-go](https://github.com/mautrix/go). With your recovery key it cross-signs its device and imports the server-side key backup, so older history decrypts too.
- **Search.** SQLite FTS5 index that survives restarts and folds diacritics, so `zolc` matches `żółć`. It backfills a configurable amount of history per room, and more on demand.
- **Bridge-aware.** Detects each room's network (`m.bridge`) and the bridge management rooms, and can run bridge bot commands.
- **Remote.** Streamable HTTP. Authenticate with a static bearer token (Claude Code, Codex, scripts) or OAuth 2.1 with dynamic client registration, which claude.ai and ChatGPT custom connectors need. OAuth sign-in uses the Matrix account itself: the consent page checks your username and password with the homeserver.

## Tools

| Tool | What it does |
| --- | --- |
| `status` | Sync, encryption, key backup and index status |
| `list_rooms` | Chats by recent activity. Filter by name, network, kind, unread, `awaiting_reply` (last message not from you) and an activity date range |
| `get_room` | Room details and members |
| `read_messages` | Decrypted history, oldest first. Edits, reactions and deletions are folded in; page back with `next_before` |
| `get_message_context` | Messages around a `message_id`, e.g. a search hit |
| `search_messages` | Full-text search. Filter by sender (`me` works), room, `after`/`before` dates or the last N days |
| `backfill_room` | Index older history of a room |
| `wait_for_messages` | Long-poll for new incoming messages |
| `send_message` | Markdown or plain text, with replies and threads |
| `create_upload` | A link for uploading one file from the client's computer, for `send_file` |
| `send_file`, `send_reaction`, `edit_message`, `delete_message`, `mark_read` | Messaging |
| `download_media` | Decrypt and return attachments. Images come inline as a 768 px thumbnail by default (`variant: full` for the original); audio also inline |
| `decrypt_events` | Decrypt raw events you already have, e.g. the originals of deleted messages from the homeserver database; `download_media` also takes such a raw `event` |
| `join_room`, `leave_room`, `invite_user`, `remove_user`, `create_room`, `update_room` | Room management, including tags |
| `bridge_command` | Send a command to a bridge bot (`help`, `list-logins`, `search`, `start-chat`, …) and collect its replies |
| `matrix_api` | Raw client-server or Synapse admin API call |

The server can't read files on the computer of whoever uses it, and it usually can't reach addresses in their network. To send a local file, `create_upload` returns a link and a `curl` command. The link takes one file of up to 50 MB with a `PUT` request and expires after 15 minutes. `send_file` then sends the file by its `upload_id`, also to several rooms. Uploaded files stay in memory, at most 100 MB together, and are gone when the link expires or the server restarts. Anyone who has the link can upload its one file, but can't read anything or send messages.

Rooms can be referenced by ID, alias or a unique part of their name. Read-only tools carry `readOnlyHint`; sending and deleting tools are marked as writes.

## Running

The server needs a Matrix account, ideally on the same network as the homeserver. Provide either a password or an access token for a dedicated Matrix device.

| Variable | Required | Notes |
| --- | --- | --- |
| `MATRIX_HOMESERVER` | | Homeserver URL. Default `http://matrix-synapse:8008` |
| `MATRIX_USER_ID` | yes | e.g. `@me:example.com` |
| `MATRIX_PASSWORD` | one of these | Logs into the Matrix account. Later starts reuse the saved session, or log in to the same device if the homeserver no longer accepts it |
| `MATRIX_ACCESS_TOKEN` | one of these | Access token for a dedicated Matrix device, for example a [MAS compatibility token](https://element-hq.github.io/matrix-authentication-service/reference/cli/manage.html#manage-issue-compatibility-token) |
| `MATRIX_RECOVERY_KEY` | | Recovery (SSSS) key. Verifies the device and imports the key backup so old messages decrypt |
| `PICKLE_KEY` | yes | Protects Matrix crypto objects and the saved Matrix session. Keep the same value to preserve the device |
| `DATABASE_ENCRYPTION` | | Set to `required` to make startup fail when `DATABASE_KEY` is missing |
| `DATABASE_KEY` | for encrypted storage | Independent 32-byte random key encoded as 64 hex characters. Setting it enables SQLCipher |
| `MCP_BEARER_TOKEN` | yes | Static client token, at least 32 characters |
| `PUBLIC_URL` | for OAuth | Public HTTPS origin, e.g. `https://matrix-mcp.example.com`. Enables OAuth for custom connectors in password mode. HTTP is accepted on loopback for local development |
| `TZ` | | Time zone for date filters without an explicit offset, e.g. `Europe/Warsaw` |
| `BACKFILL_PER_ROOM` | | Messages indexed per room on first start. Default 200 |
| `ENABLED_TOOLS` | | Comma-separated tool names to offer, e.g. `send_message,read_messages`. Empty offers every tool |
| `EXCLUDED_ROOM_IDS` | | Comma-separated, case-sensitive Matrix room IDs starting with `!`. Empty leaves all rooms available |
| `BRIDGE_BOT_USER_IDS` | | Additional comma-separated bot Matrix user IDs to recognize when room exclusions are configured. Invalid IDs are rejected at startup |
| `BRIDGE_COMMAND_PREFIXES` | | Additional comma-separated, case-insensitive command prefixes to block when room exclusions are configured, such as a custom prefix that doesn't start with `!` |
| `DATA_DIR`, `LISTEN_ADDR`, `DEVICE_NAME` | | Defaults `/data`, `:8080`, `Matrix MCP` |

```sh
docker build -t matrix-mcp .
docker run -d --name matrix-mcp -p 8080:8080 -v matrix-mcp-data:/data \
  -e MATRIX_HOMESERVER=https://matrix.example.com -e MATRIX_USER_ID=@me:example.com \
  -e MATRIX_PASSWORD=... -e PICKLE_KEY="$(openssl rand -hex 32)" -e MCP_BEARER_TOKEN="$(openssl rand -hex 32)" \
  matrix-mcp
```

Put it behind HTTPS. Keep the `/data` volume: it holds the device keys, the crypto store and the search index.

The runtime image runs as UID and GID 10001. Its Docker healthcheck uses the server binary and honors `LISTEN_ADDR`.

`send_file` can fetch public HTTP(S) URLs, up to 50 MiB. For files on a private network, pass the bytes as `base64_data` within the MCP request limit. `download_media` accepts up to 50 MiB for thumbnail processing and up to 8 MiB for original files.

### Health checks

- `/healthz` returns 200 once the server is ready to answer. Until then it returns 503 with the reason, such as a rate-limited login or an unreachable homeserver.
- `/livez` returns 200 while the process runs. Use it for container health checks that restart the service, as the Docker image does.

**Monitor `/healthz`** from outside, for example with an uptime checker, and alert when it isn't 200 for 10 minutes. A server that can't log in keeps running on purpose, so `docker ps` and Swarm show its container as healthy. The reason is in the response and every failed attempt is logged as an error.

When Matrix login or encryption setup fails, the server keeps running and tries again after 10 seconds, then waits longer each time, up to 5 minutes or the homeserver's `retry_after_ms`. If the homeserver has lost the keys of the server's device, for example because the device was removed, the server publishes the same keys again and verifies the device with `MATRIX_RECOVERY_KEY` if set.

### One instance per data directory

Two servers with the same Matrix device would publish clashing encryption keys, and some messages would then not decrypt. The server therefore locks `DATA_DIR/matrix-mcp.lock` before it opens anything else there. A second instance answers `/livez`, reports on `/healthz` that it is waiting, and takes over within a second after the first one ends. The lock ends with the process, also after a crash, so never delete the file.

Deployments that start the new container before stopping the old one work: the new one passes its health check while it waits. MCP requests that reach it before it has taken over get a 503. When updating from a version without the lock, stop the old container first.

Keep `/data` on a local volume. The lock works between containers on the same host, but don't rely on it, or on SQLite, on network storage shared between hosts.

### Homeservers with password login disabled

Set `MATRIX_ACCESS_TOKEN` instead of `MATRIX_PASSWORD`. The server checks that the token belongs to `MATRIX_USER_ID` and reads its device ID from Matrix. Use a new device dedicated to this MCP instance with no published keys, or a token for the same device already stored in `DATA_DIR/matrix-mcp.db`. Keep the data directory for later starts, and use a fresh data directory for a different account or device. A replacement token must belong to the same account and device. `DEVICE_NAME` only applies when the server logs in with a password.

Use a long-lived token or replace it before expiry and restart the MCP server. Leave `PUBLIC_URL` unset and use the separate `MCP_BEARER_TOKEN` to connect clients. The built-in OAuth consent screen uses Matrix password login.

### Encrypted storage

The Docker image links a pinned SQLCipher release (4.21.0, based on SQLite 3.54.1) with FTS5, and uses it for plaintext and encrypted databases alike. For a fresh encrypted database, set `DATABASE_ENCRYPTION=required` and supply a stable `DATABASE_KEY` generated once with `openssl rand -hex 32`. Store both keys in your secret manager. SQLCipher encrypts `matrix-mcp.db` and its WAL, including device state, decrypted messages, the search index and room previews. Use the same keys after restart. If a first start without `DATABASE_KEY` created a plaintext `matrix-mcp.db` but never logged in to Matrix, stop the service and delete `matrix-mcp.db` with its `-wal` and `-shm` files before setting the key. Migrate a database that has logged in instead. The server opens databases in the SQLCipher 4 format, so a later SQLCipher release with different defaults still reads them. A source build with bundled SQLite supports plaintext storage and rejects encryption settings.

#### Migrating an existing plaintext database

Stop matrix-mcp, wait for it to exit cleanly and keep its existing data directory for rollback. A clean shutdown checkpoints the WAL, so no `matrix-mcp.db-wal` file is left behind. If one remains after a crash, start and stop matrix-mcp once more before the backup. Use a protected, empty working directory and SQLite and SQLCipher CLIs with FTS5 enabled. The export puts the encrypted database in a separate directory. Keep `PICKLE_KEY` and the Matrix login settings from the source installation.

In the working directory, with `DATABASE_KEY` loaded from your secret manager, run the following. The parentheses run it in a subshell, so a failed step does not close your shell. `-init /dev/null` skips any `~/.sqliterc` or SQLCipher init file, which could otherwise turn on `.echo` and print the key. The key reaches SQLCipher through the shell's built-in `printf`, not a command-line argument or a here-document, which older shells write to a temporary file. Replace `/path/to/data` with the original data directory.

```sh
(
set -eu
umask 077
case "${DATABASE_KEY:-}" in
  ''|*[!0-9A-Fa-f]*) echo 'DATABASE_KEY must contain 64 hexadecimal characters' >&2; exit 1 ;;
esac
if [ "${#DATABASE_KEY}" -ne 64 ]; then
  echo 'DATABASE_KEY must contain 64 hexadecimal characters' >&2; exit 1
fi

mkdir encrypted
sqlite3 -batch -bail -readonly /path/to/data/matrix-mcp.db '.backup source.db'
user_version=$(sqlite3 -batch -bail source.db 'PRAGMA user_version;')

printf '%s\n' \
  'PRAGMA cipher_default_compatibility = 4;' \
  "ATTACH DATABASE 'encrypted/matrix-mcp.db' AS encrypted KEY \"x'$DATABASE_KEY'\";" \
  "SELECT sqlcipher_export('encrypted');" \
  "PRAGMA encrypted.user_version = $user_version;" \
  'DETACH DATABASE encrypted;' |
  sqlcipher -init /dev/null -batch -bail source.db
)
```

Compare the two sets of results below before switching `DATA_DIR`. The integrity checks should say `ok`, and the database version, saved device ID and row counts should match. SQLCipher may print an additional `ok` when it accepts the key. Use a familiar search term to verify the migrated FTS index.

```sh
checks="PRAGMA integrity_check;
PRAGMA user_version;
SELECT device_id FROM crypto_account;
SELECT count(*) FROM crypto_megolm_inbound_session;
SELECT count(*) FROM mcp_messages;
SELECT count(*) FROM mcp_messages_fts;"

sqlite3 -batch -bail source.db "$checks"
printf '%s\n' \
  "PRAGMA key = \"x'$DATABASE_KEY'\";" \
  'PRAGMA cipher_compatibility = 4;' \
  "$checks" \
  "SELECT count(*) FROM mcp_messages_fts WHERE mcp_messages_fts MATCH 'searchterm';" |
  sqlcipher -init /dev/null -batch -bail encrypted/matrix-mcp.db
```

Point `DATA_DIR` at the encrypted directory and give the service user ownership of it. In the Docker image that is UID 10001, for example `chown -R 10001:10001 encrypted`. Set `DATABASE_KEY` and `DATABASE_ENCRYPTION=required` in the service environment, keep the previous `PICKLE_KEY` and Matrix login settings, and restart. Confirm the device ID and a search result through MCP. For rollback, stop the service and restore the old directory and database settings. The original database, its sidecars, `source.db` and other plaintext backups each retain their existing sensitivity and need their own retention or disposal. SQLite may create WAL sidecars when it reads the original database or opens the working copy. Keep each database and its sidecars together.

### Limiting tools

Set `ENABLED_TOOLS=send_message,read_messages,wait_for_messages` and restart to offer only those tools. Clients can't list or call the others. Startup fails if a name doesn't exist or belongs to a tool that room exclusions turn off. The list applies to every client of the server. It doesn't limit which rooms the enabled tools can use.

It also doesn't limit everything an enabled tool can do. Without `EXCLUDED_ROOM_IDS`, `send_message` and `send_file` (through its caption or file name) can still send commands to bridge bots if the account has access to them. `matrix_api` can do almost everything the other tools do. `get_room` and `join_room` return a preview of the room's latest message. Use `EXCLUDED_ROOM_IDS` for room and bridge restrictions.

### Room exclusions

Set `EXCLUDED_ROOM_IDS='!private:example.org,!other:example.org'` and restart to apply the policy. Use each room's actual Matrix ID, including serverless IDs in newer room versions. Excluded rooms are omitted from MCP listings, invites, searches and waits, and the server skips indexing their history and live messages. On startup it deletes their saved messages, FTS entries, activity previews and backfill markers in one transaction. This is a logical purge of the MCP index. The Matrix state and crypto stores can retain room state, member profiles (including display names and avatars) and inbound Megolm sessions in `matrix-mcp.db`. Old database pages and backups may still hold data.

With exclusions configured, `matrix_api`, `bridge_command`, `decrypt_events` and the raw-event argument to `download_media` are unavailable. Downloads from events fetched by ID in a permitted room still work. Sends, edits and file messages are blocked in rooms that contain a known bridge bot without matching bot-authored portal state. Ordinary messages are still available in bridged chat portals. Command-like bodies starting with `!` or a configured additional prefix are blocked in every room, including after a reply quote, because bridges also accept commands from rooms that only contain their ghosts. `invite_user` and `create_room` reject known bridge bots and recognized bridge ghosts such as `@whatsapp_…`, `@meta_…` or `@_discord_…`, so the MCP can't open new management rooms or ask a bridge to create new portals. Aliases in those bridge namespaces, such as `#telegram_…`, `#irc_…` or `#_discord_…`, are rejected before lookup because resolving or joining one can make a bridge create a portal. A joined room’s bridge alias works when the cached claim is unique and your homeserver lists the alias for that room. For other cases, including bridge aliases hosted on a different homeserver, use the room ID. Custom bots, ghosts and aliases with other patterns aren't recognized. List custom bot accounts in `BRIDGE_BOT_USER_IDS` and non-`!` command prefixes in `BRIDGE_COMMAND_PREFIXES` before relying on this policy. You can also add a management room ID directly to the exclusions.

This is an MCP-level boundary. The Matrix device still belongs to your account and can receive room keys. A recreated bridge portal or an upgraded room gets a different room ID, so add that new ID to the list. The server logs a warning when it loads a room whose predecessor is excluded, but it doesn't exclude that room automatically.

## Connecting clients

**Claude Code**

```sh
claude mcp add --transport http -s user matrix https://matrix-mcp.example.com/mcp \
  --header "Authorization: Bearer $MATRIX_MCP_TOKEN"
```

**Codex** (`~/.codex/config.toml`)

```toml
[mcp_servers.matrix]
url = "https://matrix-mcp.example.com/mcp"
bearer_token_env_var = "MATRIX_MCP_TOKEN"
```

**claude.ai / Claude apps.** Set `PUBLIC_URL`, then go to Settings → Connectors → Add custom connector and enter `https://matrix-mcp.example.com/mcp`. Claude registers itself and opens the consent page, where you sign in with your Matrix username and password.

**ChatGPT.** Enable developer mode (Settings → Apps → Advanced settings), then create an app with the same URL and OAuth authentication.

Only the account the server runs as can sign in. The password is checked by logging in to the homeserver and immediately logging out again, so the homeserver's own rate limits apply. OAuth access tokens last an hour and refresh tokens 60 days. Each refresh token can be used once. Reuse revokes that sign-in's tokens and requires reconnecting. Tokens are stored hashed. Pending registrations expire after 24 hours. The server replaces the oldest pending registration when capacity is reached.

## Development

```sh
CGO_ENABLED=1 go build -tags "goolm sqlite_fts5" .
CGO_ENABLED=1 go test -tags "goolm sqlite_fts5" ./...
# Vet and test encrypted FTS5 against the SQLCipher library linked into the image.
docker build --target test .
```

The `goolm` tag selects the pure-Go Olm implementation; `sqlite_fts5` enables full-text search.

## Evals

`evals/` measures how well an agent answers real questions through the MCP. Each task runs through Claude Code headless (`claude -p`), connected only to this server and limited to read-only tools. Each trial's final `ANSWER:` line is graded against the expected answers. A task passes only if every trial passes (pass^k).

```sh
cp evals/tasks.example.json evals/tasks.local.json   # write questions about your own chats
MATRIX_MCP_URL=https://matrix-mcp.example.com/mcp MATRIX_MCP_TOKEN=... \
  go run ./evals -tasks evals/tasks.local.json -trials 3 -json evals/report.json
```

Files matching `*.local.json` are gitignored, so questions about your own chats stay on your machine. Use failing transcripts (`-v`) to improve tool descriptions.

## License

MIT
