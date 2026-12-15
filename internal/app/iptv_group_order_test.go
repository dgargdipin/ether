package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/compactids"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/m3u"
	"github.com/braedonsaunders/ether/internal/frontends/xtream"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/plextv"
)

func TestIPTVGroupOrder(t *testing.T) {
	ctx := t.Context()
	a := setupTestApp(t, true)
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i, group := range []string{"Alpha", "Owner A", "Zulu", "Owner Z", "Zulu"} {
		id := fmt.Sprintf("channel-%d", i+1)
		b, err := json.Marshal(livetv.Channel{ID: id, Name: id, Number: fmt.Sprint(i + 1), SourceID: "source", Group: group, Kind: "iptv", Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.db.ExecContext(ctx, `INSERT INTO livetv_channels(id,data) VALUES(?,?)`, id, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.livetv.SaveOwnerGroups(ctx, []livetv.OwnerGroup{
		{ID: "custom-z", Name: "Custom Z", Channels: []string{"channel-4"}},
		{ID: "custom-a", Name: "Custom A", Channels: []string{"channel-2"}},
	}); err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	allocator, err := compactids.New(a.db)
	if err != nil {
		t.Fatal(err)
	}
	mount := func(surface string, plugin frontend.Frontend) (frontend.Instance, string) {
		t.Helper()
		token, err := grants.Issue(ctx, owner.ID, nil, surface, core.Device{ID: surface})
		if err != nil {
			t.Fatal(err)
		}
		inst, err := plugin.Mount(ctx, frontend.Host{
			Identity: guideTestLogin{grants: grants, Identity: frontendtest.Identity{ResolveFunc: func(ctx context.Context, credential string) (*frontend.Viewer, error) {
				return grants.Resolve(ctx, surface, credential)
			}}},
			LiveTV: surfaceLiveTV{app: a, surface: surface}, Sessions: frontendtest.Sessions{},
			Experience: frontendtest.Experience{}, IDs: ids.Codecs{Allocator: allocator},
			Capabilities: frontendtest.Capabilities{}, LazyStreams: exportLineupStreams{},
			SurfaceURL: func(context.Context, *http.Request) (string, error) { return "http://ether.test/" + surface, nil },
			ClientIP:   func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("127.0.0.1"), true },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = inst.Close(context.Background()) })
		return inst, token
	}
	m, mt := mount("m3u", m3u.Frontend{})
	x, xt := mount("xtream", xtream.Frontend{})
	auth := "?username=" + frontend.XtreamUsername(xt) + "&password=" + xt
	get := func(inst frontend.Instance, path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("HTTP %d: %s", rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	groups := regexp.MustCompile(`group-title="([^"]+)"`)
	for _, tc := range []struct {
		name  string
		order []string
		want  []string
	}{
		{"provider", nil, []string{"Custom Z", "Custom A", "Zulu", "Zulu", "Alpha"}},
		{"owner override", []string{"Alpha"}, []string{"Custom Z", "Custom A", "Alpha", "Zulu", "Zulu"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := livetv.Source{ID: "source", Groups: []livetv.SourceGroup{{Name: "Zulu"}, {Name: "Alpha"}}, GroupOrder: tc.order}
			b, err := json.Marshal(src)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.db.ExecContext(ctx, `INSERT INTO livetv_sources(id,data) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, src.ID, string(b)); err != nil {
				t.Fatal(err)
			}
			for _, body := range []string{get(m, "/m3u/"+mt+"/playlist.m3u"), get(x, "/get.php"+auth)} {
				var got []string
				for _, match := range groups.FindAllStringSubmatch(body, -1) {
					got = append(got, match[1])
				}
				if !slices.Equal(got, tc.want) || strings.Index(body, "channel-3") >= strings.Index(body, "channel-5") {
					t.Fatalf("playlist group or channel order: %v", got)
				}
			}
			var cats []struct {
				ID   string `json:"category_id"`
				Name string `json:"category_name"`
			}
			if err := json.Unmarshal([]byte(get(x, "/player_api.php"+auth+"&action=get_live_categories")), &cats); err != nil {
				t.Fatal(err)
			}
			var catNames []string
			catByID := map[string]string{}
			for _, c := range cats {
				catNames = append(catNames, c.Name)
				catByID[c.ID] = c.Name
			}
			if want := slices.Compact(slices.Clone(tc.want)); !slices.Equal(catNames, want) {
				t.Fatalf("categories %v, want %v", catNames, want)
			}
			var streams []struct {
				Category string `json:"category_id"`
				Name     string `json:"name"`
				Num      int    `json:"num"`
			}
			if err := json.Unmarshal([]byte(get(x, "/player_api.php"+auth+"&action=get_live_streams")), &streams); err != nil {
				t.Fatal(err)
			}
			var streamGroups []string
			var zulu []string
			for i, stream := range streams {
				if stream.Num != i+1 {
					t.Fatalf("stream %s has num %d at position %d", stream.Name, stream.Num, i)
				}
				group := catByID[stream.Category]
				streamGroups = append(streamGroups, group)
				if group == "Zulu" {
					zulu = append(zulu, stream.Name)
				}
			}
			if !slices.Equal(streamGroups, tc.want) || !slices.Equal(zulu, []string{"channel-3", "channel-5"}) {
				t.Fatalf("stream group or channel order: %v, Zulu %v", streamGroups, zulu)
			}
		})
	}
}
