package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/id"
)

type accounts struct {
	ctx    context.Context
	cancel context.CancelFunc
	cfg    Config
	db     *dbutil.Database
	log    zerolog.Logger

	mu      sync.Mutex
	slots   map[id.UserID]*accountSlot
	workers sync.WaitGroup
	uploads uploads // global process budget with runtime-owned records
}

type accountSlot struct {
	mu      sync.Mutex
	runtime *accountRuntime
}

type accountRuntime struct {
	identity matrixIdentity
	app      *App
	handler  http.Handler
	ctx      context.Context
	cancel   context.CancelFunc
	calls    sync.WaitGroup
}

func newAccounts(ctx context.Context, cfg Config, db *dbutil.Database, log zerolog.Logger) (*accounts, error) {
	_, err := db.Exec(ctx, `CREATE TABLE IF NOT EXISTS matrix_sessions (
		user_id TEXT PRIMARY KEY, device_id TEXT NOT NULL, access_token TEXT NOT NULL, recovery_key TEXT NOT NULL
	)`)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	return &accounts{ctx: ctx, cancel: cancel, cfg: cfg, db: db, log: log, slots: make(map[id.UserID]*accountSlot)}, nil
}

func (a *accounts) Close() {
	a.mu.Lock()
	a.cancel()
	a.mu.Unlock()
	a.workers.Wait()
}

func (a *accounts) lock(user id.UserID) *accountSlot {
	a.mu.Lock()
	slot := a.slots[user]
	if slot == nil {
		slot = &accountSlot{}
		a.slots[user] = slot
	}
	a.mu.Unlock()
	slot.mu.Lock()
	return slot
}

func (a *accounts) session(ctx context.Context, user id.UserID) (matrixSession, error) {
	session := matrixSession{matrixIdentity: matrixIdentity{User: user}}
	err := a.db.QueryRow(ctx, `SELECT device_id, access_token, recovery_key FROM matrix_sessions WHERE user_id = $1`, user).
		Scan(&session.Device, &session.AccessToken, &session.RecoveryKey)
	return session, err
}

func (a *accounts) authorize(ctx context.Context, user, password, recoveryKey string) (matrixIdentity, error) {
	candidate, err := loginMatrix(ctx, a.cfg, user, password)
	if err != nil {
		return matrixIdentity{}, err
	}
	persisted := false
	defer func() {
		if !persisted {
			a.logout(ctx, candidate)
		}
	}()
	if _, err := verifyMatrixSession(ctx, a.cfg, candidate); errors.Is(err, errSessionRevoked) {
		return matrixIdentity{}, errInvalidLogin
	} else if err != nil {
		return matrixIdentity{}, err
	}
	slot := a.lock(candidate.User)
	defer slot.mu.Unlock()

	session, err := a.session(ctx, candidate.User)
	if err == nil {
		_, err = verifyMatrixSession(ctx, a.cfg, session)
		if errors.Is(err, errSessionRevoked) {
			if err = a.retireLocked(ctx, slot, session.matrixIdentity); err != nil {
				return matrixIdentity{}, err
			}
			err = sql.ErrNoRows
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		_, err = a.db.Exec(ctx, `INSERT INTO matrix_sessions (user_id, device_id, access_token, recovery_key)
			VALUES ($1, $2, $3, '')`, candidate.User, candidate.Device, candidate.AccessToken)
		if err != nil {
			return matrixIdentity{}, err
		}
		session, persisted = candidate, true
	} else if err != nil {
		return matrixIdentity{}, err
	}

	if recoveryKey != "" && recoveryKey != session.RecoveryKey {
		if _, err := a.startLocked(ctx, slot, session, recoveryKey); err != nil {
			return matrixIdentity{}, err
		}
	}
	return session.matrixIdentity, nil
}

func (a *accounts) logout(ctx context.Context, session matrixSession) {
	if session.AccessToken == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	client, err := matrixClient(a.cfg, session)
	if err == nil {
		_, err = client.Logout(ctx)
	}
	if err != nil && !isMatrixRevocation(err) {
		a.log.Warn().Msg("could not log out temporary Matrix device")
	}
}

func (a *accounts) retireLocked(ctx context.Context, slot *accountSlot, identity matrixIdentity) error {
	if runtime := slot.runtime; runtime != nil && runtime.identity == identity {
		runtime.cancel()
		runtime.app.clearUploads()
		slot.runtime = nil
	}
	return a.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		if _, err := a.db.Exec(ctx, `DELETE FROM oauth_tokens WHERE user_id = $1 AND device_id = $2`, identity.User, identity.Device); err != nil {
			return err
		}
		_, err := a.db.Exec(ctx, `DELETE FROM matrix_sessions WHERE user_id = $1 AND device_id = $2`, identity.User, identity.Device)
		return err
	})
}

func (a *accounts) activeSessionLocked(ctx context.Context, slot *accountSlot, identity matrixIdentity) (matrixSession, error) {
	session, err := a.session(ctx, identity.User)
	if errors.Is(err, sql.ErrNoRows) || err == nil && session.matrixIdentity != identity {
		return matrixSession{}, errSessionRevoked
	}
	if err != nil {
		return matrixSession{}, err
	}
	_, err = verifyMatrixSession(ctx, a.cfg, session)
	if errors.Is(err, errSessionRevoked) {
		if dbErr := a.retireLocked(ctx, slot, identity); dbErr != nil {
			return matrixSession{}, dbErr
		}
	}
	return session, err
}

func (a *accounts) check(ctx context.Context, identity matrixIdentity) error {
	slot := a.lock(identity.User)
	defer slot.mu.Unlock()
	_, err := a.activeSessionLocked(ctx, slot, identity)
	return err
}

func (a *accounts) updateRecovery(ctx context.Context, app *App, session matrixSession, key string) error {
	if key == "" || app.setupRecovery(ctx, key) != nil {
		return nil
	}
	_, err := a.db.Exec(ctx, `UPDATE matrix_sessions SET recovery_key = $1 WHERE user_id = $2 AND device_id = $3`, key, session.User, session.Device)
	return err
}

func (a *accounts) startLocked(ctx context.Context, slot *accountSlot, session matrixSession, recoveryKey string) (*accountRuntime, error) {
	if slot.runtime != nil {
		if err := slot.runtime.ctx.Err(); err != nil {
			return nil, err
		}
		return slot.runtime, a.updateRecovery(ctx, slot.runtime.app, session, recoveryKey)
	}
	if err := a.ctx.Err(); err != nil {
		return nil, err
	}
	cfg := a.cfg
	cfg.DataDir = filepath.Join(cfg.DataDir, "accounts", hashToken(session.User.String()), hashToken(session.Device.String()))
	workerCtx, cancel := context.WithCancel(a.ctx)
	initCtx, stopInit := context.WithTimeout(ctx, 25*time.Second)
	defer stopInit()
	app, err := NewApp(initCtx, cfg, session, workerCtx, a.log.With().Stringer("user_id", session.User).Logger())
	if err != nil {
		cancel()
		return nil, err
	}
	// Import a newly provided backup before the initial history index runs.
	if err := a.updateRecovery(ctx, app, session, recoveryKey); err != nil {
		cancel()
		app.Close()
		return nil, err
	}
	app.uploads, app.uploadOwner = &a.uploads, &uploadOwner{identity: session.matrixIdentity}
	runtime := &accountRuntime{identity: session.matrixIdentity, app: app, handler: newMCPHandler(app), ctx: workerCtx, cancel: cancel}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.ctx.Err(); err != nil {
		cancel()
		app.Close()
		return nil, err
	}
	slot.runtime = runtime
	a.workers.Go(func() {
		err := app.Run(workerCtx)
		slot.mu.Lock()
		runtime.cancel()
		runtime.app.clearUploads()
		if slot.runtime == runtime {
			slot.runtime = nil
			if errors.Is(err, errSessionRevoked) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				if err := a.retireLocked(ctx, slot, runtime.identity); err != nil {
					a.log.Error().Msg("could not persist Matrix session revocation")
				}
				cancel()
			}
		}
		slot.mu.Unlock()
		runtime.calls.Wait()
		app.Close()
	})
	return runtime, nil
}

func (a *accounts) acquire(ctx context.Context, identity matrixIdentity) (*accountRuntime, error) {
	slot := a.lock(identity.User)
	defer slot.mu.Unlock()
	session, err := a.activeSessionLocked(ctx, slot, identity)
	if err != nil {
		return nil, err
	}
	runtime, err := a.startLocked(ctx, slot, session, "")
	if err != nil {
		return nil, err
	}
	runtime.calls.Add(1)
	return runtime, nil
}
