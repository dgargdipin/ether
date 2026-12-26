package admin_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestMeWatchTogetherListsRoomsWithoutSecrets(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	local, _ := identity.NewLocal(db)
	viewerID, _ := local.CreateViewer(ctx, "viewer", "password-1234")
	if err := users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	grants, _ := identity.NewGrants(db, users, time.Hour, nil)
	portal, _ := grants.Issue(ctx, viewerID, nil, "viewer-portal", core.Device{})

	var asked int64
	rooms := func(_ context.Context, v *core.Viewer) []frontend.PartyView {
		asked = v.ID
		return []frontend.PartyView{
			{Name: "Movie night", Phase: "playing", Playback: "playing", Code: "SECRETCODE", JoinToken: "secret-invite", Item: 42,
				Members: []frontend.PartyMember{{Name: "a"}, {Name: "b"}}},
			{Name: "Gone", Phase: "ended"},
		}
	}
	portalURL := func(context.Context, *http.Request) (string, error) {
		return "https://ether.example/prefix/ether/me", nil
	}
	get := func(h http.Handler, token string) (int, string) {
		r := req("GET", "/ether/api/me/watch-together", "")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		res := serve(h, r).Result()
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body)
	}

	on := admin.NewHandler(admin.Deps{Config: newStore(t, nil), IdentityGrants: grants, Frontends: allConnectFrontends{},
		ViewerPortalURL: portalURL, WatchTogether: rooms})
	if code, _ := get(on, ""); code != 401 {
		t.Fatalf("signed out: %d", code)
	}
	code, body := get(on, portal)
	var reply struct {
		Available bool   `json:"available"`
		WebURL    string `json:"webUrl"`
		Rooms     []struct {
			Name    string `json:"name"`
			State   string `json:"state"`
			Members int    `json:"members"`
		} `json:"rooms"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil || code != 200 {
		t.Fatalf("reply: %d %s %v", code, body, err)
	}
	if !reply.Available || reply.WebURL != "https://ether.example/prefix/jellyfin/web/" || asked != viewerID {
		t.Fatalf("reply %+v for viewer %d", reply, asked)
	}
	if len(reply.Rooms) != 1 || reply.Rooms[0].Name != "Movie night" || reply.Rooms[0].State != "playing" || reply.Rooms[0].Members != 2 {
		t.Fatalf("rooms %+v", reply.Rooms)
	}
	for _, secret := range []string{"SECRETCODE", "secret-invite", "42"} {
		if strings.Contains(body, secret) {
			t.Fatalf("reply leaks %q: %s", secret, body)
		}
	}

	// Without Jellyfin there is nowhere to send the viewer.
	off := admin.NewHandler(admin.Deps{Config: newStore(t, nil), IdentityGrants: grants, Frontends: connectFrontends{},
		ViewerPortalURL: portalURL, WatchTogether: rooms})
	code, body = get(off, portal)
	if code != 200 || !strings.Contains(body, `"available":false`) || strings.Contains(body, "Movie night") {
		t.Fatalf("jellyfin off: %d %s", code, body)
	}
}
