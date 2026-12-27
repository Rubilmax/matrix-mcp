# matrix-mcp

A remote [MCP](https://modelcontextprotocol.io) server that gives AI agents access to each connected user’s Matrix account, including **end-to-end encrypted** rooms and chats bridged from Messenger, Instagram, WhatsApp, Discord, iMessage and other [mautrix](https://github.com/mautrix) bridges.

It creates a dedicated Matrix device and a separate encrypted search index for each connected account, so an agent can search and read your chats, send messages, and manage rooms and bridges.

- **E2EE.** Built on [mautrix-go](https://github.com/mautrix/go). With your recovery key it cross-signs its device and imports the server-side key backup, so older history decrypts too.
- **Search.** SQLite FTS5 index that survives restarts and folds diacritics, so `zolc` matches `żółć`. It backfills a configurable amount of history per room, and more on demand.
- **Bridge-aware.** Detects each room's network (`m.bridge`) and the bridge management rooms, and can run bridge bot commands.
- **Remote.** Streamable HTTP. Authenticate with OAuth authorization code, PKCE, and dynamic client registration. The consent page signs in to the configured homeserver using the user’s Matrix credentials.

## Running

Run one replica alongside a Matrix homeserver with password login enabled. Any local account can connect. Serve Matrix MCP behind HTTPS on a dedicated origin and give it a fresh persistent data volume.

```sh
docker build -t matrix-mcp .
docker run -d --name matrix-mcp -p 127.0.0.1:8080:8080 -v matrix-mcp-oauth:/data \
  -e MATRIX_HOMESERVER=https://matrix.example.com -e MATRIX_SERVER_NAME=example.com \
  -e PUBLIC_URL=https://matrix-mcp.example.com -e PICKLE_KEY -e DATABASE_KEY \
  matrix-mcp
```

Export `PICKLE_KEY` and `DATABASE_KEY` from your secret manager first. See [configuration](docs/configuration.md), [client setup and operations](docs/operations.md), [tools](docs/tools.md), and [evals](docs/evals.md).

## Development

```sh
CGO_ENABLED=1 go build -tags "goolm sqlite_fts5" .
CGO_ENABLED=1 go test -tags "goolm sqlite_fts5" ./...
# Vet and test encrypted FTS5 against the SQLCipher library linked into the image.
docker build --target test .
```

The `goolm` tag selects the pure-Go Olm implementation; `sqlite_fts5` enables full-text search.

## License

MIT
