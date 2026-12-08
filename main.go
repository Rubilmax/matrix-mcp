package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/id"
)

const version = "0.1.0"

type Config struct {
	Homeserver            string
	ServerName            string
	PickleKey             string
	DBEncryption          string
	DBKey                 string
	DataDir               string
	ListenAddr            string
	DeviceName            string
	BackfillPerRoom       int
	PublicURL             string
	EnabledTools          map[string]struct{} // empty = all tools
	ExcludedRoomIDs       roomExclusions
	BridgeBotUserIDs      map[id.UserID]struct{}
	BridgeCommandPrefixes []string
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func loadConfig() (Config, error) {
	cfg := Config{
		Homeserver:   env("MATRIX_HOMESERVER", ""),
		ServerName:   env("MATRIX_SERVER_NAME", ""),
		PickleKey:    os.Getenv("PICKLE_KEY"),
		DBEncryption: env("DATABASE_ENCRYPTION", "required"),
		DBKey:        os.Getenv("DATABASE_KEY"),
		DataDir:      env("DATA_DIR", "/data"),
		ListenAddr:   env("LISTEN_ADDR", ":8080"),
		DeviceName:   env("DEVICE_NAME", "Matrix MCP"),
		PublicURL:    strings.TrimRight(env("PUBLIC_URL", ""), "/"),
	}
	var err error
	cfg.ExcludedRoomIDs, err = parseRoomExclusions(os.Getenv("EXCLUDED_ROOM_IDS"))
	if err != nil {
		return cfg, err
	}
	cfg.EnabledTools, err = parseEnabledTools(os.Getenv("ENABLED_TOOLS"))
	if err != nil {
		return cfg, err
	}
	if err = checkEnabledTools(cfg); err != nil {
		return cfg, err
	}
	cfg.BridgeBotUserIDs, err = parseBridgeBotUserIDs(os.Getenv("BRIDGE_BOT_USER_IDS"))
	if err != nil {
		return cfg, err
	}
	cfg.BridgeCommandPrefixes, err = parseBridgeCommandPrefixes(os.Getenv("BRIDGE_COMMAND_PREFIXES"))
	if err != nil {
		return cfg, err
	}
	cfg.BackfillPerRoom, _ = strconv.Atoi(env("BACKFILL_PER_ROOM", "200"))
	for _, setting := range []struct{ name, value string }{
		{"MATRIX_HOMESERVER", cfg.Homeserver}, {"MATRIX_SERVER_NAME", cfg.ServerName},
		{"PUBLIC_URL", cfg.PublicURL}, {"PICKLE_KEY", cfg.PickleKey},
	} {
		if setting.value == "" {
			return cfg, fmt.Errorf("%s is required", setting.name)
		}
	}
	if !validIssuerURL(cfg.PublicURL) {
		return cfg, errors.New("PUBLIC_URL must be an HTTPS origin or an HTTP loopback origin")
	}
	homeserver, err := url.Parse(cfg.Homeserver)
	if err != nil || !publicHTTPURL(homeserver) || homeserver.ForceQuery || homeserver.RawQuery != "" || strings.Contains(cfg.Homeserver, "#") {
		return cfg, errors.New("MATRIX_HOMESERVER must be an HTTP(S) base URL")
	}
	if strings.ContainsAny(cfg.ServerName, " /@?#\\\t\r\n") {
		return cfg, errors.New("invalid MATRIX_SERVER_NAME")
	}
	if err := validateDatabaseKey(cfg.DBEncryption, cfg.DBKey, cfg.PickleKey); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		if err := healthcheck(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	log := zerolog.New(os.Stdout).With().Timestamp().Logger().Level(zerolog.InfoLevel)
	if os.Getenv("DEBUG") != "" {
		log = log.Level(zerolog.DebugLevel)
	}
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal().Err(err).Msg("invalid configuration")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err = os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		log.Fatal().Err(err).Msg("could not create data directory")
	}
	db, _, err := openNamedDatabase(ctx, cfg, "oauth.db")
	if err != nil {
		log.Fatal().Err(err).Msg("could not open OAuth database")
	}
	defer db.Close()
	accounts, err := newAccounts(ctx, cfg, db, log)
	if err != nil {
		log.Fatal().Err(err).Msg("could not initialize Matrix sessions")
	}
	oauth, err := NewOAuth(ctx, accounts, cfg.PublicURL)
	if err != nil {
		log.Fatal().Err(err).Msg("could not initialize OAuth")
	}
	mux := oauth.Handler()
	httpServer := &http.Server{
		Addr: cfg.ListenAddr, Handler: mux, ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10,
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			_ = httpServer.Close()
		}
	}()
	log.Info().Str("addr", cfg.ListenAddr).Str("issuer", cfg.PublicURL).Msg("MCP server listening on /mcp")
	err = httpServer.ListenAndServe()
	stop()
	<-shutdownDone
	accounts.Close()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error().Err(err).Msg("HTTP server failed")
		_ = db.Close()
		os.Exit(1)
	}
}

func newMCPHandler(app *App) http.Handler {
	server := newMCPServer(app)
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true})
}

func healthcheck() error {
	host, port, err := net.SplitHostPort(env("LISTEN_ADDR", ":8080"))
	if err != nil {
		return err
	}
	ip, _ := netip.ParseAddr(host)
	switch {
	case ip.Is6() && ip.IsUnspecified():
		host = "::1"
	case host == "" || ip.IsUnspecified():
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{}}
	resp, err := client.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck: HTTP %d", resp.StatusCode)
	}
	return nil
}
