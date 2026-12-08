package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// roomExclusions is built at startup and shared read-only by the room cache and store.
type roomExclusions map[id.RoomID]struct{}

var errExcludedRoom = errors.New("room is unavailable by policy")
var errBridgeCommandPolicy = errors.New(`text starting with "!" or a configured bridge command prefix is blocked when room exclusions are configured. For ordinary text, remove the leading prefix`)
var errRawEventPolicy = errors.New("caller-supplied raw events are disabled when room exclusions are configured")
var errBridgeManagementPolicy = errors.New("sending messages to bridge management rooms is disabled when room exclusions are configured")
var errBridgeInvitePolicy = errors.New("inviting bridge bots or bridged users is disabled when room exclusions are configured")
var errBridgeAliasPolicy = errors.New("bridge room aliases are disabled when room exclusions are configured; pass the room ID instead")
var errEventRoomMismatch = errors.New("event belongs to a different room")

// bridgeNamespaces are user and alias localpart prefixes that bridges claim by
// default, after leading underscores (matrix-appservice-discord uses _discord_).
// Using one can make a bridge create a new portal room with an ID that isn't excluded.
var bridgeNamespaces = append(append([]string{}, knownNetworks...), "irc", "meta", "facebook")

func inBridgeNamespace(localpart string) bool {
	localpart = strings.TrimLeft(strings.ToLower(localpart), "_")
	for _, network := range bridgeNamespaces {
		if strings.HasPrefix(localpart, network+"_") {
			return true
		}
	}
	return false
}

// checkRoomAlias rejects aliases in a bridge namespace before they are resolved,
// since even a directory lookup can make a bridge create the portal.
func (app *App) checkRoomAlias(alias id.RoomAlias) error {
	if len(app.cfg.ExcludedRoomIDs) == 0 {
		return nil
	}
	localpart, _, _ := strings.Cut(strings.TrimPrefix(alias.String(), "#"), ":")
	if inBridgeNamespace(localpart) {
		return errBridgeAliasPolicy
	}
	return nil
}

// checkEventRoom rejects an event whose room differs from the room it was requested for.
func checkEventRoom(evt *event.Event, roomID id.RoomID) error {
	if evt != nil && evt.RoomID != "" && evt.RoomID != roomID {
		return errEventRoomMismatch
	}
	return nil
}

func parseRoomExclusions(raw string) (roomExclusions, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	exclusions := make(roomExclusions)
	for i, value := range strings.Split(raw, ",") {
		value = strings.TrimSpace(value)
		opaque, hasSigil := strings.CutPrefix(value, "!")
		local, server, hasServer := strings.Cut(opaque, ":")
		if !hasSigil || local == "" || hasServer && server == "" ||
			strings.IndexFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
			return nil, fmt.Errorf("EXCLUDED_ROOM_IDS entry %d must be a canonical Matrix room ID starting with !", i+1)
		}
		exclusions[id.RoomID(value)] = struct{}{}
	}
	return exclusions, nil
}

func parseBridgeBotUserIDs(raw string) (map[id.UserID]struct{}, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	bots := make(map[id.UserID]struct{})
	for i, entry := range strings.Split(raw, ",") {
		bot := id.UserID(strings.TrimSpace(entry))
		localpart, server, err := bot.Parse()
		if err != nil || localpart == "" || server == "" ||
			strings.IndexFunc(bot.String(), func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
			return nil, fmt.Errorf("BRIDGE_BOT_USER_IDS entry %d must be a full Matrix user ID like @bot:example.org", i+1)
		}
		bots[bot] = struct{}{}
	}
	return bots, nil
}

func parseBridgeCommandPrefixes(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	prefixes := strings.Split(raw, ",")
	for i, prefix := range prefixes {
		prefix = strings.TrimSpace(prefix)
		if prefix == "" || strings.IndexFunc(prefix, unicode.IsControl) >= 0 {
			return nil, fmt.Errorf("BRIDGE_COMMAND_PREFIXES entry %d must be a non-empty prefix without control characters", i+1)
		}
		prefixes[i] = strings.ToLower(prefix)
	}
	return prefixes, nil
}

func (exclusions roomExclusions) contains(roomID id.RoomID) bool {
	_, excluded := exclusions[roomID]
	return excluded
}

func (exclusions roomExclusions) check(roomID id.RoomID) error {
	if exclusions.contains(roomID) {
		return errExcludedRoom
	}
	return nil
}

// resolveSendRoom returns the cached room for sending after checking live bridge
// state. The live state is only evaluated for policy and is never written to the
// state store: /sync and the room cache keep encryption state and recipients current.
func (app *App) resolveSendRoom(ctx context.Context, ref string) (*RoomInfo, error) {
	target, err := app.resolveRoomTarget(ctx, ref)
	if err != nil {
		return nil, err
	}
	room, err := app.rooms.Get(ctx, target.id)
	if err != nil || len(app.cfg.ExcludedRoomIDs) == 0 {
		return room, err
	}
	events, err := app.cli.StateAsArray(ctx, target.id)
	if err != nil {
		return nil, err
	}
	state := make(mautrix.RoomStateMap)
	for _, evt := range events {
		if evt == nil || evt.StateKey == nil {
			return nil, errors.New("invalid live room state")
		}
		evt.RoomID = target.id
		if state[evt.Type] == nil {
			state[evt.Type] = make(map[string]*event.Event)
		}
		state[evt.Type][*evt.StateKey] = evt
	}
	live := app.rooms.roomInfo(target.id, state)
	if room.possibleBridgeManagement || live.possibleBridgeManagement {
		return nil, errBridgeManagementPolicy
	}
	if live.Encrypted && !room.Encrypted {
		current := *room
		current.Encrypted = true
		return &current, nil
	}
	return room, nil
}

// checkBridgeCommandText blocks command-like bodies in every room while exclusions
// are configured. Appservices receive events from any room with one of their
// ghosts, and custom ghosts or bots can't always be recognized, so this doesn't
// depend on detecting a bridge in the room.
func (app *App) checkBridgeCommandText(body string) error {
	if len(app.cfg.ExcludedRoomIDs) == 0 {
		return nil
	}
	body = strings.TrimSpace(stripReplyFallback(strings.TrimSpace(body)))
	if strings.HasPrefix(body, "!") {
		return errBridgeCommandPolicy
	}
	body = strings.ToLower(body)
	for _, prefix := range app.cfg.BridgeCommandPrefixes {
		if strings.HasPrefix(body, prefix) {
			return errBridgeCommandPolicy
		}
	}
	return nil
}

// checkInvitees blocks inviting bridge bots, which would create new management
// rooms, and recognized bridge ghosts, which can make a bridge create a new portal.
func (app *App) checkInvitees(users []id.UserID) error {
	if len(app.cfg.ExcludedRoomIDs) == 0 {
		return nil
	}
	for _, user := range users {
		if inBridgeNamespace(bridgeLocalpart(user)) || app.isBridgeBot(user) {
			return errBridgeInvitePolicy
		}
	}
	return nil
}

func (app *App) isBridgeBot(user id.UserID) bool {
	if _, known := networkOf(user); known {
		return true
	}
	if local := bridgeLocalpart(user); local == "metabot" || local == "facebookbot" {
		return true
	}
	_, configured := app.cfg.BridgeBotUserIDs[user]
	return configured
}
