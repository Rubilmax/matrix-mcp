package main

import (
	"testing"

	"github.com/rs/zerolog"
)

func TestAccountRecoversMissingDeviceKeys(t *testing.T) {
	hs := newOAuthHomeserver(t)
	cfg := Config{Homeserver: hs.server.URL, ServerName: "example.test", PickleKey: "fixture-pickle", DataDir: t.TempDir()}
	ctx := t.Context()
	session, err := loginMatrix(ctx, cfg, "alice", "correct password")
	if err != nil {
		t.Fatal(err)
	}
	app, err := NewApp(ctx, cfg, session, ctx, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	if err := app.store.SetKV(ctx, "verified_device", session.Device.String()); err != nil {
		t.Fatal(err)
	}
	app.Close()
	hs.mu.Lock()
	old := hs.keys[session.matrixIdentity].Keys.GetEd25519(session.Device)
	delete(hs.keys, session.matrixIdentity)
	hs.mu.Unlock()
	if old == "" {
		t.Fatal("fixture did not publish its original key")
	}
	app, err = NewApp(ctx, cfg, session, ctx, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	hs.mu.Lock()
	got := hs.keys[session.matrixIdentity].Keys.GetEd25519(session.Device)
	hs.mu.Unlock()
	if got != old {
		t.Fatal("recovery did not republish the same device key")
	}
	verified, err := app.store.GetKV(ctx, "verified_device")
	if err != nil || verified != "" {
		t.Fatalf("old verification marker remains: %q, %v", verified, err)
	}
}
