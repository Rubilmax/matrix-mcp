# matrix-mcp

A remote [MCP](https://modelcontextprotocol.io) server that gives AI agents access to each connected user’s Matrix account, including **end-to-end encrypted** rooms and chats bridged from Messenger, Instagram, WhatsApp, Discord, iMessage and other [mautrix](https://github.com/mautrix) bridges.

It creates a dedicated Matrix device and a separate encrypted search index for each connected account, so an agent can search and read your chats, send messages, and manage rooms and bridges.

- **E2EE.** Built on [mautrix-go](https://github.com/mautrix/go). With your recovery key it cross-signs its device and imports the server-side key backup, so older history decrypts too.
- **Search.** SQLite FTS5 index that survives restarts and folds diacritics, so `zolc` matches `żółć`. It backfills a configurable amount of history per room, and more on demand.
- **Bridge-aware.** Detects each room's network (`m.bridge`) and the bridge management rooms, and can run bridge bot commands.
- **Remote.** Streamable HTTP. Authenticate with OAuth authorization code, PKCE, and dynamic client registration. The consent page signs in to the configured homeserver using the user’s Matrix credentials.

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
| `create_upload` | A link for uploading one file from the client computer, for `send_file` |
| `send_file`, `send_reaction`, `edit_message`, `delete_message`, `mark_read` | Messaging. File URLs and external media redirects must resolve to public addresses |
| `download_media` | Decrypt and return attachments. Images come inline as a 768 px thumbnail by default (`variant: full` for the original); audio also inline |
| `decrypt_events` | Decrypt raw events you already have, e.g. the originals of deleted messages from the homeserver database; `download_media` also takes such a raw `event` |
| `join_room`, `leave_room`, `invite_user`, `remove_user`, `create_room`, `update_room` | Room management, including tags |
| `bridge_command` | Send a command to a bridge bot (`help`, `list-logins`, `search`, `start-chat`, …) and collect its replies |
| `matrix_api` | Raw client-server or Synapse admin API call |

Rooms can be referenced by ID, alias or a unique part of their name. Read-only tools carry `readOnlyHint`; sending and deleting tools are marked as writes.

For a local file, call `create_upload`, run the returned `curl` command, then call `send_file` with the `upload_id`. The link accepts one `PUT` of up to 50 MiB and expires after 15 minutes. Anyone holding the link can upload that file; only the Matrix account runtime that created it can send it, and room exclusions still apply. The file stays in memory and can be sent to additional permitted rooms while the link is valid. Uploads share a 100 MiB process budget and do not survive restart or account retirement. Keep upload URLs private and configure the HTTPS proxy to accept `PUT /upload/` and the desired file size.

## Running

Run one replica alongside a Matrix homeserver with password login enabled. Any local account can connect. Serve Matrix MCP behind HTTPS on a dedicated origin and give it a fresh persistent data volume.

| Variable | Required | Notes |
| --- | --- | --- |
| `MATRIX_HOMESERVER` | yes | Client API base URL, e.g. `http://matrix-synapse:8008` on a private container network |
| `MATRIX_SERVER_NAME` | yes | Synapse `server_name` from users’ Matrix IDs, e.g. `example.com` for `@me:example.com` |
| `PUBLIC_URL` | yes | Browser- and Obot-reachable HTTPS origin, e.g. `https://matrix-mcp.example.com`. HTTP is accepted on loopback for local development |
| `PICKLE_KEY` | yes | Persistent key for Matrix crypto objects. Generate once with `openssl rand -hex 32` |
| `DATABASE_KEY` | yes | Independent SQLCipher key. Generate once with `openssl rand -hex 32` |
| `TZ` | | Time zone for date filters without an explicit offset, e.g. `Europe/Warsaw` |
| `BACKFILL_PER_ROOM` | | History events fetched to seed search when the user’s room is first indexed. Default 200. Set 0 to skip automatic backfill |
| `ENABLED_TOOLS` | | Comma-separated tool names to offer, e.g. `send_message,read_messages`. Empty offers every tool |
| `EXCLUDED_ROOM_IDS` | | Comma-separated, case-sensitive Matrix room IDs starting with `!`. Empty leaves all rooms available |
| `BRIDGE_BOT_USER_IDS` | | Additional comma-separated bot Matrix user IDs to recognize when room exclusions are configured. Invalid IDs are rejected at startup |
| `BRIDGE_COMMAND_PREFIXES` | | Additional comma-separated, case-insensitive command prefixes to block when room exclusions are configured, such as a custom prefix that doesn't start with `!` |
| `DATA_DIR`, `LISTEN_ADDR`, `DEVICE_NAME` | | Defaults `/data`, `:8080`, `Matrix MCP` |

```sh
docker build -t matrix-mcp .
docker run -d --name matrix-mcp -p 127.0.0.1:8080:8080 -v matrix-mcp-oauth:/data \
  -e MATRIX_HOMESERVER=https://matrix.example.com -e MATRIX_SERVER_NAME=example.com \
  -e PUBLIC_URL=https://matrix-mcp.example.com -e PICKLE_KEY -e DATABASE_KEY \
  matrix-mcp
```

Export both keys from your secret manager before starting the container. The Docker image includes SQLCipher with FTS5. Its encrypted `oauth.db` holds OAuth client registrations, hashed MCP tokens, and Matrix device credentials. Each account and device has its own encrypted database below `accounts/` for crypto state, room state, and search. Keep the volume and both keys across restarts. `/healthz` checks server storage independently of any user's initial sync. The MCP `status` tool reports sync, indexing, and key backup for the connected account.

The runtime image runs as UID and GID 10001. Its Docker healthcheck calls `/livez` through the server binary and honors `LISTEN_ADDR`. `/livez` only checks whether the process is responding. Monitor `/healthz` separately: it returns 503 while waiting for the volume or initializing OAuth storage. An individual homeserver/session outage does not bring down the other accounts; check the account's MCP `status` separately.

Only one process can open a given `DATA_DIR`. A second process can pass the Docker liveness check while it waits on `matrix-mcp.lock`; it returns 503 to MCP and OAuth requests until it takes over. Never delete the lock file and use a local volume, not shared network storage. When upgrading from a version that didn't take the lock, stop the old process before starting the new one. Existing multi-user OAuth volumes and keys are reused without a storage conversion. Older single-account `MATRIX_USER_ID`, `MATRIX_PASSWORD`, `MATRIX_ACCESS_TOKEN` and `MCP_BEARER_TOKEN` deployments still require the OAuth setup and a separate volume; this update does not import their device or index.

`send_file` can fetch public HTTP(S) URLs up to 50 MiB. For files on a private network, use an upload link or pass `base64_data` within the MCP request limit. `download_media` accepts up to 50 MiB for thumbnail processing and up to 8 MiB for original files.

Each user can access bridged chats available to their Matrix account, subject to room exclusions and Matrix permissions. `list_rooms` shows their joined rooms across bridges.

### Limiting tools

Set `ENABLED_TOOLS=send_message,read_messages,wait_for_messages` and restart to offer only those tools. Clients can't list or call the others. Startup fails if a name doesn't exist or belongs to a tool that room exclusions turn off. The list applies to every client of the server. It doesn't limit which rooms the enabled tools can use.

It also doesn't limit everything an enabled tool can do. Without `EXCLUDED_ROOM_IDS`, `send_message` and `send_file` (through its caption or file name) can still send commands to bridge bots if the account has access to them. `matrix_api` can do almost everything the other tools do. `get_room` and `join_room` return a preview of the room's latest message. Use `EXCLUDED_ROOM_IDS` for room and bridge restrictions.

### Room exclusions

Set `EXCLUDED_ROOM_IDS='!private:example.org,!other:example.org'` and restart to apply the policy. Use each room's actual Matrix ID, including serverless IDs in newer room versions. Excluded rooms are omitted from MCP listings, invites, searches and waits, and the server skips indexing their history and live messages. On startup it deletes their saved messages, FTS entries, activity previews and backfill markers in one transaction. This is a logical purge of the MCP index. The Matrix state and crypto stores can retain room state, member profiles (including display names and avatars) and inbound Megolm sessions in `matrix-mcp.db`. Old database pages and backups may still hold data.

With exclusions configured, `matrix_api`, `bridge_command`, `decrypt_events` and the raw-event argument to `download_media` are unavailable. Downloads from events fetched by ID in a permitted room still work. Sends, edits and file messages are blocked in rooms that contain a known bridge bot without matching bot-authored portal state. Ordinary messages are still available in bridged chat portals. Command-like bodies starting with `!` or a configured additional prefix are blocked in every room, including after a reply quote, because bridges also accept commands from rooms that only contain their ghosts. `invite_user` and `create_room` reject known bridge bots and recognized bridge ghosts such as `@whatsapp_…`, `@meta_…` or `@_discord_…`, so the MCP can't open new management rooms or ask a bridge to create new portals. Aliases in those bridge namespaces, such as `#telegram_…`, `#irc_…` or `#_discord_…`, are rejected before lookup because resolving or joining one can make a bridge create a portal. A joined room’s bridge alias works when the cached claim is unique and your homeserver lists the alias for that room. For other cases, including bridge aliases hosted on a different homeserver, use the room ID. Custom bots, ghosts and aliases with other patterns aren't recognized. List custom bot accounts in `BRIDGE_BOT_USER_IDS` and non-`!` command prefixes in `BRIDGE_COMMAND_PREFIXES` before relying on this policy. You can also add a management room ID directly to the exclusions.

This is an MCP-level boundary. The Matrix device still belongs to your account and can receive room keys. A recreated bridge portal or an upgraded room gets a different room ID, so add that new ID to the list. The server logs a warning when it loads a room whose predecessor is excluded, but it doesn't exclude that room automatically.

## Connecting clients

### Open WebUI through Obot

1. In Obot, add a remote MCP server at `https://matrix-mcp.example.com/mcp`. Add it to a vMCP with access for the intended Obot users. Obot discovers Matrix MCP’s OAuth endpoints and registers a client. For a private-only endpoint, use an [Obot MCP tunnel](https://docs.obot.ai/mcp-gateway/register-remote/).
2. In Open WebUI’s admin settings, open **Integrations** and add the vMCP’s Streamable HTTP URL as a tool. Choose **OAuth 2.1**, register the client, and save. Set the public WebUI URL and a stable `WEBUI_SECRET_KEY`.
3. As each user, enable the tool from **+** in a chat. Sign in to Obot, then authorize the Matrix account on the Matrix MCP consent page. Optionally enter that account’s Matrix recovery key to verify its device and import older encrypted history. Run `status` to confirm the expected Matrix user and initial sync.
4. If Obot still needs upstream authorization, open the vMCP’s **Connect** dialog in Obot as that user. Select **Preconfigure**, finish Matrix consent, and return to Open WebUI.

Obot stores each user’s upstream MCP grant. MCP access tokens last one hour and refresh tokens rotate on use. Replaying a refresh token revokes that sign-in. Pending client registrations expire after 24 hours, and the server replaces the oldest pending registration at capacity. A healthy Matrix device is reused after restart and when the same account reconnects. If Synapse expires or revokes the Matrix device session, reconnect to authorize a fresh device. A fresh device needs the account’s recovery key to decrypt older backed-up history.

If the session is still valid but the homeserver loses the device's published keys, Matrix MCP republishes the same keys when that account runtime initializes and reapplies the saved recovery key when available. It does not persist Matrix passwords or retry a password login without new consent.

Direct MCP clients can also use OAuth discovery at the same `/mcp` URL.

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
MATRIX_MCP_URL=https://matrix-mcp.example.com/mcp MATRIX_MCP_TOKEN="$MATRIX_MCP_OAUTH_ACCESS_TOKEN" \
  go run ./evals -tasks evals/tasks.local.json -trials 3 -json evals/report.json
```

Set `MATRIX_MCP_OAUTH_ACCESS_TOKEN` to a current OAuth access token issued for this endpoint and account. The eval runner uses the token for a single run.

Files matching `*.local.json` are gitignored, so questions about your own chats stay on your machine. Use failing transcripts (`-v`) to improve tool descriptions.

## License

MIT
