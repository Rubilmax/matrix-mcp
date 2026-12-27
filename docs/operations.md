# Operations

## Health, storage and upgrades

Export both keys from your secret manager before starting the container. The Docker image includes SQLCipher with FTS5. Its encrypted `oauth.db` holds OAuth client registrations, hashed MCP tokens, and Matrix device credentials. Each account and device has its own encrypted database below `accounts/` for crypto state, room state, and search. Keep the volume and both keys across restarts. `/healthz` checks server storage independently of any user's initial sync. The MCP `status` tool reports sync, indexing, and key backup for the connected account.

The runtime image runs as UID and GID 10001. Its Docker healthcheck calls `/livez` through the server binary and honors `LISTEN_ADDR`. `/livez` only checks whether the process is responding. Monitor `/healthz` separately: it returns 503 while waiting for the volume or initializing OAuth storage. An individual homeserver/session outage does not bring down the other accounts; check the account's MCP `status` separately.

Only one process can open a given `DATA_DIR`. A second process can pass the Docker liveness check while it waits on `matrix-mcp.lock`; it returns 503 to MCP and OAuth requests until it takes over. Never delete the lock file and use a local volume, not shared network storage. When upgrading from a version that didn't take the lock, stop the old process before starting the new one. Existing multi-user OAuth volumes and keys are reused without a storage conversion. Older single-account `MATRIX_USER_ID`, `MATRIX_PASSWORD`, `MATRIX_ACCESS_TOKEN` and `MCP_BEARER_TOKEN` deployments still require the OAuth setup and a separate volume; this update does not import their device or index.

## Connecting clients

### Open WebUI through Obot

1. In Obot, add a remote MCP server at `https://matrix-mcp.example.com/mcp`. Add it to a vMCP with access for the intended Obot users. Obot discovers Matrix MCP’s OAuth endpoints and registers a client. For a private-only endpoint, use an [Obot MCP tunnel](https://docs.obot.ai/mcp-gateway/register-remote/).
2. In Open WebUI’s admin settings, open **Integrations** and add the vMCP’s Streamable HTTP URL as a tool. Choose **OAuth 2.1**, register the client, and save. Set the public WebUI URL and a stable `WEBUI_SECRET_KEY`.
3. As each user, enable the tool from **+** in a chat. Sign in to Obot, then authorize the Matrix account on the Matrix MCP consent page. Optionally enter that account’s Matrix recovery key to verify its device and import older encrypted history. Run `status` to confirm the expected Matrix user and initial sync.
4. If Obot still needs upstream authorization, open the vMCP’s **Connect** dialog in Obot as that user. Select **Preconfigure**, finish Matrix consent, and return to Open WebUI.

Obot stores each user’s upstream MCP grant. MCP access tokens last one hour and refresh tokens rotate on use. Replaying a refresh token revokes that sign-in. Pending client registrations expire after 24 hours, and the server replaces the oldest pending registration at capacity. A healthy Matrix device is reused after restart and when the same account reconnects. If Synapse expires or revokes the Matrix device session, reconnect to authorize a fresh device. A fresh device needs the account’s recovery key to decrypt older backed-up history.

If the session is still valid but the homeserver loses the device's published keys, Matrix MCP republishes the same keys when that account runtime initializes and reapplies the saved recovery key when available. It does not persist Matrix passwords or retry a password login without new consent.

Direct MCP clients can also use OAuth discovery at the same `/mcp` URL.

## Publication

The fork does not deploy the upstream GitHub Pages site or publish the upstream MCP Registry entry. Those assets target the upstream single-account distribution. Use this repository's setup guide for per-user OAuth.
