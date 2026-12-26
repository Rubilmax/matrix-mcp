package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
)

// service keeps liveness separate from readiness while it waits for the volume
// or initializes OAuth. Individual Matrix accounts are opened on demand.
type service struct {
	mu      sync.RWMutex
	handler http.Handler
	reason  string
}

func (s *service) set(handler http.Handler, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handler, s.reason = handler, reason
}

func (s *service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/livez" {
		_, _ = w.Write([]byte("ok"))
		return
	}
	s.mu.RLock()
	handler, reason := s.handler, s.reason
	s.mu.RUnlock()
	if handler != nil {
		handler.ServeHTTP(w, r)
		return
	}
	if r.URL.Path == "/healthz" {
		if reason == "" {
			reason = "starting"
		}
		http.Error(w, reason, http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Retry-After", "30")
	http.Error(w, "Matrix MCP is not ready, see /healthz", http.StatusServiceUnavailable)
}

func (s *service) waitForLock(ctx context.Context, dataDir string, log zerolog.Logger) *os.File {
	var reported string
	for ctx.Err() == nil {
		lock, err := lockDataDir(dataDir)
		if err == nil {
			return lock
		}
		delay, reason := lockRetryInterval, "the data directory can't be locked, see the server log"
		if errors.Is(err, errLocked) {
			delay, reason = lockPollInterval, "waiting for another instance to stop using the data directory"
		}
		s.set(nil, reason)
		if msg := err.Error(); msg != reported {
			reported = msg
			log.Warn().Err(err).Msg("waiting for the data directory lock")
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
	return nil
}

func (s *service) run(ctx context.Context, cfg Config, log zerolog.Logger, shutdownDone <-chan struct{}) {
	lock := s.waitForLock(ctx, cfg.DataDir, log)
	if lock == nil {
		return
	}
	defer lock.Close()
	for failures := 0; ctx.Err() == nil; failures++ {
		err := s.runOAuth(ctx, cfg, log, shutdownDone)
		if ctx.Err() != nil {
			return
		}
		delay := retryDelay(failures, err)
		s.set(nil, "OAuth storage unavailable, see the server log")
		log.Error().Err(err).Stringer("retry_in", delay).Msg("could not initialize OAuth storage")
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
}

func (s *service) runOAuth(ctx context.Context, cfg Config, log zerolog.Logger, shutdownDone <-chan struct{}) error {
	db, _, err := openNamedDatabase(ctx, cfg, "oauth.db")
	if err != nil {
		return err
	}
	defer db.Close()
	accounts, err := newAccounts(ctx, cfg, db, log)
	if err != nil {
		return err
	}
	defer accounts.Close()
	oauth, err := NewOAuth(ctx, accounts, cfg.PublicURL)
	if err != nil {
		return err
	}
	s.set(oauth.Handler(), "")
	defer s.set(nil, "stopping")
	log.Info().Str("issuer", cfg.PublicURL).Msg("OAuth ready")
	// Keep the database and volume lock until all HTTP requests have stopped.
	<-shutdownDone
	return ctx.Err()
}

const (
	minRetryDelay = 10 * time.Second
	maxRetryDelay = 5 * time.Minute
)

// retryDelay doubles with every failure in a row and honors the homeserver's retry_after_ms.
func retryDelay(failures int, err error) time.Duration {
	delay := maxRetryDelay
	// More attempts with rejected credentials only use up the login limit.
	if failures < 5 && !errors.Is(err, mautrix.MForbidden) {
		delay = min(minRetryDelay<<failures, maxRetryDelay)
	}
	var respErr mautrix.RespError
	if errors.As(err, &respErr) {
		if ms, ok := respErr.ExtraData["retry_after_ms"].(float64); ok {
			delay = max(delay, min(time.Duration(ms)*time.Millisecond, time.Hour))
		}
	}
	return delay
}
