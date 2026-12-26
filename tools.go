package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"
)

const maxUploadBytes = 50 << 20
const maxInlineMediaBytes = 8 << 20

var mediaSlots = make(chan struct{}, 2)

func ptr[T any](v T) *T { return &v }

func jsonResult(v any) (*mcp.CallToolResult, any, error) {
	data, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}, nil, nil
}

func errResult(err error) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil, nil
}

// tool registers a handler returning (value, error); errors become tool errors visible to the model.
func tool[In any](s *mcp.Server, app *App, t *mcp.Tool, fn func(ctx context.Context, in In) (any, error)) {
	if !app.cfg.toolAvailable(t.Name) {
		return
	}
	app.toolNames = append(app.toolNames, t.Name)
	mcp.AddTool(s, t, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		if !app.ready.Load() && t.Name != "status" {
			return errResult(errors.New("the Matrix client is still starting up (initial sync); try again in a few seconds"))
		}
		switch t.Name {
		case "send_file", "download_media":
			select {
			case mediaSlots <- struct{}{}:
				defer func() { <-mediaSlots }()
			default:
				return errResult(errors.New("media transfers are busy; retry shortly"))
			}
		}
		out, err := fn(ctx, in)
		if err != nil {
			return errResult(err)
		}
		if r, ok := out.(*mcp.CallToolResult); ok {
			return r, nil, nil
		}
		return jsonResult(out)
	})
}

func readOnly(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, OpenWorldHint: ptr(false)}
}

func writes(title string, destructive bool) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, DestructiveHint: ptr(destructive), OpenWorldHint: ptr(true)}
}

func clamp(v, def, max int) int {
	if v <= 0 {
		return def
	}
	if v > max {
		return max
	}
	return v
}

// ---- inputs ----

type RoomArg struct {
	Room string `json:"room" jsonschema:"room ID (!id:server), alias (#alias:server) or unique part of the room name"`
}

type ListRoomsIn struct {
	Query         string `json:"query,omitempty" jsonschema:"filter by room name (case-insensitive substring)"`
	Network       string `json:"network,omitempty" jsonschema:"messenger, instagram, whatsapp, discord, imessage, or 'matrix' for native rooms"`
	Kind          string `json:"kind,omitempty" jsonschema:"dm, group, bridge_bot or space"`
	UnreadOnly    bool   `json:"unread_only,omitempty" jsonschema:"only rooms with unread messages"`
	AwaitingReply bool   `json:"awaiting_reply,omitempty" jsonschema:"only chats (dm or group) whose last message is from someone else, i.e. not answered yet"`
	ActiveAfter   string `json:"active_after,omitempty" jsonschema:"only rooms with a message at or after this date (YYYY-MM-DD or RFC 3339)"`
	ActiveBefore  string `json:"active_before,omitempty" jsonschema:"only rooms whose last message is before this date"`
	Limit         int    `json:"limit,omitempty" jsonschema:"max rooms (default 50, max 500)"`
	Offset        int    `json:"offset,omitempty" jsonschema:"skip this many matching rooms (pagination)"`
}

type ReadMessagesIn struct {
	Room         string `json:"room" jsonschema:"room ID, alias or unique part of the room name"`
	Limit        int    `json:"limit,omitempty" jsonschema:"number of events to fetch (default 30, max 200)"`
	Before       string `json:"before,omitempty" jsonschema:"pagination token from a previous call's next_before, to read older messages"`
	IncludeState bool   `json:"include_state,omitempty" jsonschema:"also include membership and room name/topic changes"`
}

type ContextIn struct {
	Room    string `json:"room" jsonschema:"room ID, alias or unique part of the room name"`
	EventID string `json:"message_id" jsonschema:"message to show context around, e.g. a search result"`
	Limit   int    `json:"limit,omitempty" jsonschema:"events before and after (default 10, max 50)"`
}

type SearchIn struct {
	Query  string `json:"query,omitempty" jsonschema:"words to search for; all must match, last word is a prefix. Optional when sender is set"`
	Room   string `json:"room,omitempty" jsonschema:"restrict to one room"`
	Sender string `json:"sender,omitempty" jsonschema:"restrict to a sender: Matrix ID, part of the display name, or 'me'"`
	Days   int    `json:"days,omitempty" jsonschema:"only messages from the last N days"`
	After  string `json:"after,omitempty" jsonschema:"only messages at or after this date (YYYY-MM-DD or RFC 3339)"`
	Before string `json:"before,omitempty" jsonschema:"only messages before this date (YYYY-MM-DD or RFC 3339)"`
	Limit  int    `json:"limit,omitempty" jsonschema:"max results (default 30, max 200)"`
}

type BackfillIn struct {
	Room  string `json:"room" jsonschema:"room ID, alias or unique part of the room name"`
	Limit int    `json:"limit,omitempty" jsonschema:"how many events back to index (default 1000, max 20000)"`
}

type SendIn struct {
	Room       string `json:"room" jsonschema:"room ID, alias or unique part of the room name"`
	Text       string `json:"text" jsonschema:"message text; Markdown is rendered unless format is plain"`
	Format     string `json:"format,omitempty" jsonschema:"markdown (default) or plain"`
	MsgType    string `json:"msgtype,omitempty" jsonschema:"text (default), notice or emote"`
	ReplyTo    string `json:"reply_to,omitempty" jsonschema:"message_id to reply to"`
	ThreadRoot string `json:"thread_root,omitempty" jsonschema:"message_id of a thread root to post into"`
}

type ReactIn struct {
	Room    string `json:"room" jsonschema:"room ID, alias or unique part of the room name"`
	EventID string `json:"message_id" jsonschema:"message to react to"`
	Emoji   string `json:"emoji" jsonschema:"reaction key, usually a single emoji"`
}

type EditIn struct {
	Room    string `json:"room" jsonschema:"room ID, alias or unique part of the room name"`
	EventID string `json:"message_id" jsonschema:"your own message to edit"`
	Text    string `json:"text" jsonschema:"new text (Markdown)"`
}

type DeleteIn struct {
	Room    string `json:"room" jsonschema:"room ID, alias or unique part of the room name"`
	EventID string `json:"message_id" jsonschema:"message to delete"`
	Reason  string `json:"reason,omitempty"`
}

type MarkReadIn struct {
	Room    string `json:"room" jsonschema:"room ID, alias or unique part of the room name"`
	EventID string `json:"message_id,omitempty" jsonschema:"mark read up to this message (default: latest)"`
}

type TypingIn struct {
	Room           string `json:"room" jsonschema:"room ID, alias or unique part of the room name"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" jsonschema:"hide it after this long (default 60, max 120)"`
	Stop           bool   `json:"stop,omitempty" jsonschema:"hide it now instead of showing it"`
}

type SendFileIn struct {
	Room       string `json:"room" jsonschema:"room ID, alias or unique part of the room name"`
	UploadID   string `json:"upload_id,omitempty" jsonschema:"ID from create_upload, after the file was uploaded to its link"`
	URL        string `json:"url,omitempty" jsonschema:"public HTTP(S) URL to download the file from"`
	Base64Data string `json:"base64_data,omitempty" jsonschema:"file contents as base64 (alternative to url)"`
	Filename   string `json:"filename,omitempty" jsonschema:"file name shown to recipients"`
	MimeType   string `json:"mime_type,omitempty" jsonschema:"MIME type; detected if empty"`
	Caption    string `json:"caption,omitempty" jsonschema:"optional caption text"`
	ReplyTo    string `json:"reply_to,omitempty" jsonschema:"message_id to reply to"`
}

type CreateUploadIn struct{}

type DownloadIn struct {
	Room    string         `json:"room" jsonschema:"room ID, alias or unique part of the room name"`
	EventID string         `json:"message_id" jsonschema:"image/video/audio/file message to download"`
	Variant string         `json:"variant,omitempty" jsonschema:"for images: thumbnail (default, longest side 768 px, cheap) or full (original resolution)"`
	Event   map[string]any `json:"event,omitempty" jsonschema:"optional raw event JSON to use instead of fetching message_id; requires decrypt_events and is unavailable with room exclusions"`
}

type DecryptIn struct {
	Room   string           `json:"room" jsonschema:"room ID, alias or unique part of the room name the events belong to"`
	Events []map[string]any `json:"events" jsonschema:"raw Matrix events (e.g. returned by the homeserver API or its database), up to 500"`
}

type JoinIn struct {
	Room string `json:"room" jsonschema:"room ID, alias, or unique room name; use the room ID for pending invites"`
}

type InviteIn struct {
	Room   string `json:"room" jsonschema:"room ID, alias or unique part of the room name"`
	UserID string `json:"user_id" jsonschema:"Matrix user ID to invite"`
}

type KickIn struct {
	Room   string `json:"room" jsonschema:"room ID, alias or unique part of the room name"`
	UserID string `json:"user_id" jsonschema:"Matrix user ID to remove"`
	Reason string `json:"reason,omitempty"`
	Ban    bool   `json:"ban,omitempty" jsonschema:"ban instead of kick"`
}

type CreateRoomIn struct {
	Name      string   `json:"name,omitempty"`
	Topic     string   `json:"topic,omitempty"`
	Invite    []string `json:"invite,omitempty" jsonschema:"Matrix user IDs to invite"`
	Direct    bool     `json:"direct,omitempty" jsonschema:"mark as a direct chat"`
	Encrypted *bool    `json:"encrypted,omitempty" jsonschema:"enable end-to-end encryption (default true)"`
	Public    bool     `json:"public,omitempty" jsonschema:"public room listed in the directory"`
}

type UpdateRoomIn struct {
	Room    string   `json:"room" jsonschema:"room ID, alias or unique part of the room name"`
	Name    *string  `json:"name,omitempty" jsonschema:"new room name"`
	Topic   *string  `json:"topic,omitempty" jsonschema:"new topic"`
	AddTags []string `json:"add_tags,omitempty" jsonschema:"tags to add, e.g. favourite, lowpriority or u.custom"`
	DelTags []string `json:"remove_tags,omitempty" jsonschema:"tags to remove"`
}

type BridgeCommandIn struct {
	Network     string `json:"network" jsonschema:"messenger, instagram, whatsapp, discord or imessage"`
	Command     string `json:"command" jsonschema:"bridge bot command, e.g. help, list-logins, search <name>, start-chat <identifier>, sync"`
	WaitSeconds int    `json:"wait_seconds,omitempty" jsonschema:"how long to collect bot replies (default 8, max 60)"`
}

type WaitIn struct {
	Room           string `json:"room,omitempty" jsonschema:"only wait for messages in this room"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" jsonschema:"max wait (default 30, max 300)"`
	IncludeOwn     bool   `json:"include_own,omitempty" jsonschema:"also return messages sent by the account itself"`
}

type APIIn struct {
	Method string `json:"method" jsonschema:"GET, POST, PUT or DELETE"`
	Path   string `json:"path" jsonschema:"path starting with /_matrix/ or /_synapse/, including query string"`
	Body   any    `json:"body,omitempty" jsonschema:"JSON request body (usually an object)"`
}

type NoArgs struct{}

// ---- registration ----

func registerTools(s *mcp.Server, app *App) {
	tool(s, app, &mcp.Tool{Name: "status", Description: "Connection, encryption and indexing status of the Matrix MCP.", Annotations: readOnly("Status")},
		func(ctx context.Context, _ NoArgs) (any, error) {
			indexed, _ := app.store.IndexedCount(ctx)
			var lastSync string
			if ts := app.lastSyncOK.Load(); ts > 0 {
				lastSync = time.Unix(ts, 0).UTC().Format(time.RFC3339)
			}
			app.backupMu.Lock()
			backupStatus := app.backupStatus
			app.backupMu.Unlock()
			return map[string]any{
				"user_id": app.cli.UserID, "device_id": app.cli.DeviceID, "ready": app.ready.Load(),
				"device_verified": app.verified.Load(), "key_backup": backupStatus,
				"last_sync": lastSync, "rooms": app.rooms.Count(), "pending_invites": app.rooms.Invites(),
				"indexed_messages": indexed, "version": version,
			}, nil
		})

	tool(s, app, &mcp.Tool{Name: "list_rooms", Description: "List joined rooms (chats) sorted by most recent activity, with network (messenger/instagram/whatsapp/discord/imessage), kind, unread counts, last message preview and last_sender_is_me. query matches room names only" + app.cfg.whenAvailable("search_messages", "; to find a chat by its content use search_messages") + ". Use awaiting_reply to find chats you have not answered.", Annotations: readOnly("List rooms")},
		func(ctx context.Context, in ListRoomsIn) (any, error) {
			limit := clamp(in.Limit, 50, 500)
			after, before, err := timeRange(in.ActiveAfter, in.ActiveBefore)
			if err != nil {
				return nil, err
			}
			q := strings.ToLower(in.Query)
			var out []*RoomInfo
			skipped, total := 0, 0
			for _, r := range app.rooms.List() {
				if q != "" && !strings.Contains(strings.ToLower(r.Name), q) {
					continue
				}
				if in.Network != "" {
					want := strings.ToLower(in.Network)
					if want == "matrix" && r.Network != "" || want != "matrix" && r.Network != want {
						continue
					}
				}
				if in.Kind != "" && r.Kind != in.Kind {
					continue
				}
				if in.UnreadOnly && r.Unread == 0 {
					continue
				}
				if in.AwaitingReply && (r.Kind != "dm" && r.Kind != "group" || r.lastTS == 0 || r.LastFromMe) {
					continue
				}
				if after > 0 && r.lastTS < after || before > 0 && (r.lastTS == 0 || r.lastTS >= before) {
					continue
				}
				total++
				if skipped < in.Offset {
					skipped++
					continue
				}
				if len(out) < limit {
					out = append(out, r)
				}
			}
			res := map[string]any{"rooms": out, "total": total, "pending_invites": app.rooms.Invites()}
			if in.Offset+len(out) < total {
				res["next_offset"] = in.Offset + len(out)
			}
			return res, nil
		})

	tool(s, app, &mcp.Tool{Name: "get_room", Description: "Details of a room including members.", Annotations: readOnly("Get room")},
		func(ctx context.Context, in RoomArg) (any, error) {
			room, err := app.resolveRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			members, err := app.cli.JoinedMembers(ctx, room.ID)
			if err != nil {
				return nil, err
			}
			type member struct {
				UserID  id.UserID `json:"user_id"`
				Name    string    `json:"name,omitempty"`
				Network string    `json:"network,omitempty"`
				Bot     bool      `json:"bridge_bot,omitempty"`
			}
			var list []member
			for uid, m := range members.Joined {
				n, bot := networkOf(uid)
				list = append(list, member{UserID: uid, Name: m.DisplayName, Network: n, Bot: bot})
			}
			return map[string]any{"room": room, "members": list}, nil
		})

	tool(s, app, &mcp.Tool{Name: "read_messages", Description: "Read recent messages of a room (oldest first, decrypted). Edits, reactions and deletions are folded into the messages. Use next_before to page further back.", Annotations: readOnly("Read messages")},
		func(ctx context.Context, in ReadMessagesIn) (any, error) {
			room, err := app.resolveRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			events, next, err := app.fetchHistory(ctx, room.ID, in.Before, clamp(in.Limit, 30, 200))
			if err != nil {
				return nil, err
			}
			var msgs []*Message
			undecryptable := 0
			for _, evt := range events {
				app.ingest(ctx, evt)
				if m := app.toMessage(ctx, evt); m != nil {
					if m.Kind == "undecryptable" {
						undecryptable++
					}
					msgs = append(msgs, m)
				}
			}
			res := map[string]any{"room": room.Name, "room_id": room.ID, "network": room.Network, "messages": aggregate(msgs, in.IncludeState), "next_before": next}
			if undecryptable > 0 {
				res["note"] = fmt.Sprintf("%d messages could not be decrypted (keys missing from this device and the key backup)", undecryptable)
			}
			return res, nil
		})

	tool(s, app, &mcp.Tool{Name: "get_message_context", Description: "Show messages around a specific event, e.g. a search hit.", Annotations: readOnly("Message context")},
		func(ctx context.Context, in ContextIn) (any, error) {
			room, err := app.resolveRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			resp, err := app.cli.Context(ctx, room.ID, id.EventID(in.EventID), nil, clamp(in.Limit, 10, 50)*2)
			if err != nil {
				return nil, err
			}
			var raw []*event.Event
			for i := len(resp.EventsBefore) - 1; i >= 0; i-- {
				raw = append(raw, resp.EventsBefore[i])
			}
			raw = append(raw, resp.Event)
			raw = append(raw, resp.EventsAfter...)
			var msgs []*Message
			for _, evt := range raw {
				if err := checkEventRoom(evt, room.ID); err != nil {
					return nil, err
				}
			}
			for _, evt := range raw {
				if evt == nil {
					continue
				}
				evt.RoomID = room.ID
				if m := app.toMessage(ctx, app.decryptIfNeeded(ctx, evt)); m != nil {
					msgs = append(msgs, m)
				}
			}
			return map[string]any{"room": room.Name, "room_id": room.ID, "target": in.EventID, "messages": aggregate(msgs, false)}, nil
		})

	tool(s, app, &mcp.Tool{Name: "search_messages", Description: "Full-text search over decrypted message bodies of all rooms (the latest messages of every room plus anything read or backfilled), newest first. Use it to find a chat by something that was said (a link, name, keyword). Filter by sender, room and date range; with only sender set it lists that person's messages." + app.cfg.whenAvailable("backfill_room", " Use backfill_room to index older history first."), Annotations: readOnly("Search messages")},
		func(ctx context.Context, in SearchIn) (any, error) {
			if strings.TrimSpace(in.Query) == "" && strings.TrimSpace(in.Sender) == "" {
				return nil, errors.New("query or sender is required")
			}
			after, before, err := timeRange(in.After, in.Before)
			if err != nil {
				return nil, err
			}
			var roomID id.RoomID
			if in.Room != "" {
				room, err := app.resolveRoom(ctx, in.Room)
				if err != nil {
					return nil, err
				}
				roomID = room.ID
			}
			if in.Days > 0 {
				after = max(after, time.Now().Add(-time.Duration(in.Days)*24*time.Hour).UnixMilli())
			}
			sender := strings.TrimSpace(in.Sender)
			if strings.EqualFold(sender, "me") {
				sender = app.cli.UserID.String()
			}
			hits, err := app.store.Search(ctx, SearchQuery{Text: in.Query, RoomID: roomID, Sender: sender, After: after, Before: before, Limit: clamp(in.Limit, 30, 200)})
			if err != nil {
				return nil, err
			}
			for i := range hits {
				hits[i].FromMe = hits[i].Sender == app.cli.UserID.String()
				if r, err := app.rooms.Get(ctx, id.RoomID(hits[i].RoomID)); err == nil {
					hits[i].RoomName = r.Name
				}
			}
			return map[string]any{"results": hits}, nil
		})

	tool(s, app, &mcp.Tool{Name: "backfill_room", Description: "Fetch and index older history of a room" + app.cfg.whenAvailable("search_messages", " so search_messages can find it") + ".", Annotations: &mcp.ToolAnnotations{Title: "Index room history", IdempotentHint: true, OpenWorldHint: ptr(false)}},
		func(ctx context.Context, in BackfillIn) (any, error) {
			room, err := app.resolveRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			n, err := app.backfillRoom(ctx, room.ID, clamp(in.Limit, 1000, 20000))
			if err != nil {
				return nil, err
			}
			return map[string]any{"room": room.Name, "events_processed": n}, nil
		})

	tool(s, app, &mcp.Tool{Name: "send_message", Description: "Send a text message to a room. In bridged rooms this is delivered to the real person/group on Messenger, WhatsApp, etc.", Annotations: writes("Send message", false)},
		func(ctx context.Context, in SendIn) (any, error) {
			room, err := app.resolveSendRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(in.Text) == "" {
				return nil, errors.New("text is empty")
			}
			var content event.MessageEventContent
			if in.Format == "plain" {
				content = event.MessageEventContent{MsgType: event.MsgText, Body: in.Text}
			} else {
				content = format.RenderMarkdown(in.Text, true, false)
			}
			switch in.MsgType {
			case "notice":
				content.MsgType = event.MsgNotice
			case "emote":
				content.MsgType = event.MsgEmote
			}
			if err := app.checkBridgeCommandText(content.Body); err != nil {
				return nil, err
			}
			app.addRelations(&content, room.ID, in.ReplyTo, in.ThreadRoot)
			resp, err := app.sendRoomMessage(ctx, room.ID, room.Encrypted, &content)
			if err != nil {
				return nil, err
			}
			app.hideTyping(ctx, room.ID)
			return map[string]any{"message_id": resp.EventID, "room": room.Name, "network": room.Network}, nil
		})

	tool(s, app, &mcp.Tool{Name: "send_reaction", Description: "React to a message with an emoji.", Annotations: writes("React", false)},
		func(ctx context.Context, in ReactIn) (any, error) {
			room, err := app.resolveRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			resp, err := app.cli.SendReaction(ctx, room.ID, id.EventID(in.EventID), in.Emoji)
			if err != nil {
				return nil, err
			}
			return map[string]any{"message_id": resp.EventID}, nil
		})

	tool(s, app, &mcp.Tool{Name: "edit_message", Description: "Edit a message previously sent by this account.", Annotations: writes("Edit message", false)},
		func(ctx context.Context, in EditIn) (any, error) {
			room, err := app.resolveSendRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			newContent := format.RenderMarkdown(in.Text, true, false)
			content := newContent
			content.Body = "* " + newContent.Body
			if content.FormattedBody != "" {
				content.FormattedBody = "* " + content.FormattedBody
			}
			content.SetEdit(id.EventID(in.EventID))
			content.NewContent = &newContent
			for _, body := range []string{content.Body, newContent.Body} {
				if err := app.checkBridgeCommandText(body); err != nil {
					return nil, err
				}
			}
			resp, err := app.sendRoomMessage(ctx, room.ID, room.Encrypted, &content)
			if err != nil {
				return nil, err
			}
			return map[string]any{"message_id": resp.EventID}, nil
		})

	tool(s, app, &mcp.Tool{Name: "delete_message", Description: "Delete (redact) a message. On bridges this unsends it where supported.", Annotations: writes("Delete message", true)},
		func(ctx context.Context, in DeleteIn) (any, error) {
			room, err := app.resolveRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			resp, err := app.cli.RedactEvent(ctx, room.ID, id.EventID(in.EventID), mautrix.ReqRedact{Reason: in.Reason})
			if err != nil {
				return nil, err
			}
			return map[string]any{"deleted": in.EventID, "redaction_id": resp.EventID}, nil
		})

	tool(s, app, &mcp.Tool{Name: "mark_read", Description: "Mark a room as read (sends a read receipt, which bridges forward as 'seen').", Annotations: writes("Mark read", false)},
		func(ctx context.Context, in MarkReadIn) (any, error) {
			room, err := app.resolveRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			target := id.EventID(in.EventID)
			if target == "" {
				resp, err := app.cli.Messages(ctx, room.ID, "", "", mautrix.DirectionBackward, nil, 1)
				if err != nil {
					return nil, err
				}
				if len(resp.Chunk) == 0 {
					return nil, errors.New("room has no events")
				}
				target = resp.Chunk[0].ID
			}
			if err := app.cli.SetReadMarkers(ctx, room.ID, &mautrix.ReqSetReadMarkers{Read: target, FullyRead: target}); err != nil {
				return nil, err
			}
			app.rooms.SetUnread(ctx, room.ID, 0, 0)
			return map[string]any{"marked_read_up_to": target}, nil
		})

	tool(s, app, &mcp.Tool{Name: "set_typing", Description: "Show that this account is typing in a room, for example while you write a reply. It ends after timeout_seconds." + app.cfg.whenAvailable("send_message", " Sending with send_message ends it too.") + app.cfg.whenAvailable("send_file", " Sending with send_file ends it too."), Annotations: writes("Set typing", false)},
		func(ctx context.Context, in TypingIn) (any, error) {
			room, err := app.resolveRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			timeout := time.Duration(clamp(in.TimeoutSeconds, 60, 120)) * time.Second
			if in.Stop {
				timeout = 0
			} else {
				// Stored first, so that a message sent meanwhile hides the indicator.
				app.typing.Store(room.ID, time.Now().Add(timeout))
			}
			if _, err := app.cli.UserTyping(ctx, room.ID, !in.Stop, timeout); err != nil {
				return nil, err
			}
			if in.Stop {
				app.typing.Delete(room.ID)
				return map[string]any{"typing": false}, nil
			}
			return map[string]any{"typing": true, "timeout_seconds": int(timeout.Seconds())}, nil
		})

	tool(s, app, &mcp.Tool{Name: "create_upload", Description: "Get a link for uploading one file from your computer or sandbox to this server, so that send_file can send it. Sends nothing by itself. Run the returned command with the file's path, then call send_file with the upload_id.", Annotations: &mcp.ToolAnnotations{Title: "Create upload link", DestructiveHint: ptr(false), OpenWorldHint: ptr(false)}},
		func(ctx context.Context, in CreateUploadIn) (any, error) {
			if app.uploads == nil {
				return nil, errors.New("uploads are unavailable")
			}
			id, err := app.uploads.create(app.uploadOwner)
			if err != nil {
				return nil, err
			}
			// The trailing slash makes curl add the file's own name.
			link := app.cfg.PublicURL + "/upload/" + id + "/"
			out := map[string]any{"upload_id": id, "expires_in_seconds": int(uploadLifetime.Seconds()), "max_bytes": maxUploadBytes}
			if app.cfg.PublicURL == "" {
				out["upload_path"] = link
				out["note"] = "PUT the file to upload_path on the same address as this MCP server, replacing its /mcp path."
				link = "https://ADDRESS_OF_THIS_SERVER" + link
			} else {
				out["upload_url"] = link
			}
			out["command"] = "curl -g -sS --fail-with-body -T '/path/to/file' '" + link + "'"
			return out, nil
		})

	tool(s, app, &mcp.Tool{Name: "send_file", Description: "Send an image, video, audio or other file to a room, from " + app.cfg.whenAvailable("create_upload", "an upload_id, ") + "a URL or base64 data. " + app.cfg.whenAvailable("create_upload", "For a file on your computer, use create_upload first. ") + "Encrypted automatically in encrypted rooms.", Annotations: writes("Send file", false)},
		func(ctx context.Context, in SendFileIn) (any, error) {
			room, err := app.resolveSendRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			data, filename, mime, err := app.loadFile(ctx, in)
			if err != nil {
				return nil, err
			}
			content := event.MessageEventContent{MsgType: msgTypeFor(mime), Body: filename, FileName: filename,
				Info: &event.FileInfo{MimeType: mime, Size: len(data)}}
			if in.Caption != "" {
				content.Body = in.Caption
			}
			for _, body := range []string{content.Body, content.FileName} {
				if err := app.checkBridgeCommandText(body); err != nil {
					return nil, err
				}
			}
			encrypted := room.Encrypted
			if !encrypted {
				var encryption event.EncryptionEventContent
				err := app.cli.StateEvent(ctx, room.ID, event.StateEncryption, "", &encryption)
				switch {
				case err == nil:
					encrypted = true
				case !errors.Is(err, mautrix.MNotFound):
					return nil, fmt.Errorf("check room encryption before uploading: %w", err)
				}
			}
			uploadMime := mime
			if encrypted {
				file := attachment.NewEncryptedFile()
				data = bytes.Clone(data) // an upload can be sent again
				file.EncryptInPlace(data)
				uploadMime = "application/octet-stream"
				up, err := app.cli.UploadBytes(ctx, data, uploadMime)
				if err != nil {
					return nil, err
				}
				content.File = &event.EncryptedFileInfo{EncryptedFile: *file, URL: up.ContentURI.CUString()}
			} else {
				up, err := app.cli.UploadBytes(ctx, data, uploadMime)
				if err != nil {
					return nil, err
				}
				content.URL = up.ContentURI.CUString()
			}
			app.addRelations(&content, room.ID, in.ReplyTo, "")
			resp, err := app.sendRoomMessage(ctx, room.ID, encrypted, &content)
			if err != nil {
				return nil, err
			}
			if in.UploadID != "" && app.uploads != nil {
				app.uploads.markSent(app.uploadOwner, in.UploadID)
			}
			app.hideTyping(ctx, room.ID)
			return map[string]any{"message_id": resp.EventID, "filename": filename, "size": content.Info.Size}, nil
		})

	tool(s, app, &mcp.Tool{Name: "decrypt_events", Description: "Decrypt and parse raw Matrix events you already have (e.g. the original content of deleted messages recovered from the homeserver database) with this device's keys. Returns them as messages, in the given order" + app.cfg.whenAvailable("download_media", "; download their attachments with download_media and the raw event") + ".", Annotations: readOnly("Decrypt events")},
		func(ctx context.Context, in DecryptIn) (any, error) {
			room, err := app.resolveRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			if len(in.Events) == 0 || len(in.Events) > 500 {
				return nil, errors.New("events must hold 1 to 500 events")
			}
			out := make([]any, 0, len(in.Events))
			for _, raw := range in.Events {
				evt, err := rawEvent(raw)
				if err == nil {
					err = checkEventRoom(evt, room.ID)
				}
				if err != nil {
					out = append(out, map[string]any{"error": err.Error()})
					continue
				}
				evt.RoomID = room.ID
				if m := app.toMessage(ctx, app.decryptIfNeeded(ctx, evt)); m != nil {
					out = append(out, m)
				} else {
					out = append(out, map[string]any{"message_id": evt.ID, "kind": "skipped"})
				}
			}
			return map[string]any{"room": room.Name, "room_id": room.ID, "messages": out}, nil
		})

	tool(s, app, &mcp.Tool{Name: "download_media", Description: "Download (and decrypt) the attachment of a message. Images are returned inline so you can look at them, as a 768 px thumbnail unless variant is full; audio inline; other files as embedded resources up to 8 MB.", Annotations: readOnly("Download media")},
		func(ctx context.Context, in DownloadIn) (any, error) {
			if in.Event != nil && len(app.cfg.ExcludedRoomIDs) > 0 {
				return nil, errRawEventPolicy
			}
			if in.Event != nil && !app.cfg.toolAvailable("decrypt_events") {
				return nil, errors.New("event parameter requires decrypt_events, which is not available")
			}
			room, err := app.resolveRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			var evt *event.Event
			if in.Event != nil {
				evt, err = rawEvent(in.Event)
			} else {
				evt, err = app.cli.GetEvent(ctx, room.ID, id.EventID(in.EventID))
			}
			if err != nil {
				return nil, err
			}
			if evt == nil {
				return nil, errors.New("message was not found")
			}
			if err := checkEventRoom(evt, room.ID); err != nil {
				return nil, err
			}
			evt.RoomID = room.ID
			evt = app.decryptIfNeeded(ctx, evt)
			content, ok := evt.Content.Parsed.(*event.MessageEventContent)
			if !ok {
				return nil, errors.New("event is not a message (or could not be decrypted)")
			}
			mime := ""
			if content.Info != nil {
				mime = content.Info.MimeType
			}
			limit := maxInlineMediaBytes
			if in.Variant != "full" && (mime == "" || strings.HasPrefix(mime, "image/")) {
				limit = maxUploadBytes
			}
			mediaURL := content.URL
			if content.File != nil {
				mediaURL = content.File.URL
			}
			if mediaURL == "" {
				return nil, errors.New("message has no attachment")
			}
			uri, err := mediaURL.Parse()
			if err != nil {
				return nil, err
			}
			data, err := downloadAttachment(ctx, app.cli, uri, limit)
			if err != nil {
				return nil, err
			}
			if content.File != nil {
				if err := content.File.DecryptInPlace(data); err != nil {
					return nil, fmt.Errorf("decrypt attachment: %w", err)
				}
			}
			if mime == "" {
				mime = http.DetectContentType(data)
			}
			name := content.FileName
			if name == "" {
				name = content.Body
			}
			if strings.HasPrefix(mime, "image/") && in.Variant != "full" {
				if thumb, w, h, ok := thumbnail(data, thumbnailMaxDim); ok {
					return &mcp.CallToolResult{Content: []mcp.Content{
						&mcp.TextContent{Text: fmt.Sprintf("%s (%s, %d bytes; thumbnail %dx%d, use variant full for the original)", name, mime, len(data), w, h)},
						&mcp.ImageContent{Data: thumb, MIMEType: "image/jpeg"},
					}}, nil
				}
			}
			if len(data) > maxInlineMediaBytes {
				return nil, fmt.Errorf("attachment is %d bytes, larger than the %d byte limit", len(data), maxInlineMediaBytes)
			}
			if strings.HasPrefix(mime, "image/") {
				return &mcp.CallToolResult{Content: []mcp.Content{
					&mcp.TextContent{Text: fmt.Sprintf("%s (%s, %d bytes)", name, mime, len(data))},
					&mcp.ImageContent{Data: data, MIMEType: mime},
				}}, nil
			}
			if strings.HasPrefix(mime, "audio/") {
				return &mcp.CallToolResult{Content: []mcp.Content{
					&mcp.TextContent{Text: fmt.Sprintf("%s (%s, %d bytes)", name, mime, len(data))},
					&mcp.AudioContent{Data: data, MIMEType: mime},
				}}, nil
			}
			res := &mcp.ResourceContents{URI: "matrix://" + room.ID.String() + "/" + in.EventID + "/" + url.PathEscape(name), MIMEType: mime}
			if strings.HasPrefix(mime, "text/") || mime == "application/json" {
				res.Text = string(data)
			} else {
				res.Blob = data
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.EmbeddedResource{Resource: res}}}, nil
		})

	tool(s, app, &mcp.Tool{Name: "join_room", Description: "Join a room by ID, alias or a unique room name, or accept a pending invite.", Annotations: writes("Join room", false)},
		func(ctx context.Context, in JoinIn) (any, error) {
			ref := strings.TrimSpace(in.Room)
			req := &mautrix.ReqJoinRoom{}
			if len(app.cfg.ExcludedRoomIDs) > 0 || !strings.HasPrefix(ref, "!") && !strings.HasPrefix(ref, "#") {
				target, err := app.resolveRoomTarget(ctx, ref)
				if err != nil {
					return nil, err
				}
				ref, req.Via = target.id.String(), target.via
			}
			resp, err := app.cli.JoinRoom(ctx, ref, req)
			if err != nil {
				return nil, err
			}
			if err := app.cfg.ExcludedRoomIDs.check(resp.RoomID); err != nil {
				return nil, err
			}
			info, _ := app.rooms.Get(ctx, resp.RoomID)
			return map[string]any{"room_id": resp.RoomID, "room": info}, nil
		})

	tool(s, app, &mcp.Tool{Name: "leave_room", Description: "Leave a room or reject an invite. Leaving a bridged chat may delete it on the bridge side.", Annotations: writes("Leave room", true)},
		func(ctx context.Context, in RoomArg) (any, error) {
			target, err := app.resolveRoomTarget(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			if _, err := app.cli.LeaveRoom(ctx, target.id); err != nil {
				return nil, err
			}
			app.rooms.Forget(target.id)
			return map[string]any{"left": target.id}, nil
		})

	tool(s, app, &mcp.Tool{Name: "invite_user", Description: "Invite a Matrix user to a room.", Annotations: writes("Invite user", false)},
		func(ctx context.Context, in InviteIn) (any, error) {
			if err := app.checkInvitees([]id.UserID{id.UserID(in.UserID)}); err != nil {
				return nil, err
			}
			room, err := app.resolveRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			_, err = app.cli.InviteUser(ctx, room.ID, &mautrix.ReqInviteUser{UserID: id.UserID(in.UserID)})
			if err != nil {
				return nil, err
			}
			return map[string]any{"invited": in.UserID, "room": room.Name}, nil
		})

	tool(s, app, &mcp.Tool{Name: "remove_user", Description: "Kick or ban a user from a room.", Annotations: writes("Remove user", true)},
		func(ctx context.Context, in KickIn) (any, error) {
			room, err := app.resolveRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			if in.Ban {
				_, err = app.cli.BanUser(ctx, room.ID, &mautrix.ReqBanUser{UserID: id.UserID(in.UserID), Reason: in.Reason})
			} else {
				_, err = app.cli.KickUser(ctx, room.ID, &mautrix.ReqKickUser{UserID: id.UserID(in.UserID), Reason: in.Reason})
			}
			if err != nil {
				return nil, err
			}
			return map[string]any{"removed": in.UserID, "banned": in.Ban}, nil
		})

	tool(s, app, &mcp.Tool{Name: "create_room", Description: "Create a new Matrix room (encrypted by default).", Annotations: writes("Create room", false)},
		func(ctx context.Context, in CreateRoomIn) (any, error) {
			req := &mautrix.ReqCreateRoom{Name: in.Name, Topic: in.Topic, IsDirect: in.Direct, Preset: "private_chat"}
			if in.Public {
				req.Preset = "public_chat"
				req.Visibility = "public"
			}
			for _, u := range in.Invite {
				req.Invite = append(req.Invite, id.UserID(u))
			}
			if err := app.checkInvitees(req.Invite); err != nil {
				return nil, err
			}
			if in.Encrypted == nil || *in.Encrypted {
				req.InitialState = append(req.InitialState, &event.Event{
					Type:    event.StateEncryption,
					Content: event.Content{Parsed: &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}},
				})
			}
			resp, err := app.cli.CreateRoom(ctx, req)
			if err != nil {
				return nil, err
			}
			if err := app.cfg.ExcludedRoomIDs.check(resp.RoomID); err != nil {
				return nil, err
			}
			return map[string]any{"room_id": resp.RoomID}, nil
		})

	tool(s, app, &mcp.Tool{Name: "update_room", Description: "Rename a room, change its topic, or add/remove tags like favourite and lowpriority.", Annotations: writes("Update room", false)},
		func(ctx context.Context, in UpdateRoomIn) (any, error) {
			room, err := app.resolveRoom(ctx, in.Room)
			if err != nil {
				return nil, err
			}
			done := []string{}
			if in.Name != nil {
				if _, err := app.cli.SendStateEvent(ctx, room.ID, event.StateRoomName, "", &event.RoomNameEventContent{Name: *in.Name}); err != nil {
					return nil, err
				}
				done = append(done, "name")
			}
			if in.Topic != nil {
				if _, err := app.cli.SendStateEvent(ctx, room.ID, event.StateTopic, "", &event.TopicEventContent{Topic: *in.Topic}); err != nil {
					return nil, err
				}
				done = append(done, "topic")
			}
			for _, t := range in.AddTags {
				if err := app.cli.AddTag(ctx, room.ID, event.RoomTag(normalizeTag(t)), 0.5); err != nil {
					return nil, err
				}
				done = append(done, "+"+t)
			}
			for _, t := range in.DelTags {
				if err := app.cli.RemoveTag(ctx, room.ID, event.RoomTag(normalizeTag(t))); err != nil {
					return nil, err
				}
				done = append(done, "-"+t)
			}
			app.rooms.MarkDirty(ctx, room.ID)
			return map[string]any{"updated": done}, nil
		})

	tool(s, app, &mcp.Tool{Name: "bridge_command", Description: "Send a command to a bridge bot (messenger, instagram, whatsapp, discord, imessage) in its management room and return the bot's replies. Useful commands: help, list-logins, search <name>, start-chat <identifier>, resolve-identifier <id>, sync-chats.", Annotations: writes("Bridge command", false)},
		func(ctx context.Context, in BridgeCommandIn) (any, error) {
			network := strings.ToLower(strings.TrimSpace(in.Network))
			var mgmt *RoomInfo
			for _, r := range app.rooms.List() {
				if r.Kind == "bridge_bot" && r.Network == network {
					mgmt = r
					break
				}
			}
			if mgmt == nil {
				return nil, fmt.Errorf("no management room with the %s bridge bot found", network)
			}
			n, ch := app.addWaiter(mgmt.ID)
			defer app.removeWaiter(n)
			content := event.MessageEventContent{MsgType: event.MsgText, Body: in.Command}
			sent, err := app.sendRoomMessage(ctx, mgmt.ID, mgmt.Encrypted, &content)
			if err != nil {
				return nil, err
			}
			wait := time.Duration(clamp(in.WaitSeconds, 8, 60)) * time.Second
			deadline := time.After(wait)
			var replies []string
			var quiet <-chan time.Time
			for {
				select {
				case evt := <-ch:
					if evt.Sender != mgmt.BotUser || evt.ID == sent.EventID {
						continue
					}
					if m := app.toMessage(ctx, evt); m != nil && m.Body != "" {
						replies = append(replies, m.Body)
					}
					quiet = time.After(2 * time.Second)
				case <-quiet:
					return map[string]any{"network": network, "replies": replies}, nil
				case <-deadline:
					note := "stopped waiting; more replies may arrive later" + app.cfg.whenAvailable("read_messages", " (read_messages on the management room)")
					return map[string]any{"network": network, "replies": replies, "note": note}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		})

	tool(s, app, &mcp.Tool{Name: "wait_for_messages", Description: "Wait for new incoming messages (in one room or any room) and return them as soon as they arrive, or an empty list on timeout.", Annotations: readOnly("Wait for messages")},
		func(ctx context.Context, in WaitIn) (any, error) {
			var roomID id.RoomID
			if in.Room != "" {
				room, err := app.resolveRoom(ctx, in.Room)
				if err != nil {
					return nil, err
				}
				roomID = room.ID
			}
			n, ch := app.addWaiter(roomID)
			defer app.removeWaiter(n)
			timeout := time.After(time.Duration(clamp(in.TimeoutSeconds, 30, 300)) * time.Second)
			var msgs []map[string]any
			var settle <-chan time.Time
			for {
				select {
				case evt := <-ch:
					if !in.IncludeOwn && evt.Sender == app.cli.UserID {
						continue
					}
					m := app.toMessage(ctx, evt)
					if m == nil || m.Kind == "redaction" {
						continue
					}
					name := ""
					if r, err := app.rooms.Get(ctx, evt.RoomID); err == nil {
						name = r.Name
					}
					msgs = append(msgs, map[string]any{"room": name, "room_id": evt.RoomID, "message": m})
					settle = time.After(1500 * time.Millisecond)
				case <-settle:
					return map[string]any{"messages": msgs}, nil
				case <-timeout:
					return map[string]any{"messages": msgs}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		})

	tool(s, app, &mcp.Tool{Name: "matrix_api", Description: "Escape hatch: call any Matrix client-server or Synapse admin API endpoint as this user and return the raw JSON. Note: events read this way are not decrypted.", Annotations: writes("Raw Matrix API", true)},
		func(ctx context.Context, in APIIn) (any, error) {
			method := strings.ToUpper(in.Method)
			switch method {
			case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete:
			default:
				return nil, errors.New("method must be GET, POST, PUT or DELETE")
			}
			endpoint, err := matrixAPIURL(app.cli.HomeserverURL, in.Path)
			if err != nil {
				return nil, err
			}
			client := *app.cli.Client
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			raw, err := app.cli.MakeFullRequest(ctx, mautrix.FullRequest{
				Method: method, URL: endpoint, RequestJSON: in.Body,
				ResponseSizeLimit: maxInlineMediaBytes, SensitiveContent: true, Client: &client,
			})
			if err != nil {
				return nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}, nil
		})
}

var nestedPathEscape = regexp.MustCompile(`%[[:xdigit:]]{2}`)

func matrixAPIURL(base *url.URL, raw string) (string, error) {
	u, err := url.ParseRequestURI(raw)
	if err != nil || u.Host != "" || u.IsAbs() ||
		!strings.HasPrefix(u.EscapedPath(), "/_matrix/") && !strings.HasPrefix(u.EscapedPath(), "/_synapse/") ||
		path.Clean(u.Path) != strings.TrimSuffix(u.Path, "/") ||
		strings.ContainsRune(u.Path, '\\') || strings.IndexFunc(u.Path, unicode.IsControl) >= 0 ||
		nestedPathEscape.MatchString(u.Path) || strings.Contains(raw, "#") {
		return "", errors.New("path must be a canonical /_matrix/ or /_synapse/ API path")
	}
	endpoint := *base
	endpoint.Path = strings.TrimRight(base.Path, "/") + u.Path
	endpoint.RawPath = strings.TrimRight(base.EscapedPath(), "/") + u.EscapedPath()
	endpoint.RawQuery, endpoint.ForceQuery = u.RawQuery, u.ForceQuery
	endpoint.Fragment, endpoint.RawFragment = "", ""
	return endpoint.String(), nil
}

func (app *App) sendRoomMessage(ctx context.Context, roomID id.RoomID, requireEncryption bool, content *event.MessageEventContent) (*mautrix.RespSendEvent, error) {
	if !requireEncryption {
		return app.cli.SendMessageEvent(ctx, roomID, event.EventMessage, content)
	}
	if app.cli.Crypto == nil {
		return nil, errors.New("room requires encryption but encryption is unavailable")
	}
	// The message includes the attachment key when sending an encrypted file.
	encrypted, err := app.cli.Crypto.Encrypt(ctx, roomID, event.EventMessage, content)
	if err != nil {
		return nil, fmt.Errorf("encrypt room message: %w", err)
	}
	return app.cli.SendMessageEvent(ctx, roomID, event.EventEncrypted, encrypted)
}

func normalizeTag(t string) string {
	switch t {
	case "favourite", "favorite", "lowpriority", "low_priority", "server_notice":
		if t == "favorite" {
			t = "favourite"
		}
		if t == "low_priority" {
			t = "lowpriority"
		}
		return "m." + t
	}
	return t
}

func (app *App) addRelations(content *event.MessageEventContent, roomID id.RoomID, replyTo, threadRoot string) {
	if threadRoot != "" {
		content.RelatesTo = &event.RelatesTo{Type: event.RelThread, EventID: id.EventID(threadRoot)}
		if replyTo != "" {
			content.RelatesTo.InReplyTo = &event.InReplyTo{EventID: id.EventID(replyTo)}
		} else {
			content.RelatesTo.IsFallingBack = true
			content.RelatesTo.InReplyTo = &event.InReplyTo{EventID: id.EventID(threadRoot)}
		}
		return
	}
	if replyTo != "" {
		content.RelatesTo = &event.RelatesTo{InReplyTo: &event.InReplyTo{EventID: id.EventID(replyTo)}}
	}
}

func msgTypeFor(mime string) event.MessageType {
	switch {
	case strings.HasPrefix(mime, "image/"):
		return event.MsgImage
	case strings.HasPrefix(mime, "video/"):
		return event.MsgVideo
	case strings.HasPrefix(mime, "audio/"):
		return event.MsgAudio
	}
	return event.MsgFile
}

func (a *App) loadFile(ctx context.Context, in SendFileIn) (data []byte, filename, mime string, err error) {
	filename, mime = in.Filename, in.MimeType
	switch {
	case in.UploadID != "":
		var name, contentType string
		if !a.cfg.toolAvailable("create_upload") || a.uploads == nil {
			return nil, "", "", errors.New("upload links are unavailable")
		}
		data, name, contentType, err = a.uploads.get(a.uploadOwner, in.UploadID)
		if err != nil {
			return nil, "", "", err
		}
		filename, mime = cmp.Or(filename, name), cmp.Or(mime, contentType)
	case in.Base64Data != "":
		encoded := strings.TrimSpace(in.Base64Data)
		if len(encoded) > base64.StdEncoding.EncodedLen(maxUploadBytes) {
			return nil, "", "", fmt.Errorf("file larger than %d bytes", maxUploadBytes)
		}
		data, err = base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, "", "", fmt.Errorf("invalid base64: %w", err)
		}
	case in.URL != "":
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.URL, nil)
		if err != nil || !publicHTTPURL(req.URL) {
			return nil, "", "", errors.New("file URL must be a public HTTP(S) URL without credentials")
		}
		resp, derr := publicFileClient.Do(req)
		if derr != nil {
			return nil, "", "", fmt.Errorf("the server can't download this URL%s: %w", a.cfg.whenAvailable("create_upload", "; for a file on your computer or network use create_upload"), derr)
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			return nil, "", "", fmt.Errorf("download failed: HTTP %d", resp.StatusCode)
		}
		if resp.ContentLength > maxUploadBytes {
			return nil, "", "", fmt.Errorf("file larger than %d bytes", maxUploadBytes)
		}
		var readErr error
		data, readErr = io.ReadAll(io.LimitReader(resp.Body, maxUploadBytes+1))
		if readErr != nil {
			return nil, "", "", readErr
		}
		if mime == "" {
			mime = strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0])
		}
		if filename == "" {
			filename = path.Base(req.URL.Path)
		}
	default:
		return nil, "", "", errors.New("provide " + a.cfg.whenAvailable("create_upload", "upload_id, ") + "url or base64_data")
	}
	if len(data) > maxUploadBytes {
		return nil, "", "", fmt.Errorf("file larger than %d bytes", maxUploadBytes)
	}
	if mime == "" || mime == "application/octet-stream" {
		mime = http.DetectContentType(data)
		mime = strings.TrimSpace(strings.SplitN(mime, ";", 2)[0])
	}
	if filename == "" || filename == "/" || filename == "." {
		filename = "file"
	}
	return data, filename, mime, nil
}

// rawEvent turns a raw event object back into an event, dropping any redaction marker so the
// original content is used.
func rawEvent(raw map[string]any) (*event.Event, error) {
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var evt event.Event
	if err := json.Unmarshal(data, &evt); err != nil {
		return nil, fmt.Errorf("invalid event: %w", err)
	}
	evt.Unsigned.RedactedBecause = nil
	return &evt, nil
}
