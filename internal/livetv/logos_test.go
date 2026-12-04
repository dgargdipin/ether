package livetv

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestLogoIndexMatchingAndAmbiguity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"name":"News One","logo":"https://images.example/one.png"},{"name":"Same","logo":"https://images.example/a.png"},{"name":"Same","logo":"https://images.example/b.png"}]`)
	}))
	defer srv.Close()
	s := testService(t, Options{LogoIndexURL: func() string { return srv.URL }, LogoHTTP: srv.Client()})
	cs := []Channel{{Name: "NEWS-ONE"}, {Name: "Same"}, {Name: "News One", Logo: "https://own.example/logo.png"}, {Name: "Missing"}}
	s.matchLogos(context.Background(), cs)
	if cs[0].Logo != "https://images.example/one.png" || cs[1].Logo != "" || cs[2].Logo != "https://own.example/logo.png" || cs[3].Logo != "" {
		t.Fatalf("logos: %+v", cs)
	}
}

func TestRefreshPreservesOwnerSetLogo(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	playlist := "#EXTM3U\n" +
		"#EXTINF:-1 tvg-id=\"fs1.us\" tvg-logo=\"https://provider.example/logos/15500.png\",FS1\nhttps://stream.example/fs1.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"fs2.us\" tvg-logo=\"https://provider.example/logos/15500.png\",FS2\nhttps://stream.example/fs2.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"fox.us\" tvg-logo=\"https://provider.example/logos/15500.png\",FOX News\nhttps://stream.example/fox.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"nologo.us\",No Logo\nhttps://stream.example/nologo.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"lockme.us\" tvg-logo=\"https://provider.example/logos/good.png\",Lock Me\nhttps://stream.example/lockme.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"legacy.us\" tvg-logo=\"https://provider.example/logos/legacy-v1.png\",Legacy Unedited\nhttps://stream.example/legacy.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"legacyclear.us\" tvg-logo=\"https://provider.example/logos/legacy-bad.png\",Legacy Cleared\nhttps://stream.example/legacyclear.m3u8\n"
	guide := `<?xml version="1.0" encoding="UTF-8"?><tv>` +
		`<channel id="fs2.us"><display-name>FS2</display-name><icon src="https://guide.example/fs2.png"/></channel>` +
		`</tv>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/live.m3u":
			fmt.Fprint(w, playlist)
		case "/guide.xml":
			fmt.Fprint(w, guide)
		case "/logos.json":
			fmt.Fprint(w, `[{"name":"FS2","logo":"https://index.example/fs2.png"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	s := testService(t, Options{
		HTTPClient:   srv.Client(),
		LogoIndexURL: func() string { return srv.URL + "/logos.json" },
		LogoHTTP:     srv.Client(),
	})
	if _, err := s.ImportSource(ctx, Source{
		ID:          "iptv",
		Name:        "Provider",
		PlaylistURL: srv.URL + "/live.m3u",
		GuideURL:    srv.URL + "/guide.xml",
	}); err != nil {
		t.Fatal(err)
	}
	byName := func() map[string]Channel {
		t.Helper()
		cs, err := s.Channels(ctx)
		if err != nil {
			t.Fatal(err)
		}
		out := make(map[string]Channel, len(cs))
		for _, c := range cs {
			out[c.Name] = c
		}
		return out
	}

	cs := byName()
	// Snapshot FOX News before refresh to test stale-editor concurrent save later.
	staleFox := cs["FOX News"]

	// 1. Owner sets a custom logo via PUT /channels/{id} without setting customLogo explicitly.
	const customFS1 = "https://logos.example/fs1-us.png"
	fs1 := cs["FS1"]
	fs1.Logo = "  " + customFS1 + "  "
	body, err := json.Marshal(fs1)
	if err != nil {
		t.Fatal(err)
	}
	var saved Channel
	if code := ownerJSON(t, s, "PUT", "/channels/"+fs1.ID, string(body), &saved); code != 200 {
		t.Fatalf("PUT /channels/%s status=%d", fs1.ID, code)
	}
	if saved.Logo != customFS1 || !saved.CustomLogo || saved.ProviderLogo != "https://provider.example/logos/15500.png" {
		t.Fatalf("saved custom logo channel: %+v", saved)
	}

	// Unrelated save from a caller that omits CustomLogo and ProviderLogo must not unlock FS1.
	saved.Favorite = true
	saved.CustomLogo = false
	saved.ProviderLogo = ""
	if _, err := s.SaveChannel(ctx, saved); err != nil {
		t.Fatal(err)
	}

	// 2. Owner explicitly clears FS2's logo (must stay blank despite provider, guide, and logo index).
	fs2 := cs["FS2"]
	fs2.Logo = ""
	if _, err := s.SaveChannel(ctx, fs2); err != nil {
		t.Fatal(err)
	}

	// 3. Channel with empty provider logo receives an owner logo.
	const customNoLogo = "https://logos.example/nologo.png"
	noLogo := cs["No Logo"]
	noLogo.Logo = customNoLogo
	if _, err := s.SaveChannel(ctx, noLogo); err != nil {
		t.Fatal(err)
	}

	// 4. Owner explicitly locks the provider's current logo via CustomLogo: true.
	lockMe := cs["Lock Me"]
	lockMe.CustomLogo = true
	if _, err := s.SaveChannel(ctx, lockMe); err != nil {
		t.Fatal(err)
	}

	// 5. Simulate legacy pre-upgrade rows (ProviderLogo empty) before first post-upgrade refresh.
	for _, name := range []string{"Legacy Unedited", "Legacy Cleared"} {
		row := cs[name]
		row.ProviderLogo = ""
		row.CustomLogo = false
		b, _ := json.Marshal(row)
		if _, err := s.o.DB.ExecContext(ctx, `UPDATE livetv_channels SET data=? WHERE id=?`, b, row.ID); err != nil {
			t.Fatal(err)
		}
	}
	// Owner clears one legacy row before any refresh has backfilled ProviderLogo.
	legacyCleared := byName()["Legacy Cleared"]
	legacyCleared.Logo = ""
	if _, err := s.SaveChannel(ctx, legacyCleared); err != nil {
		t.Fatal(err)
	}

	// Provider refreshes with updated logos across all channels.
	mu.Lock()
	playlist = "#EXTM3U\n" +
		"#EXTINF:-1 tvg-id=\"fs1.us\" tvg-logo=\"https://provider.example/logos/15500-v2.png\",FS1\nhttps://stream.example/fs1.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"fs2.us\" tvg-logo=\"https://provider.example/logos/15500-v2.png\",FS2\nhttps://stream.example/fs2.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"fox.us\" tvg-logo=\"https://provider.example/logos/15500-v2.png\",FOX News\nhttps://stream.example/fox.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"nologo.us\" tvg-logo=\"https://provider.example/logos/late.png\",No Logo\nhttps://stream.example/nologo.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"lockme.us\" tvg-logo=\"https://provider.example/logos/worse.png\",Lock Me\nhttps://stream.example/lockme.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"legacy.us\" tvg-logo=\"https://provider.example/logos/legacy-v2.png\",Legacy Unedited\nhttps://stream.example/legacy.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"legacyclear.us\" tvg-logo=\"https://provider.example/logos/legacy-bad.png\",Legacy Cleared\nhttps://stream.example/legacyclear.m3u8\n"
	mu.Unlock()
	if _, err := s.RefreshSource(ctx, "iptv"); err != nil {
		t.Fatal(err)
	}

	cs = byName()
	if got := cs["FS1"]; got.Logo != customFS1 || !got.CustomLogo || !got.Favorite || got.ProviderLogo != "https://provider.example/logos/15500-v2.png" {
		t.Fatalf("owner-set logo not preserved on refresh: %+v", got)
	}
	if got := cs["FS2"]; got.Logo != "" || !got.CustomLogo || got.LogoMatched || got.ProviderLogo != "https://provider.example/logos/15500-v2.png" {
		t.Fatalf("owner-cleared logo was overwritten on refresh: %+v", got)
	}
	if got := cs["FOX News"]; got.Logo != "https://provider.example/logos/15500-v2.png" || got.CustomLogo || got.ProviderLogo != "https://provider.example/logos/15500-v2.png" {
		t.Fatalf("unedited channel did not follow provider logo update: %+v", got)
	}
	if got := cs["No Logo"]; got.Logo != customNoLogo || !got.CustomLogo || got.ProviderLogo != "https://provider.example/logos/late.png" {
		t.Fatalf("owner logo on originally logo-less channel not preserved: %+v", got)
	}
	if got := cs["Lock Me"]; got.Logo != "https://provider.example/logos/good.png" || !got.CustomLogo || got.ProviderLogo != "https://provider.example/logos/worse.png" {
		t.Fatalf("explicitly locked provider logo was overwritten: %+v", got)
	}
	if got := cs["Legacy Unedited"]; got.Logo != "https://provider.example/logos/legacy-v2.png" || got.CustomLogo || got.ProviderLogo != "https://provider.example/logos/legacy-v2.png" {
		t.Fatalf("legacy unedited row did not follow provider logo update: %+v", got)
	}
	if got := cs["Legacy Cleared"]; got.Logo != "" || !got.CustomLogo {
		t.Fatalf("legacy owner-cleared logo was overwritten: %+v", got)
	}

	// 6. Stale editor save on unpinned FOX News (toggling Favorite while carrying v1 logo/providerLogo)
	// must keep the refreshed v2 logo and not lock it.
	staleFox.Favorite = true
	if _, err := s.SaveChannel(ctx, staleFox); err != nil {
		t.Fatal(err)
	}
	if got := byName()["FOX News"]; got.Logo != "https://provider.example/logos/15500-v2.png" || got.CustomLogo || !got.Favorite {
		t.Fatalf("stale unrelated save clobbered refreshed logo: %+v", got)
	}

	// 7. Changing FS1's logo back to ProviderLogo unlocks it so the next refresh updates it again.
	revert := byName()["FS1"]
	revert.Logo = revert.ProviderLogo
	if _, err := s.SaveChannel(ctx, revert); err != nil {
		t.Fatal(err)
	}
	if got := byName()["FS1"]; got.CustomLogo {
		t.Fatalf("reverting to provider logo did not unlock CustomLogo: %+v", got)
	}
	mu.Lock()
	playlist = "#EXTM3U\n" +
		"#EXTINF:-1 tvg-id=\"fs1.us\" tvg-logo=\"https://provider.example/logos/15500-v3.png\",FS1\nhttps://stream.example/fs1.m3u8\n"
	mu.Unlock()
	if _, err := s.RefreshSource(ctx, "iptv"); err != nil {
		t.Fatal(err)
	}
	if got := byName()["FS1"]; got.Logo != "https://provider.example/logos/15500-v3.png" || got.CustomLogo {
		t.Fatalf("unlocked channel did not follow subsequent provider logo update: %+v", got)
	}
}

func TestXtreamRefreshPreservesOwnerSetLogo(t *testing.T) {
	ctx := context.Background()
	var paths []string
	streams := `[
		{"num":1,"name":"FOX News","stream_type":"live","stream_id":201,"stream_icon":"https://provider.example/logos/320/15500.png","epg_channel_id":"foxnews.us","category_id":"3"},
		{"num":2,"name":"FS1","stream_type":"live","stream_id":202,"stream_icon":"https://provider.example/logos/320/15500.png","epg_channel_id":"fs1.us","category_id":"3"},
		{"num":3,"name":"FS2","stream_type":"live","stream_id":203,"stream_icon":"https://provider.example/logos/320/15500.png","epg_channel_id":"fs2.us","category_id":"3"}
	]`
	up := xtreamPanel(t, "u", "p", &paths, &streams)
	s := testService(t, Options{HTTPClient: up.Client()})
	if _, err := s.ImportSource(ctx, Source{
		ID:   "x",
		Name: "Panel",
		Auth: &SourceAuth{Type: "xtream", Server: up.URL, Username: "u", Password: "p"},
	}); err != nil {
		t.Fatal(err)
	}
	byName := func() map[string]Channel {
		t.Helper()
		cs, err := s.Channels(ctx)
		if err != nil {
			t.Fatal(err)
		}
		out := make(map[string]Channel, len(cs))
		for _, c := range cs {
			out[c.Name] = c
		}
		return out
	}

	const fs1Logo = "https://raw.githubusercontent.com/tv-logo/tv-logos/main/countries/united-states/fox-sports-1-us.png"
	cs := byName()
	fs1 := cs["FS1"]
	fs1.Logo = fs1Logo
	if _, err := s.SaveChannel(ctx, fs1); err != nil {
		t.Fatal(err)
	}
	fs2 := cs["FS2"]
	fs2.Logo = ""
	if _, err := s.SaveChannel(ctx, fs2); err != nil {
		t.Fatal(err)
	}

	streams = `[
		{"num":1,"name":"FOX News","stream_type":"live","stream_id":201,"stream_icon":"https://provider.example/logos/320/15500-new.png","epg_channel_id":"foxnews.us","category_id":"3"},
		{"num":2,"name":"FS1","stream_type":"live","stream_id":202,"stream_icon":"https://provider.example/logos/320/15500-new.png","epg_channel_id":"fs1.us","category_id":"3"},
		{"num":3,"name":"FS2","stream_type":"live","stream_id":203,"stream_icon":"https://provider.example/logos/320/15500-new.png","epg_channel_id":"fs2.us","category_id":"3"}
	]`
	if _, err := s.RefreshSource(ctx, "x"); err != nil {
		t.Fatal(err)
	}

	cs = byName()
	if got := cs["FS1"]; got.Logo != fs1Logo || !got.CustomLogo || got.ProviderLogo != "https://provider.example/logos/320/15500-new.png" {
		t.Fatalf("Xtream refresh overwrote owner-set FS1 logo: %+v", got)
	}
	if got := cs["FS2"]; got.Logo != "" || !got.CustomLogo {
		t.Fatalf("Xtream refresh overwrote owner-cleared FS2 logo: %+v", got)
	}
	if got := cs["FOX News"]; got.Logo != "https://provider.example/logos/320/15500-new.png" || got.CustomLogo {
		t.Fatalf("Xtream refresh did not update unedited FOX News logo: %+v", got)
	}
}
