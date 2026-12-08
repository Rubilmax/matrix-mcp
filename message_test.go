package main

import (
	"context"
	"testing"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
)

func TestStripReplyFallback(t *testing.T) {
	cases := map[string]string{
		"plain":                              "plain",
		"> <@a:x> original\n> more\n\nreply": "reply",
		"> <@a:x> original\nreply no blank":  "reply no blank",
		"not > a quote":                      "not > a quote",
	}
	for in, want := range cases {
		if got := stripReplyFallback(in); got != want {
			t.Errorf("stripReplyFallback(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAggregate(t *testing.T) {
	msgs := []*Message{
		{EventID: "$1", Kind: "text", Body: "helo", Sender: "@alice:x", SenderName: "Alice"},
		{EventID: "$2", Kind: "edit", Edits: "$1", Body: "hello", Sender: "@alice:x"},
		{EventID: "$9", Kind: "edit", Edits: "$1", Body: "ignored", Sender: "@other:x"},
		{EventID: "$3", Kind: "reaction", ReactTo: "$1", Body: "👍", SenderName: "Bob"},
		{EventID: "$4", Kind: "reaction", ReactTo: "$1", Body: "👍", IsMe: true},
		{EventID: "$5", Kind: "image", Media: &Media{Filename: "a.jpg"}},
		{EventID: "$6", Kind: "redaction", Redacts: "$5"},
		{EventID: "$7", Kind: "membership", Body: "@c:x join"},
		{EventID: "$8", Kind: "reaction", ReactTo: "$older", Body: "❤️"},
	}
	out := aggregate(msgs, false)
	if len(out) != 3 {
		t.Fatalf("got %d messages, want 3: %+v", len(out), out)
	}
	if out[0].Body != "hello" || !out[0].Edited {
		t.Errorf("edit not applied: %+v", out[0])
	}
	if r := out[0].Reactions["👍"]; len(r) != 2 || r[0] != "Bob" || r[1] != "me" {
		t.Errorf("reactions = %v", out[0].Reactions)
	}
	if out[1].Kind != "deleted" || out[1].Media != nil {
		t.Errorf("redaction not applied: %+v", out[1])
	}
	if out[2].EventID != "$8" {
		t.Errorf("reaction to a message outside the page should be kept, got %+v", out[2])
	}
	if n := len(aggregate(msgs, true)); n != 4 {
		t.Errorf("includeState: got %d messages, want 4", n)
	}
}

func TestOnMemberChange(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	app := &App{
		cli:   &mautrix.Client{UserID: "@me:x", StateStore: mautrix.NewMemoryStateStore()},
		store: store,
		log:   zerolog.Nop(),
	}
	if err := store.Index(ctx, &Message{EventID: "$1", RoomID: "!r:x", Sender: "@wa_1:x", SenderName: "Old Name", TS: 1, Kind: "text", Body: "hello"}); err != nil {
		t.Fatal(err)
	}
	stateKey := "@wa_1:x"
	memberEvt := func(src event.Source, cur, prev *event.MemberEventContent) *event.Event {
		evt := &event.Event{
			Type:     event.StateMember,
			RoomID:   "!r:x",
			StateKey: &stateKey,
			Content:  event.Content{Parsed: cur},
		}
		evt.Mautrix.EventSource = src
		if prev != nil {
			evt.Unsigned.PrevContent = &event.Content{Parsed: prev}
		}
		return evt
	}

	// Live avatar-only update does not dirty the room or touch the store.
	avatarOnly := memberEvt(event.SourceJoin|event.SourceTimeline,
		&event.MemberEventContent{Membership: event.MembershipJoin, Displayname: "Old Name", AvatarURL: "mxc://new"},
		&event.MemberEventContent{Membership: event.MembershipJoin, Displayname: "Old Name", AvatarURL: "mxc://old"},
	)
	if !memberIsAvatarOnly(avatarOnly) {
		t.Fatal("live avatar-only event should be detected")
	}

	// Live rename updates the indexed sender name.
	rename := memberEvt(event.SourceJoin|event.SourceTimeline,
		&event.MemberEventContent{Membership: event.MembershipJoin, Displayname: "New Name"},
		&event.MemberEventContent{Membership: event.MembershipJoin, Displayname: "Old Name"},
	)
	if memberIsAvatarOnly(rename) {
		t.Fatal("rename must not be treated as avatar-only")
	}
	app.onMemberChange(ctx, rename)
	if hits, _ := store.Search(ctx, SearchQuery{Sender: "New Name", Limit: 10}); len(hits) != 1 {
		t.Fatalf("expected rename in index, got %+v", hits)
	}

	// Collapsed state-section event from a gappy sync must still reconcile even when PrevContent matches.
	gappy := memberEvt(event.SourceJoin|event.SourceState,
		&event.MemberEventContent{Membership: event.MembershipJoin, Displayname: "Collapsed Name"},
		&event.MemberEventContent{Membership: event.MembershipJoin, Displayname: "Collapsed Name"},
	)
	if memberIsAvatarOnly(gappy) {
		t.Fatal("SourceState event must not be skipped as avatar-only")
	}
	app.onMemberChange(ctx, gappy)
	if hits, _ := store.Search(ctx, SearchQuery{Sender: "Collapsed Name", Limit: 10}); len(hits) != 1 {
		t.Fatalf("expected gappy sync rename in index, got %+v", hits)
	}

	// Clearing a display name falls back to the MXID localpart.
	cleared := memberEvt(event.SourceJoin|event.SourceTimeline,
		&event.MemberEventContent{Membership: event.MembershipJoin, Displayname: ""},
		&event.MemberEventContent{Membership: event.MembershipJoin, Displayname: "Collapsed Name"},
	)
	app.onMemberChange(ctx, cleared)
	if hits, _ := store.Search(ctx, SearchQuery{Sender: "wa_1", Limit: 10}); len(hits) != 1 || hits[0].SenderName != "wa_1" {
		t.Fatalf("expected localpart fallback after clearing display name, got %+v", hits)
	}

	// Leave events do not overwrite the indexed name.
	leave := memberEvt(event.SourceJoin|event.SourceTimeline,
		&event.MemberEventContent{Membership: event.MembershipLeave, Displayname: "Left Name"},
		nil,
	)
	app.onMemberChange(ctx, leave)
	if hits, _ := store.Search(ctx, SearchQuery{Sender: "Left Name", Limit: 10}); len(hits) != 0 {
		t.Fatalf("leave event should not rename sender, got %+v", hits)
	}
}

func TestSyncSenderNames(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	stateStore := mautrix.NewMemoryStateStore()
	app := &App{
		cli:   &mautrix.Client{UserID: "@me:x", StateStore: stateStore},
		store: store,
		log:   zerolog.Nop(),
	}
	for _, m := range []*Message{
		{EventID: "$1", RoomID: "!a:x", Sender: "@alice:x", SenderName: "Old1", TS: 1, Kind: "text", Body: "one"},
		{EventID: "$2", RoomID: "!a:x", Sender: "@alice:x", SenderName: "Old2", TS: 2, Kind: "text", Body: "two"},
		{EventID: "$3", RoomID: "!a:x", Sender: "@cleared:x", SenderName: "Was Named", TS: 3, Kind: "text", Body: "three"},
		{EventID: "$4", RoomID: "!a:x", Sender: "@unknown:x", SenderName: "Kept Name", TS: 4, Kind: "text", Body: "four"},
		{EventID: "$5", RoomID: "!a:x", Sender: "@left:x", SenderName: "Old Left", TS: 5, Kind: "text", Body: "five"},
	} {
		if err := store.Index(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	_ = stateStore.SetMember(ctx, "!a:x", "@alice:x", &event.MemberEventContent{Membership: event.MembershipJoin, Displayname: "Alice New"})
	_ = stateStore.SetMember(ctx, "!a:x", "@cleared:x", &event.MemberEventContent{Membership: event.MembershipJoin, Displayname: ""})
	_ = stateStore.SetMember(ctx, "!a:x", "@left:x", &event.MemberEventContent{Membership: event.MembershipLeave, Displayname: "Leave Event Name"})

	app.syncSenderNames(ctx)

	names, err := store.SenderNames(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]SenderName{}
	for _, n := range names {
		got[n.Sender] = n
	}
	if got["@alice:x"].Name != "Alice New" || got["@alice:x"].Mixed {
		t.Errorf("alice = %+v, want Alice New (not mixed)", got["@alice:x"])
	}
	if got["@cleared:x"].Name != "cleared" {
		t.Errorf("cleared = %+v, want cleared", got["@cleared:x"])
	}
	if got["@unknown:x"].Name != "Kept Name" {
		t.Errorf("unknown = %+v, want Kept Name preserved", got["@unknown:x"])
	}
	if got["@left:x"].Name != "Old Left" {
		t.Errorf("left = %+v, want Old Left preserved", got["@left:x"])
	}
}
