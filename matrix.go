package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/backup"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type App struct {
	cfg    Config
	log    zerolog.Logger
	cli    *mautrix.Client
	crypto *cryptohelper.CryptoHelper
	db     *dbutil.Database
	store  *Store
	rooms  *RoomCache

	uploads uploads
	typing  sync.Map // when the indicator that set_typing showed ends (time.Time), by id.RoomID

	toolNames []string // registered MCP tools, set at startup

	ready      atomic.Bool
	starting   atomic.Bool
	verified   atomic.Bool
	lastSyncOK atomic.Int64

	backupMu        sync.Mutex
	backupKey       *backup.MegolmBackupKey
	lastBackupFetch time.Time
	backupStatus    string

	waitMu   sync.Mutex
	waiters  map[int]*waiter
	waitSeq  int
	senderMu sync.RWMutex
}

type waiter struct {
	room id.RoomID // empty = any room
	ch   chan *event.Event
}

func NewApp(ctx context.Context, cfg Config, log zerolog.Logger) (*App, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	userID := id.UserID(cfg.UserID)
	if _, _, err := userID.Parse(); err != nil {
		return nil, fmt.Errorf("invalid MATRIX_USER_ID: %w", err)
	}
	tokenMode := cfg.AccessToken != ""
	// In token mode, verify the session before creating matrix-mcp.db, so a
	// rejected token or unreachable homeserver leaves no database behind.
	// Later steps such as password login or key upload can still fail after
	// the database exists.
	cli, err := newMatrixClient(ctx, cfg)
	if err != nil {
		return nil, err
	}
	cli.Log = log.With().Str("component", "matrix").Logger()
	// An empty database is fresh even if an earlier start created the file.
	db, freshDB, err := openDatabase(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	started := false
	defer func() {
		if !started {
			_ = db.Close()
		}
	}()
	store := &Store{db: db, exclusions: cfg.ExcludedRoomIDs}
	if err = store.Init(ctx); err != nil {
		return nil, fmt.Errorf("init store: %w", err)
	}
	if tokenMode && freshDB {
		if err = store.BindMatrixDevice(ctx, cli.UserID, cli.DeviceID); err != nil {
			return nil, fmt.Errorf("bind store to Matrix device: %w", err)
		}
	} else if err = store.CheckMatrixDevice(ctx, userID, cli.DeviceID); err != nil {
		return nil, fmt.Errorf("bind store to Matrix device: %w", err)
	}
	if !tokenMode {
		if err = passwordLogin(ctx, cli, store, cfg, log); err != nil {
			return nil, fmt.Errorf("crypto init / login: %w", err)
		}
	}
	if err = reconcileDeviceKeys(ctx, cli, store, cfg.PickleKey, log); err != nil {
		return nil, fmt.Errorf("restore device keys: %w", err)
	}
	helper, err := cryptohelper.NewCryptoHelper(cli, []byte(cfg.PickleKey), db)
	if err != nil {
		return nil, err
	}
	app := &App{cfg: cfg, log: log, cli: cli, crypto: helper, db: db, store: store, waiters: map[int]*waiter{}}
	helper.DecryptErrorCallback = func(evt *event.Event, err error) {
		app.log.Debug().Err(err).Stringer("event_id", evt.ID).Msg("live event could not be decrypted")
	}
	if err = helper.Init(ctx); err != nil {
		return nil, fmt.Errorf("crypto init / login: %w", err)
	}
	if err = store.BindMatrixDevice(ctx, cli.UserID, cli.DeviceID); err != nil {
		return nil, fmt.Errorf("bind store to Matrix device: %w", err)
	}
	cli.Crypto = helper
	if err = app.store.PurgeExcludedRooms(ctx); err != nil {
		return nil, fmt.Errorf("purge excluded rooms: %w", err)
	}
	app.rooms = NewRoomCache(app)
	app.log.Info().Stringer("user_id", cli.UserID).Stringer("device_id", cli.DeviceID).Msg("logged in")

	if cfg.RecoveryKey != "" {
		if err := app.setupRecovery(ctx); err != nil {
			app.log.Error().Err(err).Msg("recovery key setup failed; history from before this device will not decrypt")
			app.backupStatus = "recovery failed: " + err.Error()
		}
	} else {
		app.backupStatus = "no MATRIX_RECOVERY_KEY set: device is unverified and old history cannot be decrypted"
	}

	syncer := cli.Syncer.(*mautrix.DefaultSyncer)
	var excludedRooms []id.RoomID
	for roomID := range cfg.ExcludedRoomIDs {
		excludedRooms = append(excludedRooms, roomID)
	}
	slices.Sort(excludedRooms)
	syncer.FilterJSON = &mautrix.Filter{
		Room: &mautrix.RoomFilter{NotRooms: excludedRooms, Timeline: &mautrix.FilterPart{Limit: 30}},
	}
	syncer.OnSync(app.onSync)
	syncer.OnEvent(app.onEvent)
	started = true
	return app, nil
}

func (app *App) setupRecovery(ctx context.Context) error {
	mach := app.crypto.Machine()
	verifiedFor, _ := app.store.GetKV(ctx, "verified_device")
	if verifiedFor != app.cli.DeviceID.String() {
		if err := mach.VerifyWithRecoveryKey(ctx, app.cfg.RecoveryKey); err != nil {
			return fmt.Errorf("verify device with recovery key: %w", err)
		}
		_ = app.store.SetKV(ctx, "verified_device", app.cli.DeviceID.String())
		app.log.Info().Msg("device cross-signed with recovery key")
	}
	app.verified.Store(true)

	keyID, keyData, err := mach.SSSS.GetDefaultKeyData(ctx)
	if err != nil {
		return fmt.Errorf("get secret storage key: %w", err)
	}
	key, err := keyData.VerifyRecoveryKey(keyID, app.cfg.RecoveryKey)
	if err != nil {
		return fmt.Errorf("check recovery key: %w", err)
	}
	raw, err := mach.SSSS.GetDecryptedAccountData(ctx, event.AccountDataMegolmBackupKey, key)
	if err != nil {
		return fmt.Errorf("read key backup secret: %w", err)
	}
	bk, err := backup.MegolmBackupKeyFromBytes(raw)
	if err != nil {
		return fmt.Errorf("parse key backup secret: %w", err)
	}
	app.backupKey = bk
	return app.refreshKeyBackup(ctx, true)
}

// refreshKeyBackup downloads room keys from the server-side key backup. Throttled unless forced.
func (app *App) refreshKeyBackup(ctx context.Context, force bool) error {
	app.backupMu.Lock()
	defer app.backupMu.Unlock()
	if app.backupKey == nil {
		return errors.New("key backup not available")
	}
	if !force && time.Since(app.lastBackupFetch) < 2*time.Minute {
		return nil
	}
	app.lastBackupFetch = time.Now()
	version, err := app.crypto.Machine().DownloadAndStoreLatestKeyBackup(ctx, app.backupKey)
	if err != nil {
		app.backupStatus = "key backup download failed: " + err.Error()
		return err
	}
	app.backupStatus = fmt.Sprintf("key backup version %s imported at %s", version, time.Now().UTC().Format(time.RFC3339))
	app.log.Info().Str("version", string(version)).Msg("imported room keys from key backup")
	return nil
}

// Run syncs until ctx ends or the homeserver rejects the session.
func (app *App) Run(ctx context.Context) error {
	go app.periodic(ctx)
	for {
		err := app.cli.SyncWithContext(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, mautrix.MUnknownToken) {
			return fmt.Errorf("sync: %w", err)
		}
		app.log.Error().Err(err).Msg("sync stopped, retrying in 10s")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
}

func (app *App) periodic(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if app.backupKey != nil {
				_ = app.refreshKeyBackup(ctx, true)
			}
		}
	}
}

func (app *App) Close() {
	app.uploads.clear()
	_ = app.crypto.Close()
}

func (app *App) onSync(ctx context.Context, resp *mautrix.RespSync, since string) bool {
	app.lastSyncOK.Store(time.Now().Unix())
	for roomID, room := range resp.Rooms.Join {
		if app.cfg.ExcludedRoomIDs.contains(roomID) {
			continue
		}
		if app.rooms.NoteJoined(roomID, app.ready.Load()) {
			go app.loadJoinedRoom(context.WithoutCancel(ctx), roomID)
		}
		if room.UnreadNotifications != nil {
			app.rooms.SetUnread(ctx, roomID, room.UnreadNotifications.NotificationCount, room.UnreadNotifications.HighlightCount)
		}
	}
	for roomID := range resp.Rooms.Leave {
		app.rooms.Forget(roomID)
	}
	for roomID := range resp.Rooms.Invite {
		app.rooms.AddInvite(roomID)
	}
	if !app.ready.Load() && app.starting.CompareAndSwap(false, true) {
		// First sync finished: load the room list and start history indexing in the background.
		go func() {
			ctx := context.WithoutCancel(ctx)
			app.rooms.LoadAll(ctx)
			app.ready.Store(true)
			app.log.Info().Int("rooms", app.rooms.Count()).Msg("ready")
			// Rooms that changed while LoadAll ran were only marked, not reloaded.
			app.rooms.ReloadDirty(ctx)
			app.syncSenderNames(ctx)
			app.backfillAll(ctx)
		}()
	}
	return true
}

// memberIsAvatarOnly reports whether a live timeline m.room.member event kept
// the same membership and display name (e.g. an avatar-only update), which
// cannot change RoomInfo. State-section events from gappy syncs are never
// skipped because PrevContent may reflect a collapsed intermediate event.
func memberIsAvatarOnly(evt *event.Event) bool {
	if evt.Mautrix.EventSource&event.SourceState != 0 || evt.Unsigned.PrevContent == nil {
		return false
	}
	cur, ok := evt.Content.Parsed.(*event.MemberEventContent)
	if !ok {
		return false
	}
	_ = evt.Unsigned.PrevContent.ParseRaw(evt.Type)
	prev, ok := evt.Unsigned.PrevContent.Parsed.(*event.MemberEventContent)
	return ok && prev.Membership == cur.Membership && prev.Displayname == cur.Displayname
}

// onMemberChange keeps indexed sender names in line with display name changes.
func (app *App) onMemberChange(ctx context.Context, evt *event.Event) {
	if evt.StateKey == nil {
		return
	}
	if evt.Content.Parsed == nil {
		_ = evt.Content.ParseRaw(evt.Type)
	}
	content, ok := evt.Content.Parsed.(*event.MemberEventContent)
	if !ok || content.Membership != event.MembershipJoin {
		return
	}
	name := content.Displayname
	if name == "" {
		name, _, _ = id.UserID(*evt.StateKey).Parse()
	}
	if evt.Mautrix.EventSource&event.SourceState == 0 && evt.Unsigned.PrevContent != nil {
		_ = evt.Unsigned.PrevContent.ParseRaw(evt.Type)
		if p, ok := evt.Unsigned.PrevContent.Parsed.(*event.MemberEventContent); ok && p.Membership == event.MembershipJoin {
			prevName := p.Displayname
			if prevName == "" {
				prevName, _, _ = id.UserID(*evt.StateKey).Parse()
			}
			if prevName == name {
				return // avatar-only or no-op profile update
			}
		}
	}
	var err error
	func() {
		app.senderMu.Lock()
		defer app.senderMu.Unlock()
		err = app.store.RenameSender(ctx, evt.RoomID.String(), *evt.StateKey, name)
	}()
	if err != nil {
		app.log.Warn().Err(err).Stringer("room_id", evt.RoomID).Msg("failed to update sender name")
	}
}

// loadJoinedRoom adds a room joined while the server is running to the room list and indexes its history.
func (app *App) loadJoinedRoom(ctx context.Context, roomID id.RoomID) {
	defer app.rooms.FinishLoading(roomID)
	app.rooms.mu.RLock()
	startDirty := app.rooms.dirtyGen[roomID]
	startLeave := app.rooms.leaveGen[roomID]
	app.rooms.mu.RUnlock()
	app.rooms.loadSem <- struct{}{}
	defer func() { <-app.rooms.loadSem }()
	if _, err := app.rooms.loadAt(ctx, roomID, true, startDirty, startLeave, false); err != nil {
		app.log.Warn().Err(err).Stringer("room_id", roomID).Msg("failed to load joined room")
		return
	}
	app.backfillOnce(ctx, roomID)
}

func (app *App) onEvent(ctx context.Context, evt *event.Event) {
	if evt.RoomID == "" || app.cfg.ExcludedRoomIDs.contains(evt.RoomID) {
		return
	}
	if evt.Type == event.AccountDataRoomTags {
		app.rooms.SetTags(evt.RoomID, evt)
		return
	}
	if evt.Type.Class == event.StateEventType || evt.StateKey != nil {
		if evt.Type == event.StateMember {
			if evt.Content.Parsed == nil {
				_ = evt.Content.ParseRaw(evt.Type)
			}
			if !memberIsAvatarOnly(evt) {
				app.rooms.MarkDirty(ctx, evt.RoomID)
			}
			// Before ready, syncSenderNames reconciles the index once after LoadAll.
			if evt.StateKey != nil && app.ready.Load() {
				app.onMemberChange(ctx, evt)
			}
			return
		}
		if stateAffectsRoomInfo(evt.Type) {
			app.rooms.MarkDirty(ctx, evt.RoomID)
		}
		return
	}
	if evt.Type == event.EventEncrypted {
		return // handled after decryption
	}
	if evt.Type.Class != event.MessageEventType {
		return
	}
	app.ingest(ctx, evt)
	app.notifyWaiters(evt)
}

// ingest updates the search index and room activity for a timeline event.
func (app *App) ingest(ctx context.Context, evt *event.Event) {
	if app.cfg.ExcludedRoomIDs.contains(evt.RoomID) {
		return
	}
	var msg *Message
	func() {
		app.senderMu.RLock()
		defer app.senderMu.RUnlock()
		msg = app.toMessage(ctx, evt)
		if msg == nil {
			return
		}
		switch msg.Kind {
		case "redaction", "edit", "reaction", "undecryptable", "membership", "room_name", "room_topic", "deleted":
		default:
			_ = app.store.Index(ctx, msg)
		}
	}()
	if msg == nil {
		return
	}
	switch msg.Kind {
	case "redaction":
		_ = app.store.Delete(ctx, evt.RoomID, msg.Redacts)
	case "edit":
		_ = app.store.UpdateBody(ctx, evt.RoomID, msg.Edits, msg.Sender, msg.Body)
	case "reaction", "undecryptable", "membership", "room_name", "room_topic", "deleted":
	default:
		app.rooms.Touch(ctx, evt.RoomID, msg)
	}
}

func (app *App) addWaiter(room id.RoomID) (int, chan *event.Event) {
	app.waitMu.Lock()
	defer app.waitMu.Unlock()
	app.waitSeq++
	ch := make(chan *event.Event, 64)
	app.waiters[app.waitSeq] = &waiter{room: room, ch: ch}
	return app.waitSeq, ch
}

func (app *App) removeWaiter(n int) {
	app.waitMu.Lock()
	defer app.waitMu.Unlock()
	delete(app.waiters, n)
}

func (app *App) notifyWaiters(evt *event.Event) {
	if app.cfg.ExcludedRoomIDs.contains(evt.RoomID) {
		return
	}
	app.waitMu.Lock()
	defer app.waitMu.Unlock()
	for _, w := range app.waiters {
		if w.room == "" || w.room == evt.RoomID {
			select {
			case w.ch <- evt:
			default:
			}
		}
	}
}

// decryptIfNeeded parses the content and decrypts history events, pulling keys from backup if missing.
func (app *App) decryptIfNeeded(ctx context.Context, evt *event.Event) *event.Event {
	if err := evt.Content.ParseRaw(evt.Type); err != nil && !errors.Is(err, event.ErrContentAlreadyParsed) {
		app.log.Debug().Err(err).Stringer("event_id", evt.ID).Msg("failed to parse event content")
	}
	if evt.Type != event.EventEncrypted {
		return evt
	}
	dec, err := app.crypto.Decrypt(ctx, evt)
	if err == nil {
		return dec
	}
	if app.backupKey != nil && strings.Contains(err.Error(), "no session") {
		if app.refreshKeyBackup(ctx, false) == nil {
			if dec, err = app.crypto.Decrypt(ctx, evt); err == nil {
				return dec
			}
		}
	}
	return evt
}

// fetchHistory pages backwards from `from` (empty = latest) and returns decrypted events oldest-first.
func (app *App) fetchHistory(ctx context.Context, roomID id.RoomID, from string, limit int) ([]*event.Event, string, error) {
	if err := app.cfg.ExcludedRoomIDs.check(roomID); err != nil {
		return nil, "", err
	}
	resp, err := app.cli.Messages(ctx, roomID, from, "", mautrix.DirectionBackward, nil, limit)
	if err != nil {
		return nil, "", err
	}
	events := make([]*event.Event, 0, len(resp.Chunk))
	for i := len(resp.Chunk) - 1; i >= 0; i-- {
		evt := resp.Chunk[i]
		if evt == nil {
			continue
		}
		if err := checkEventRoom(evt, roomID); err != nil {
			return nil, "", err
		}
		evt.RoomID = roomID
		events = append(events, app.decryptIfNeeded(ctx, evt))
	}
	next := resp.End
	if len(resp.Chunk) == 0 {
		next = ""
	}
	return events, next, nil
}

func (app *App) backfillAll(ctx context.Context) {
	if app.cfg.BackfillPerRoom <= 0 {
		return
	}
	for _, room := range app.rooms.List() {
		if ctx.Err() != nil {
			return
		}
		if app.backfillOnce(ctx, room.ID) {
			time.Sleep(300 * time.Millisecond)
		}
	}
	app.log.Info().Msg("initial history indexing finished")
}

// backfillOnce indexes a room's history unless that already happened. It reports whether it did the work.
func (app *App) backfillOnce(ctx context.Context, roomID id.RoomID) bool {
	if app.cfg.BackfillPerRoom <= 0 || app.cfg.ExcludedRoomIDs.contains(roomID) {
		return false
	}
	if done, _ := app.store.GetKV(ctx, "backfilled:"+roomID.String()); done != "" {
		return false
	}
	n, err := app.backfillRoom(ctx, roomID, app.cfg.BackfillPerRoom)
	if err != nil {
		app.log.Warn().Err(err).Stringer("room_id", roomID).Msg("backfill failed")
		return false
	}
	_ = app.store.MarkBackfilled(ctx, roomID)
	app.log.Debug().Stringer("room_id", roomID).Int("events", n).Msg("backfilled room")
	return true
}

func (app *App) backfillRoom(ctx context.Context, roomID id.RoomID, max int) (int, error) {
	from, total := "", 0
	for total < max {
		page := min(100, max-total)
		events, next, err := app.fetchHistory(ctx, roomID, from, page)
		if err != nil {
			return total, err
		}
		for _, evt := range events {
			app.ingest(ctx, evt)
		}
		total += len(events)
		if next == "" || len(events) == 0 {
			break
		}
		from = next
	}
	return total, nil
}

// verifyLogin checks a username and password against the homeserver by logging in and
// immediately logging out again. Only the account this server runs as may sign in.
func (app *App) verifyLogin(ctx context.Context, user, password string) (bool, error) {
	user = strings.TrimSpace(user)
	uid := id.UserID(user)
	if !strings.HasPrefix(user, "@") {
		uid = id.NewUserID(strings.ToLower(user), app.cli.UserID.Homeserver())
	}
	if uid != app.cli.UserID {
		return false, nil
	}
	tmp, err := mautrix.NewClient(app.cfg.Homeserver, "", "")
	if err != nil {
		return false, err
	}
	tmp.Client.CheckRedirect = matrixRedirect
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	resp, err := tmp.Login(ctx, &mautrix.ReqLogin{
		Type:                     mautrix.AuthTypePassword,
		Identifier:               mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: uid.String()},
		Password:                 password,
		InitialDeviceDisplayName: "Matrix MCP sign-in check",
		StoreCredentials:         true,
	})
	if err != nil {
		if errors.Is(err, mautrix.MForbidden) {
			return false, nil
		}
		if errors.Is(err, mautrix.MLimitExceeded) {
			return false, errors.New("the homeserver is rate limiting logins, try again in a minute")
		}
		return false, err
	}
	logoutCtx, cancelLogout := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelLogout()
	if _, err := tmp.Logout(logoutCtx); err != nil {
		app.log.Warn().Err(err).Stringer("device_id", resp.DeviceID).Msg("could not log out the sign-in check session")
	}
	return resp.UserID == app.cli.UserID, nil
}

// hideTyping hides the typing indicator that set_typing showed in a room, because
// homeservers keep it on after a message is sent. If that fails, it times out.
func (app *App) hideTyping(ctx context.Context, roomID id.RoomID) {
	until, shown := app.typing.LoadAndDelete(roomID)
	if !shown || time.Now().After(until.(time.Time)) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := app.cli.UserTyping(ctx, roomID, false, 0); err != nil {
		app.log.Warn().Err(err).Stringer("room_id", roomID).Msg("Failed to hide the typing indicator")
	}
}
