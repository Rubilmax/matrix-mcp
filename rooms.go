package main

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

var knownNetworks = []string{"messenger", "instagram", "whatsapp", "discord", "imessage", "signal", "telegram", "gmessages", "slack", "linkedin"}

type RoomInfo struct {
	ID          id.RoomID `json:"room_id"`
	Name        string    `json:"name"`
	Network     string    `json:"network,omitempty"`
	Kind        string    `json:"kind"` // dm, group, bridge_bot, space
	Topic       string    `json:"topic,omitempty"`
	Alias       string    `json:"alias,omitempty"`
	Members     int       `json:"members"`
	Encrypted   bool      `json:"encrypted"`
	Tags        []string  `json:"tags,omitempty"`
	LastTime    string    `json:"last_activity,omitempty"`
	LastSender  string    `json:"last_sender,omitempty"`
	LastPreview string    `json:"last_message,omitempty"`
	LastFromMe  bool      `json:"last_sender_is_me,omitempty"`
	Unread      int       `json:"unread,omitempty"`
	Highlights  int       `json:"mentions,omitempty"`
	BotUser     id.UserID `json:"bridge_bot,omitempty"`

	lastTS                   int64
	dirty                    bool
	joined                   bool // this account's own membership is join
	possibleBridgeManagement bool
}

type RoomCache struct {
	app        *App
	exclusions roomExclusions
	mu         sync.RWMutex
	rooms      map[id.RoomID]*RoomInfo
	invites    map[id.RoomID]bool
	loading    map[id.RoomID]bool // rooms joined while running that are being loaded
	loadSem    chan struct{}
	act        map[id.RoomID]*activity
	// upgradeWarned holds rooms already warned about an excluded predecessor.
	upgradeWarned map[id.RoomID]bool
	// reloading holds rooms with a queued or running background reload.
	reloading map[id.RoomID]bool
	dirtyGen  map[id.RoomID]uint64
	loadedGen map[id.RoomID]uint64
	leaveGen  map[id.RoomID]uint64
}

func NewRoomCache(app *App) *RoomCache {
	act, err := app.store.LoadActivity(context.Background())
	if err != nil {
		app.log.Warn().Err(err).Msg("failed to load room activity")
		act = map[id.RoomID]*activity{}
	}
	return &RoomCache{
		app: app, exclusions: app.cfg.ExcludedRoomIDs, rooms: map[id.RoomID]*RoomInfo{}, invites: map[id.RoomID]bool{},
		loading: map[id.RoomID]bool{}, loadSem: make(chan struct{}, 4), act: act,
		reloading: map[id.RoomID]bool{}, dirtyGen: map[id.RoomID]uint64{},
		loadedGen: map[id.RoomID]uint64{}, leaveGen: map[id.RoomID]uint64{},
	}
}

func networkOf(userID id.UserID) (network string, isBot bool) {
	localpart := bridgeLocalpart(userID)
	for _, n := range knownNetworks {
		// matrix-appservice-discord uses @_discord_bot and @_discord_<id>.
		if localpart == n+"bot" || localpart == n+"_bot" {
			return n, true
		}
		if strings.HasPrefix(localpart, n+"_") {
			return n, false
		}
	}
	return "", false
}

// bridgeLocalpart normalizes a user ID's localpart for bridge namespace matching.
func bridgeLocalpart(userID id.UserID) string {
	localpart, _, _ := userID.Parse()
	return strings.TrimLeft(strings.ToLower(localpart), "_")
}

func (rc *RoomCache) LoadAll(ctx context.Context) error {
	resp, err := rc.app.cli.JoinedRooms(ctx)
	if err != nil {
		rc.app.log.Error().Err(err).Msg("failed to list joined rooms")
		return err
	}
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for _, roomID := range resp.JoinedRooms {
		if rc.exclusions.contains(roomID) {
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		}
		wg.Add(1)
		go func(roomID id.RoomID) {
			defer wg.Done()
			defer func() { <-sem }()
			if _, err := rc.load(ctx, roomID, true); err != nil {
				rc.app.log.Warn().Err(err).Stringer("room_id", roomID).Msg("failed to load room")
			}
		}(roomID)
	}
	wg.Wait()
	return ctx.Err()
}

func (rc *RoomCache) fetchState(ctx context.Context, roomID id.RoomID, seedMembers bool, startDirty uint64) (mautrix.RoomStateMap, error) {
	evts, err := rc.app.cli.StateAsArray(ctx, roomID)
	if err != nil {
		return nil, err
	}
	state := mautrix.RoomStateMap{}
	for _, evt := range evts {
		if evt == nil || evt.StateKey == nil {
			continue
		}
		if evt.RoomID == "" {
			evt.RoomID = roomID
		}
		if state[evt.Type] == nil {
			state[evt.Type] = map[string]*event.Event{}
		}
		state[evt.Type][*evt.StateKey] = evt
	}
	if rc.app.cli.StateStore != nil {
		// Mirror cli.State: parse non-member room state (notably m.room.encryption)
		// before calling UpdateStateStore, so join_room -> send_message encrypts
		// even before /sync delivers the state events.
		if pls := state[event.StatePowerLevels][""]; pls != nil {
			_ = pls.Content.ParseRaw(pls.Type)
			if c, ok := pls.Content.Parsed.(*event.PowerLevelsEventContent); ok {
				c.CreateEvent = state[event.StateCreate][""]
			}
		}
		for evtType, byKey := range state {
			if evtType == event.StateMember {
				continue
			}
			for _, evt := range byKey {
				_ = evt.Content.ParseRaw(evt.Type)
				mautrix.UpdateStateStore(ctx, rc.app.cli.StateStore, evt)
			}
		}
		if seedMembers {
			rc.mu.RLock()
			stale := rc.dirtyGen[roomID] != startDirty
			refreshExisting := !rc.app.ready.Load() && !stale
			rc.mu.RUnlock()
			rc.app.senderMu.Lock()
			for stateKey, evt := range state[event.StateMember] {
				uid := id.UserID(stateKey)
				_ = evt.Content.ParseRaw(evt.Type)
				c, ok := evt.Content.Parsed.(*event.MemberEventContent)
				if !ok {
					continue
				}
				if !refreshExisting {
					if existing, err := rc.app.cli.StateStore.TryGetMember(ctx, roomID, uid); err != nil {
						continue
					} else if existing != nil && (stale || existing.Membership == c.Membership) {
						continue
					}
				}
				_ = rc.app.cli.StateStore.SetMember(ctx, roomID, uid, c)
			}
			rc.app.senderMu.Unlock()
		}
	}
	return state, nil
}

func (rc *RoomCache) load(ctx context.Context, roomID id.RoomID, seedMembers bool) (*RoomInfo, error) {
	rc.mu.RLock()
	startDirty := rc.dirtyGen[roomID]
	startLeave := rc.leaveGen[roomID]
	rc.mu.RUnlock()
	return rc.loadAt(ctx, roomID, seedMembers, startDirty, startLeave, false)
}

func (rc *RoomCache) loadAt(ctx context.Context, roomID id.RoomID, seedMembers bool, startDirty, startLeave uint64, fromWorker bool) (*RoomInfo, error) {
	if err := rc.exclusions.check(roomID); err != nil {
		return nil, err
	}
	state, err := rc.fetchState(ctx, roomID, seedMembers, startDirty)
	if err != nil {
		return nil, err
	}
	info := rc.roomInfo(roomID, state)
	if create := state[event.StateCreate][""]; create != nil {
		if c, ok := create.Content.Parsed.(*event.CreateEventContent); ok && rc.exclusions.contains(c.GetPredecessor().RoomID) && rc.markUpgradeWarned(roomID) {
			// The policy only covers listed IDs; a replacement room must be added explicitly.
			rc.app.log.Warn().Stringer("room_id", roomID).Stringer("predecessor", c.GetPredecessor().RoomID).
				Msg("room upgraded from an excluded room is not excluded; add its ID to EXCLUDED_ROOM_IDS")
		}
	}
	var cp RoomInfo
	startWorker := false
	rc.mu.Lock()
	if rc.leaveGen[roomID] != startLeave {
		// Left while State() was in flight; do not restore the room.
		cp = *info
		rc.mu.Unlock()
		return &cp, nil
	}
	old, exists := rc.rooms[roomID]
	if fromWorker && !exists {
		cp = *info
		rc.mu.Unlock()
		return &cp, nil
	}
	if exists && startDirty < rc.loadedGen[roomID] {
		// A newer load already published; do not overwrite it with stale state.
		cp = *old
		rc.mu.Unlock()
		return &cp, nil
	}
	if exists {
		info.Tags = old.Tags
	}
	if rc.loadedGen == nil {
		rc.loadedGen = map[id.RoomID]uint64{}
	}
	rc.loadedGen[roomID] = startDirty
	if rc.dirtyGen[roomID] != startDirty {
		info.dirty = true
	}
	rc.applyActivity(info)
	rc.rooms[roomID] = info
	delete(rc.invites, roomID)
	cp = *info
	if !fromWorker && info.dirty && rc.app != nil && rc.app.ready.Load() {
		if _, running := rc.reloading[roomID]; !running {
			startWorker = rc.scheduleReloadLocked(roomID)
		}
	}
	rc.mu.Unlock()
	if startWorker {
		rc.startReloadWorker(ctx, roomID)
	}
	return &cp, nil
}

// markUpgradeWarned reports whether this is the first warning for roomID.
func (rc *RoomCache) markUpgradeWarned(roomID id.RoomID) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.upgradeWarned[roomID] {
		return false
	}
	if rc.upgradeWarned == nil {
		rc.upgradeWarned = map[id.RoomID]bool{}
	}
	rc.upgradeWarned[roomID] = true
	return true
}

func (rc *RoomCache) roomInfo(roomID id.RoomID, state mautrix.RoomStateMap) *RoomInfo {
	me := rc.app.cli.UserID
	info := &RoomInfo{ID: roomID}
	get := func(t event.Type) *event.Event {
		if m, ok := state[t]; ok {
			return m[""]
		}
		return nil
	}
	parse := func(evt *event.Event) {
		if evt != nil {
			_ = evt.Content.ParseRaw(evt.Type)
		}
	}
	if evt := get(event.StateRoomName); evt != nil {
		parse(evt)
		if c, ok := evt.Content.Parsed.(*event.RoomNameEventContent); ok {
			info.Name = c.Name
		}
	}
	if evt := get(event.StateTopic); evt != nil {
		parse(evt)
		if c, ok := evt.Content.Parsed.(*event.TopicEventContent); ok {
			info.Topic = c.Topic
		}
	}
	if evt := get(event.StateCanonicalAlias); evt != nil {
		parse(evt)
		if c, ok := evt.Content.Parsed.(*event.CanonicalAliasEventContent); ok {
			info.Alias = c.Alias.String()
		}
	}
	info.Encrypted = get(event.StateEncryption) != nil
	if evt := get(event.StateCreate); evt != nil {
		parse(evt)
		if c, ok := evt.Content.Parsed.(*event.CreateEventContent); ok && c.Type == event.RoomTypeSpace {
			info.Kind = "space"
		}
	}
	// Portal rooms carry bridge state; a bridge bot's management room does not.
	portal := false
	portalBots := make(map[id.UserID]bool)
	for _, bt := range []event.Type{event.StateBridge, event.StateHalfShotBridge} {
		for _, evt := range state[bt] {
			portal = true
			parse(evt)
			if c, ok := evt.Content.Parsed.(*event.BridgeEventContent); ok {
				if c.Protocol.ID != "" {
					info.Network = normalizeNetwork(c.Protocol.ID)
				}
				if c.Channel.ID != "" && c.BridgeBot != "" && evt.Sender == c.BridgeBot {
					portalBots[c.BridgeBot] = true
				}
			}
		}
	}
	var others []id.UserID
	for stateKey, evt := range state[event.StateMember] {
		parse(evt)
		c, ok := evt.Content.Parsed.(*event.MemberEventContent)
		if !ok || (c.Membership != event.MembershipJoin && c.Membership != event.MembershipInvite) {
			continue
		}
		info.Members++
		uid := id.UserID(stateKey)
		if uid == me && c.Membership == event.MembershipJoin {
			info.joined = true
		}
		if uid != me {
			others = append(others, uid)
		}
	}
	var bot id.UserID
	ghosts := 0
	for _, uid := range others {
		if rc.app.isBridgeBot(uid) && !portalBots[uid] {
			info.possibleBridgeManagement = true
		}
		n, isBot := networkOf(uid)
		if n != "" && info.Network == "" {
			info.Network = n
		}
		if isBot {
			bot = uid
		} else if n != "" {
			ghosts++
		}
	}
	if info.Kind == "" {
		info.Kind = classifyRoom(len(others), bot != "", ghosts, portal)
		if info.Kind == "bridge_bot" {
			info.BotUser = bot
		}
	}
	if info.Name == "" {
		var names []string
		for _, uid := range others {
			if uid == bot && info.Kind != "bridge_bot" {
				continue
			}
			if evt := state[event.StateMember][uid.String()]; evt != nil {
				if c, ok := evt.Content.Parsed.(*event.MemberEventContent); ok && c.Displayname != "" {
					names = append(names, c.Displayname)
					continue
				}
			}
			names = append(names, uid.String())
		}
		sort.Strings(names)
		if len(names) > 4 {
			names = append(names[:4], fmt.Sprintf("and %d others", len(names)-4))
		}
		info.Name = strings.Join(names, ", ")
		if info.Name == "" {
			info.Name = roomID.String()
		}
	}

	return info
}

// classifyRoom picks the kind of a non-space room from its other members.
// A room shared only with a bridge bot is its management room unless it has
// bridge state: bridged channels (e.g. Discord guild channels, whose ghosts
// are not room members) look the same but deliver messages to real people.
func classifyRoom(others int, hasBot bool, ghosts int, portal bool) string {
	switch {
	case others == 1 && hasBot && !portal:
		return "bridge_bot"
	case others == 1 && hasBot:
		return "group"
	case others == 1 || (others == 2 && hasBot && ghosts == 1):
		return "dm"
	default:
		return "group"
	}
}

func normalizeNetwork(protocol string) string {
	p := strings.ToLower(protocol)
	switch {
	case strings.Contains(p, "instagram"):
		return "instagram"
	case strings.Contains(p, "facebook"), strings.Contains(p, "messenger"), p == "meta":
		return "messenger"
	case strings.Contains(p, "whatsapp"):
		return "whatsapp"
	case strings.Contains(p, "discord"):
		return "discord"
	case strings.Contains(p, "imessage"):
		return "imessage"
	}
	return p
}

// applyActivity copies persisted activity into info. Caller holds rc.mu.
func (rc *RoomCache) applyActivity(info *RoomInfo) {
	if a, ok := rc.act[info.ID]; ok {
		info.lastTS = a.TS
		if a.TS > 0 {
			info.LastTime = fmtTS(a.TS)
		}
		info.LastPreview = a.Preview
		info.LastSender = a.Sender
		info.LastFromMe = a.Sender == "me"
		info.Unread = a.Unread
		info.Highlights = a.Highlights
	}
}

func (rc *RoomCache) Get(ctx context.Context, roomID id.RoomID) (*RoomInfo, error) {
	if err := rc.exclusions.check(roomID); err != nil {
		return nil, err
	}
	rc.mu.RLock()
	info, ok := rc.rooms[roomID]
	var cp RoomInfo
	fresh := ok && !info.dirty
	if fresh {
		cp = *info
	}
	startDirty := rc.dirtyGen[roomID]
	startLeave := rc.leaveGen[roomID]
	rc.mu.RUnlock()
	if fresh {
		return &cp, nil
	}
	return rc.loadAt(ctx, roomID, !ok, startDirty, startLeave, false)
}

// stateAffectsRoomInfo reports whether a state event type changes what load puts in RoomInfo.
func stateAffectsRoomInfo(t event.Type) bool {
	switch t {
	case event.StateRoomName, event.StateTopic, event.StateCanonicalAlias, event.StateEncryption,
		event.StateCreate, event.StateBridge, event.StateHalfShotBridge, event.StateMember:
		return true
	}
	return false
}

// MarkDirty flags a room for reload and, once the initial load is done, reloads
// it in the background so List (and lookups by name) show current names.
func (rc *RoomCache) MarkDirty(ctx context.Context, roomID id.RoomID) {
	rc.mu.Lock()
	if rc.dirtyGen == nil {
		rc.dirtyGen = map[id.RoomID]uint64{}
	}
	rc.dirtyGen[roomID]++
	info, ok := rc.rooms[roomID]
	if ok {
		info.dirty = true
	}
	startWorker := false
	if ok && rc.app != nil && rc.app.ready.Load() {
		startWorker = rc.scheduleReloadLocked(roomID)
	}
	rc.mu.Unlock()
	if startWorker {
		rc.startReloadWorker(ctx, roomID)
	}
}

// ReloadDirty schedules a background reload of every dirty room, e.g. rooms
// marked while the initial load was running.
func (rc *RoomCache) ReloadDirty(ctx context.Context) {
	rc.mu.Lock()
	var toStart []id.RoomID
	for roomID, info := range rc.rooms {
		if info.dirty && rc.scheduleReloadLocked(roomID) {
			toStart = append(toStart, roomID)
		}
	}
	rc.mu.Unlock()
	for _, roomID := range toStart {
		rc.startReloadWorker(ctx, roomID)
	}
}

// scheduleReloadLocked marks roomID as needing a background reload and reports
// whether the caller should spawn a worker. Caller holds rc.mu.
func (rc *RoomCache) scheduleReloadLocked(roomID id.RoomID) bool {
	if rc.reloading == nil {
		rc.reloading = map[id.RoomID]bool{}
	}
	if _, running := rc.reloading[roomID]; running {
		rc.reloading[roomID] = true // load again when the current reload finishes
		return false
	}
	rc.reloading[roomID] = false
	return true
}

// startReloadWorker refreshes a room in the background. Reloads share loadSem
// with rooms joined at runtime, and each room has at most one reload in flight:
// a change that arrives while it runs makes it load once more afterwards, so the
// last change is never lost. A failed reload leaves the room dirty (Get still
// retries it) but is not retried in the background until the room changes again.
func (rc *RoomCache) startReloadWorker(ctx context.Context, roomID id.RoomID) {
	rc.app.startBackground(context.WithoutCancel(ctx), func(ctx context.Context) {
		select {
		case rc.loadSem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-rc.loadSem }()
		for {
			rc.mu.Lock()
			info, ok := rc.rooms[roomID]
			if !ok || !info.dirty {
				// Reloaded meanwhile (Get) or forgotten.
				delete(rc.reloading, roomID)
				rc.mu.Unlock()
				return
			}
			startDirty := rc.dirtyGen[roomID]
			startLeave := rc.leaveGen[roomID]
			rc.reloading[roomID] = false
			rc.mu.Unlock()
			_, err := rc.loadAt(ctx, roomID, false, startDirty, startLeave, true)
			if err != nil {
				rc.app.log.Warn().Err(err).Stringer("room_id", roomID).Msg("failed to reload room")
			}
			rc.mu.Lock()
			info, ok = rc.rooms[roomID]
			newer := rc.dirtyGen[roomID] != startDirty
			unloaded := rc.loadedGen[roomID] < rc.dirtyGen[roomID]
			again := ok && unloaded && (newer || (err == nil && info.dirty))
			if again {
				info.dirty = true
			} else {
				delete(rc.reloading, roomID)
			}
			rc.mu.Unlock()
			if !again {
				return
			}
		}
	})
}

func (rc *RoomCache) Forget(roomID id.RoomID) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.leaveGen == nil {
		rc.leaveGen = map[id.RoomID]uint64{}
	}
	rc.leaveGen[roomID]++
	delete(rc.rooms, roomID)
	delete(rc.invites, roomID)
	delete(rc.loading, roomID)
	delete(rc.loadedGen, roomID)
}

func (rc *RoomCache) AddInvite(roomID id.RoomID) {
	if rc.exclusions.contains(roomID) {
		return
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if _, joined := rc.rooms[roomID]; !joined {
		rc.invites[roomID] = true
	}
}

// NoteJoined records that the account is joined to a room, so it is no longer a pending invite.
// It returns true when the room is new to the cache and the caller should load it; the caller
// must then call FinishLoading. With loadNew false (during startup, when LoadAll covers every
// joined room) it only clears the invite.
func (rc *RoomCache) NoteJoined(roomID id.RoomID, loadNew bool) bool {
	if rc.exclusions.contains(roomID) {
		return false
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	delete(rc.invites, roomID)
	if _, known := rc.rooms[roomID]; known || rc.loading[roomID] || !loadNew {
		return false
	}
	rc.loading[roomID] = true
	return true
}

// FinishLoading ends a load started by NoteJoined. A failed load is retried on the room's next sync.
func (rc *RoomCache) FinishLoading(roomID id.RoomID) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	delete(rc.loading, roomID)
}

func (rc *RoomCache) Invites() []id.RoomID {
	rc.mu.RLock()
	defer rc.mu.RUnlock()
	out := make([]id.RoomID, 0, len(rc.invites))
	for r := range rc.invites {
		if !rc.exclusions.contains(r) {
			out = append(out, r)
		}
	}
	return out
}

func (rc *RoomCache) Count() int {
	rc.mu.RLock()
	defer rc.mu.RUnlock()
	return len(rc.rooms)
}

func (rc *RoomCache) activityFor(roomID id.RoomID) *activity {
	a, ok := rc.act[roomID]
	if !ok {
		a = &activity{}
		rc.act[roomID] = a
	}
	return a
}

func (rc *RoomCache) SetUnread(ctx context.Context, roomID id.RoomID, unread, highlights int) {
	if rc.exclusions.contains(roomID) {
		return
	}
	rc.mu.Lock()
	a := rc.activityFor(roomID)
	a.Unread, a.Highlights = unread, highlights
	if info, ok := rc.rooms[roomID]; ok {
		info.Unread, info.Highlights = unread, highlights
	}
	snapshot := *a
	rc.mu.Unlock()
	rc.app.store.SaveActivity(ctx, roomID, &snapshot)
}

func (rc *RoomCache) Touch(ctx context.Context, roomID id.RoomID, m *Message) {
	if rc.exclusions.contains(roomID) {
		return
	}
	rc.mu.Lock()
	a := rc.activityFor(roomID)
	if m.TS <= a.TS {
		rc.mu.Unlock()
		return
	}
	a.TS = m.TS
	preview := m.Body
	if preview == "" && m.Media != nil {
		preview = "[" + m.Kind + "] " + m.Media.Filename
	}
	if len([]rune(preview)) > 140 {
		preview = string([]rune(preview)[:140]) + "…"
	}
	a.Preview = preview
	a.Sender = m.SenderName
	if m.IsMe {
		a.Sender = "me"
	}
	if info, ok := rc.rooms[roomID]; ok {
		rc.applyActivity(info)
	}
	snapshot := *a
	rc.mu.Unlock()
	rc.app.store.SaveActivity(ctx, roomID, &snapshot)
}

func (rc *RoomCache) SetTags(roomID id.RoomID, evt *event.Event) {
	_ = evt.Content.ParseRaw(evt.Type)
	c, ok := evt.Content.Parsed.(*event.TagEventContent)
	if !ok {
		return
	}
	var tags []string
	for tag := range c.Tags {
		tags = append(tags, strings.TrimPrefix(string(tag), "m."))
	}
	sort.Strings(tags)
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if info, ok := rc.rooms[roomID]; ok {
		info.Tags = tags
	}
}

// List returns all rooms sorted by most recent activity.
func (rc *RoomCache) List() []*RoomInfo {
	rc.mu.RLock()
	out := make([]*RoomInfo, 0, len(rc.rooms))
	for _, r := range rc.rooms {
		if rc.exclusions.contains(r.ID) {
			continue
		}
		cp := *r
		out = append(out, &cp)
	}
	rc.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].lastTS > out[j].lastTS })
	return out
}

type roomTarget struct {
	id  id.RoomID
	via []string
}

func (app *App) resolveRoom(ctx context.Context, ref string) (*RoomInfo, error) {
	target, err := app.resolveRoomTarget(ctx, ref)
	if err != nil {
		return nil, err
	}
	return app.rooms.Get(ctx, target.id)
}

// resolveRoomTarget resolves aliases before any room-scoped action. The join tool
// also uses the returned servers to route a federated join to the resolved ID.
func (app *App) resolveRoomTarget(ctx context.Context, ref string) (roomTarget, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return roomTarget{}, fmt.Errorf("room is required")
	}
	if strings.HasPrefix(ref, "!") {
		roomID := id.RoomID(ref)
		return roomTarget{id: roomID}, app.cfg.ExcludedRoomIDs.check(roomID)
	}
	if strings.HasPrefix(ref, "#") {
		if err := app.checkRoomAlias(id.RoomAlias(ref)); err != nil {
			// Use the cache only to find a candidate. The room's alias list
			// confirms the mapping without resolving a portal-creating alias.
			var claims []id.RoomID
			for _, r := range app.rooms.List() {
				if r.joined && r.Alias == ref {
					claims = append(claims, r.ID)
				}
			}
			switch len(claims) {
			case 0:
				return roomTarget{}, err
			case 1:
				roomID := claims[0]
				if err := app.cfg.ExcludedRoomIDs.check(roomID); err != nil {
					return roomTarget{}, err
				}
				aliases, listErr := app.cli.GetAliases(ctx, roomID)
				if listErr != nil || aliases == nil || !slices.Contains(aliases.Aliases, id.RoomAlias(ref)) {
					return roomTarget{}, err
				}
				return roomTarget{id: roomID}, nil
			default:
				return roomTarget{}, fmt.Errorf("%d joined rooms claim alias %s; pass the room ID instead", len(claims), ref)
			}
		}
		resp, err := app.cli.ResolveAlias(ctx, id.RoomAlias(ref))
		if err != nil {
			return roomTarget{}, fmt.Errorf("resolve alias: %w", err)
		}
		return roomTarget{id: resp.RoomID, via: resp.Servers}, app.cfg.ExcludedRoomIDs.check(resp.RoomID)
	}
	needle := strings.ToLower(ref)
	var exact, partial []*RoomInfo
	for _, r := range app.rooms.List() {
		name := strings.ToLower(r.Name)
		if name == needle {
			exact = append(exact, r)
		} else if strings.Contains(name, needle) {
			partial = append(partial, r)
		}
	}
	matches := exact
	if len(matches) == 0 {
		matches = partial
	}
	switch len(matches) {
	case 0:
		if app.cfg.toolAvailable("list_rooms") {
			return roomTarget{}, fmt.Errorf("no room matches %q; use list_rooms to find it", ref)
		}
		return roomTarget{}, fmt.Errorf("no room matches %q; pass the room ID or alias instead", ref)
	case 1:
		return roomTarget{id: matches[0].ID}, app.cfg.ExcludedRoomIDs.check(matches[0].ID)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%q matches %d rooms, pass a room_id instead:", ref, len(matches))
	for i, r := range matches {
		if i == 10 {
			b.WriteString("\n…")
			break
		}
		fmt.Fprintf(&b, "\n- %s (%s, %s) %s", r.Name, r.Kind, r.Network, r.ID)
	}
	return roomTarget{}, fmt.Errorf("%s", b.String())
}
