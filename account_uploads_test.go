package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

func TestOAuthUploadRouteAcceptsAccountLink(t *testing.T) {
	ctx := t.Context()
	a, err := newAccounts(ctx, Config{}, testStore(t).db, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	o, err := NewOAuth(ctx, a, oauthIssuer)
	if err != nil {
		t.Fatal(err)
	}
	app := enabledToolsTestApp(t, Config{PublicURL: oauthIssuer})
	app.uploads, app.uploadOwner = &a.uploads, &uploadOwner{identity: matrixIdentity{"@alice:example.test", "A"}}
	_, call := connectTestTools(ctx, t, app)
	var link struct {
		ID string `json:"upload_id"`
	}
	if err := json.Unmarshal([]byte(call("create_upload", map[string]any{}, false)), &link); err != nil {
		t.Fatal(err)
	}
	w := put(t, o.Handler(), "/upload/"+link.ID+"/sample.txt", strings.NewReader("test file"))
	if w.Code != http.StatusCreated {
		t.Fatalf("account link returned HTTP %d: %s", w.Code, w.Body)
	}
	want := SendFileIn{UploadID: link.ID}
	if got, _, _, err := app.loadFile(ctx, want); string(got) != "test file" || err != nil {
		t.Fatalf("owner load: %q, %v", got, err)
	}
	for _, identity := range []matrixIdentity{{"@bob:example.test", "B"}, {"@alice:example.test", "B"}, app.uploadOwner.identity} {
		other := &App{uploads: &a.uploads, uploadOwner: &uploadOwner{identity: identity}}
		if _, _, _, err := other.loadFile(ctx, want); err == nil {
			t.Fatal("file accessible to another runtime")
		}
	}
	app.clearUploads()
	if _, _, _, err := app.loadFile(ctx, want); err == nil {
		t.Fatal("file survives owner retirement")
	}

}
