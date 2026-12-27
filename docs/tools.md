# Tools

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
| `set_typing` | Show or hide the typing indicator. It ends after 60 seconds by default, or when `send_message` or `send_file` sends to the room |
| `download_media` | Decrypt and return attachments. Images come inline as a 768 px thumbnail by default (`variant: full` for the original); audio also inline |
| `decrypt_events` | Decrypt raw events you already have, e.g. the originals of deleted messages from the homeserver database; `download_media` also takes such a raw `event` |
| `join_room`, `leave_room`, `invite_user`, `remove_user`, `create_room`, `update_room` | Room management, including tags |
| `bridge_command` | Send a command to a bridge bot (`help`, `list-logins`, `search`, `start-chat`, …) and collect its replies |
| `matrix_api` | Raw client-server or Synapse admin API call |

Rooms can be referenced by ID, alias or a unique part of their name. Read-only tools carry `readOnlyHint`; sending and deleting tools are marked as writes.

For a local file, call `create_upload`, run the returned `curl` command, then call `send_file` with the `upload_id`. The link accepts one `PUT` of up to 50 MiB and expires after 15 minutes. Anyone holding the link can upload that file; only the Matrix account runtime that created it can send it, and room exclusions still apply. The file stays in memory and can be sent to additional permitted rooms while the link is valid. Uploads share a 100 MiB process budget and do not survive restart or account retirement. Keep upload URLs private and configure the HTTPS proxy to accept `PUT /upload/` and the desired file size.

`send_file` can fetch public HTTP(S) URLs up to 50 MiB. For files on a private network, use an upload link or pass `base64_data` within the MCP request limit. `download_media` accepts up to 50 MiB for thumbnail processing and up to 8 MiB for original files.

Each user can access bridged chats available to their Matrix account, subject to room exclusions and Matrix permissions. `list_rooms` shows their joined rooms across bridges.

See [tool limits and room exclusions](configuration.md#limiting-tools).
