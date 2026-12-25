FROM golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS native
RUN apk --no-cache upgrade \
    && apk add --no-cache gcc make musl-dev openssl-dev openssl-libs-static

FROM native AS sqlcipher
# Build SQLCipher from a pinned release instead of Alpine's older package so
# plaintext and encrypted deployments run the same SQLite as go-sqlite3.
ARG SQLCIPHER_VERSION=4.21.0
# GitHub generates archive tarballs on demand. If the checksum ever stops
# matching, re-verify the release before updating it.
ARG SQLCIPHER_SHA256=d5dbdde14020dcfaf30467b76481d3ea69abfd587197ada3faa56da85749895e
WORKDIR /tmp/sqlcipher
RUN wget -qO sqlcipher.tar.gz "https://github.com/sqlcipher/sqlcipher/archive/refs/tags/v${SQLCIPHER_VERSION}.tar.gz" \
    && echo "${SQLCIPHER_SHA256}  sqlcipher.tar.gz" | sha256sum -c - \
    && tar xzf sqlcipher.tar.gz --strip-components=1 \
    && ./configure --prefix=/opt/sqlcipher --disable-shared --disable-tcl --disable-readline \
        --enable-fts5 --disable-load-extension --with-tempstore=yes \
        CFLAGS="-O2 -DSQLITE_HAS_CODEC -DSQLITE_EXTRA_INIT=sqlcipher_extra_init -DSQLITE_EXTRA_INIT_MUTEXED=sqlcipher_extra_init -DSQLITE_EXTRA_SHUTDOWN=sqlcipher_extra_shutdown -DSQLITE_ENABLE_RTREE -DSQLITE_ENABLE_FTS3 -DSQLITE_ENABLE_FTS3_PARENTHESIS -DSQLITE_DEFAULT_WAL_SYNCHRONOUS=1" \
        LDFLAGS="-lcrypto" \
    && make -j"$(nproc)" install-lib install-headers

FROM native AS build
COPY --from=sqlcipher /opt/sqlcipher /opt/sqlcipher
# go-sqlite3's libsqlite3 tag links -lsqlite3, which resolves to the static
# SQLCipher library. SQLCipher uses OpenSSL's libcrypto for AES and HMAC.
ENV CGO_ENABLED=1 CGO_CFLAGS=-I/opt/sqlcipher/include CGO_LDFLAGS="-L/opt/sqlcipher/lib -lsqlite3 -lcrypto"
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./

FROM build AS test
RUN go vet -tags "goolm sqlite_fts5 sqlite_omit_load_extension libsqlite3 sqlcipher" . \
    && go test -tags "goolm sqlite_fts5 sqlite_omit_load_extension libsqlite3 sqlcipher" .

FROM build AS binary
RUN go build -tags "goolm sqlite_fts5 sqlite_omit_load_extension libsqlite3" -trimpath \
    -ldflags "-s -w -linkmode external -extldflags -static" -o /out/matrix-mcp . \
    && install -d -m 0700 /rootfs/data \
    && install -d -m 1777 /rootfs/tmp

FROM scratch
LABEL io.modelcontextprotocol.server.name="io.github.Antoni-Czaplicki/matrix-mcp"
COPY --from=native /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=binary --chown=10001:10001 /rootfs/ /
COPY --from=binary /out/matrix-mcp /usr/local/bin/matrix-mcp
USER 10001:10001
ENV DATA_DIR=/data LISTEN_ADDR=:8080
VOLUME /data
EXPOSE 8080
# /healthz also fails while the homeserver is down, and a restart would not help then.
HEALTHCHECK --interval=30s --timeout=5s --start-period=60s CMD ["/usr/local/bin/matrix-mcp", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/matrix-mcp"]
