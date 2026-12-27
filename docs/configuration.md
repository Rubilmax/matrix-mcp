# Configuration

Run one replica alongside a Matrix homeserver with password login enabled. Any local account can connect. Serve Matrix MCP behind HTTPS on a dedicated origin and give it a fresh persistent data volume.

| Variable | Required | Notes |
| --- | --- | --- |
| `MATRIX_HOMESERVER` | yes | Client API base URL, e.g. `http://matrix-synapse:8008` on a private container network |
| `MATRIX_SERVER_NAME` | yes | Synapse `server_name` from users’ Matrix IDs, e.g. `example.com` for `@me:example.com` |
| `PUBLIC_URL` | yes | Browser- and Obot-reachable HTTPS origin, e.g. `https://matrix-mcp.example.com`. HTTP is accepted on loopback for local development |
| `PICKLE_KEY` | yes | Persistent key for Matrix crypto objects. Generate once with `openssl rand -hex 32` |
| `DATABASE_ENCRYPTION` | | Defaults to `required` for OAuth storage |
| `DATABASE_KEY` | yes | Independent SQLCipher key. Generate once with `openssl rand -hex 32` |
| `TZ` | | Time zone for date filters without an explicit offset, e.g. `Europe/Warsaw` |
| `BACKFILL_PER_ROOM` | | History events fetched to seed search when the user’s room is first indexed. Default 200. Set 0 to skip automatic backfill |
| `ENABLED_TOOLS` | | Comma-separated tool names to offer, e.g. `send_message,read_messages`. Empty offers every tool |
| `EXCLUDED_ROOM_IDS` | | Comma-separated, case-sensitive Matrix room IDs starting with `!`. Empty leaves all rooms available |
| `BRIDGE_BOT_USER_IDS` | | Additional comma-separated bot Matrix user IDs to recognize when room exclusions are configured. Invalid IDs are rejected at startup |
| `BRIDGE_COMMAND_PREFIXES` | | Additional comma-separated, case-insensitive command prefixes to block when room exclusions are configured, such as a custom prefix that doesn't start with `!` |
| `DATA_DIR`, `LISTEN_ADDR`, `DEVICE_NAME` | | Defaults `/data`, `:8080`, `Matrix MCP` |

## Limiting tools

Set `ENABLED_TOOLS=send_message,read_messages,wait_for_messages` and restart to offer only those tools. Clients can't list or call the others. Startup fails if a name doesn't exist or belongs to a tool that room exclusions turn off. The list applies to every client of the server. It doesn't limit which rooms the enabled tools can use.

It also doesn't limit everything an enabled tool can do. Without `EXCLUDED_ROOM_IDS`, `send_message` and `send_file` (through its caption or file name) can still send commands to bridge bots if the account has access to them. `matrix_api` can do almost everything the other tools do. `get_room` and `join_room` return a preview of the room's latest message. Use `EXCLUDED_ROOM_IDS` for room and bridge restrictions.

## Room exclusions

Set `EXCLUDED_ROOM_IDS='!private:example.org,!other:example.org'` and restart to apply the policy. Use each room's actual Matrix ID, including serverless IDs in newer room versions. Excluded rooms are omitted from MCP listings, invites, searches and waits, and the server skips indexing their history and live messages. When the account runtime opens it deletes their saved messages, FTS entries, activity previews and backfill markers in one transaction. This is a logical purge of the MCP index. The Matrix state and crypto stores can retain room state, member profiles (including display names and avatars) and inbound Megolm sessions in the account's `matrix-mcp.db`. Old database pages and backups may still hold data.

With exclusions configured, `matrix_api`, `bridge_command`, `decrypt_events` and the raw-event argument to `download_media` are unavailable. Downloads from events fetched by ID in a permitted room still work. Sends, edits and file messages are blocked in rooms that contain a known bridge bot without matching bot-authored portal state. Ordinary messages are still available in bridged chat portals. Command-like bodies starting with `!` or a configured additional prefix are blocked in every room, including after a reply quote, because bridges also accept commands from rooms that only contain their ghosts. `invite_user` and `create_room` reject known bridge bots and recognized bridge ghosts such as `@whatsapp_…`, `@meta_…` or `@_discord_…`, so the MCP can't open new management rooms or ask a bridge to create new portals. Aliases in those bridge namespaces, such as `#telegram_…`, `#irc_…` or `#_discord_…`, are rejected before lookup because resolving or joining one can make a bridge create a portal. A joined room’s bridge alias works when the cached claim is unique and your homeserver lists the alias for that room. For other cases, including bridge aliases hosted on a different homeserver, use the room ID. Custom bots, ghosts and aliases with other patterns aren't recognized. List custom bot accounts in `BRIDGE_BOT_USER_IDS` and non-`!` command prefixes in `BRIDGE_COMMAND_PREFIXES` before relying on this policy. You can also add a management room ID directly to the exclusions.

This is an MCP-level boundary. The Matrix device still belongs to your account and can receive room keys. A recreated bridge portal or an upgraded room gets a different room ID, so add that new ID to the list. The server logs a warning when it loads a room whose predecessor is excluded, but it doesn't exclude that room automatically.
