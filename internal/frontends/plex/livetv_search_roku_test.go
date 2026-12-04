package plex

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// Plex for Roku exits to the Roku home screen when a search reply holds a
// SearchResult.Channel hit. It must get the matched channel as Metadata
// instead, on the EPG provider search and on /library/search, while other
// clients keep the Channel element.
func TestRokuSearchGetsChannelAsMetadata(t *testing.T) {
	f, service, ch := liveFixture(t)
	ctx := context.Background()
	ch.Name = "Harbor Public Affairs"
	ch.Number = "350"
	ch.Group = "News"
	var err error
	if ch, err = service.SaveChannel(ctx, ch); err != nil {
		t.Fatal(err)
	}
	search := service.Frontend().(frontend.LiveTVSearch)
	for deadline := time.Now().Add(2 * time.Second); ; {
		hits, e := search.SearchLiveTV(ctx, &ownerUser, "harbor", 10)
		if e != nil {
			t.Fatal(e)
		}
		if !hits.Partial {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("search index did not become ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
	wantSource := "server://" + f.srv.identity().MachineIdentifier + liveProviderPath
	wantChannelKey := liveProviderPath + "/channels/" + url.PathEscape(ch.ID)
	roku := map[string]string{
		"Accept":          "application/json",
		"X-Plex-Token":    ownerToken,
		"X-Plex-Product":  "Plex for Roku",
		"X-Plex-Platform": "Roku",
		"X-Plex-Version":  "9.22.12.12224-75ec5824f-Plex",
		"X-Plex-Device":   "Ultra",
	}
	web := map[string]string{"Accept": "application/json", "X-Plex-Token": ownerToken, "X-Plex-Product": "Plex Web"}
	get := func(target string, headers map[string]string) []any {
		t.Helper()
		rec := f.request(t, http.MethodGet, target, headers)
		for deadline := time.Now().Add(2 * time.Second); rec.Code == http.StatusServiceUnavailable && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
			rec = f.request(t, http.MethodGet, target, headers)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", target, rec.Code, rec.Body.String())
		}
		mc := decodeJSON(t, rec)
		raw, _ := mc["SearchResult"].([]any)
		if mc["size"] != float64(len(raw)) {
			t.Fatalf("%s size %v for %d results", target, mc["size"], len(raw))
		}
		return raw
	}
	for _, target := range []string{
		liveProviderPath + "/library/search?query=harbor&limit=7",
		"/library/search?query=harbor",
		"/library/search?query=harbor&searchTypes=livetv",
	} {
		channelKeys := 0
		for _, r := range get(target, roku) {
			hit := r.(map[string]any)
			if hit["Channel"] != nil {
				t.Fatalf("%s: Roku got a Channel hit: %#v", target, hit)
			}
			md, ok := hit["Metadata"].(map[string]any)
			if !ok {
				t.Fatalf("%s: hit without Metadata: %#v", target, hit)
			}
			// The channel clip, or the channel's on-now airing titled with its name.
			media, _ := md["Media"].([]any)
			airing := len(media) > 0 && media[0].(map[string]any)["channelIdentifier"] == ch.ID
			if (md["key"] == wantChannelKey || airing) && md["source"] == wantSource && md["title"] == ch.Name {
				channelKeys++
			}
		}
		if channelKeys != 1 {
			t.Fatalf("%s: Roku got the matched channel %d times as Metadata, want 1", target, channelKeys)
		}
		channels := 0
		for _, r := range get(target, web) {
			if c, ok := r.(map[string]any)["Channel"].(map[string]any); ok && c["id"] == ch.ID {
				channels++
			}
		}
		if channels != 1 {
			t.Fatalf("%s: Plex Web got %d Channel hits, want 1", target, channels)
		}
	}
}
