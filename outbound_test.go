package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type testRoomCrypto struct{ mautrix.CryptoHelper }

func (testRoomCrypto) Encrypt(context.Context, id.RoomID, event.Type, any) (*event.EncryptedEventContent, error) {
	return &event.EncryptedEventContent{Algorithm: id.AlgorithmMegolmV1}, nil
}

func TestSendRoomMessageRequiresEncryption(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/send/m.room.encrypted/") {
			t.Errorf("unexpected Matrix send path: %s", r.URL.Path)
		}
		_, _ = fmt.Fprint(w, `{"event_id":"$sent"}`)
	}))
	defer srv.Close()
	client, err := mautrix.NewClient(srv.URL, "@me:example.test", "test-token")
	if err != nil {
		t.Fatal(err)
	}
	app := &App{cli: client}
	content := &event.MessageEventContent{Body: "private message"}
	if _, err := app.sendRoomMessage(t.Context(), "!room:example.test", true, content); err == nil {
		t.Fatal("send accepted with encryption unavailable")
	}
	client.Crypto = testRoomCrypto{}
	if _, err := app.sendRoomMessage(t.Context(), "!room:example.test", true, content); err != nil {
		t.Fatal(err)
	}
}

func TestPublicIP(t *testing.T) {
	for _, private := range []string{"127.0.0.1", "::ffff:127.0.0.1", "10.0.0.1", "100.64.0.1", "169.254.0.1", "::1", "fd00::1", "fe80::1", "2001:db8::1"} {
		if publicIP(netip.MustParseAddr(private)) {
			t.Errorf("%s considered public", private)
		}
	}
	for _, public := range []string{"1.1.1.1", "2606:4700:4700::1111"} {
		if !publicIP(netip.MustParseAddr(public)) {
			t.Errorf("%s considered non-public", public)
		}
	}
}

func TestMatrixAPIURL(t *testing.T) {
	base, err := url.Parse("https://example.test/matrix")
	if err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{
		"/_matrix/client/v3/profile/%40name%3Aexample.test?test=x%2Fy",
		"/_matrix/client/v3/directory/room/%23name%3Aexample.test",
		"/_matrix/client/v3/profile/%40a%2Fb%3Aexample.test",
	} {
		if got, err := matrixAPIURL(base, endpoint); err != nil || got != base.String()+endpoint {
			t.Errorf("matrixAPIURL(%s) = %q, %v", endpoint, got, err)
		}
	}
	for _, outside := range []string{"https://example.test/_matrix/client", "/admin", "/_matrix//client", "/_matrix/client/../client"} {
		if _, err := matrixAPIURL(base, outside); err == nil {
			t.Errorf("noncanonical or out-of-namespace path accepted: %s", outside)
		}
	}
}

func TestSameOrigin(t *testing.T) {
	origin := &url.URL{Scheme: "https", Host: "matrix.example.test"}
	if !sameOrigin(origin, &url.URL{Scheme: "https", Host: "Matrix.example.test:443"}) {
		t.Fatal("explicit default port changed the origin")
	}
	if sameOrigin(origin, &url.URL{Scheme: "https", Host: "matrix.example.test:8448"}) {
		t.Fatal("different ports matched")
	}
}

func TestDownloadAttachmentLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_matrix/client/v1/media/download/example.test/media" {
			t.Errorf("unexpected media path: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("initial media request lacked Matrix authentication")
		}
		w.(http.Flusher).Flush()
		_, _ = fmt.Fprint(w, "file contents")
	}))
	defer srv.Close()
	client, err := mautrix.NewClient(srv.URL, "@me:example.test", "test-token")
	if err != nil {
		t.Fatal(err)
	}
	uri := id.ContentURI{Homeserver: "example.test", FileID: "media"}
	if data, err := downloadAttachment(t.Context(), client, uri, 20); err != nil || string(data) != "file contents" {
		t.Fatalf("downloadAttachment = %q, %v", data, err)
	}
	if _, err := downloadAttachment(t.Context(), client, uri, 8); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("expected a bounded response, got %v", err)
	}
}
