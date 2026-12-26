package plex

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPlexLiveProviderSearchBatchesGuideLogos(t *testing.T) {
	ctx := t.Context()
	service, err := livetv.New(livetv.Options{DB: store.OpenTest(t), Now: func() time.Time { return fixedNow }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { service.Close() })
	f := newFixture()
	t.Cleanup(func() { f.srv.Close() })
	live := service.Frontend()
	f.srv.setLiveTV(live)
	f.srv.setTestSubscription(true)
	const publicOrigin = "https://ether.example.org"
	f.srv.setTestPublicURL(func() string { return publicOrigin })

	for _, src := range []livetv.Source{
		{ID: "playlist", Name: "Playlist", Playlist: `#EXTM3U
#EXTINF:-1 tvg-id="shared",Fixture Local
https://stream.example.test/local
#EXTINF:-1 tvg-id="remote",Remote Channel
https://stream.example.test/remote
#EXTINF:-1 tvg-id="fallback",Fixture Fallback
https://stream.example.test/fallback
#EXTINF:-1 tvg-id="hidden",Fixture Hidden
https://stream.example.test/hidden
`},
		{ID: "guide-local", Name: "Local guide", Guide: `<tv>
<channel id="shared"><display-name>Fixture Local</display-name><icon src="https://logos.example.org/local.png"/></channel>
<channel id="fallback"><display-name>Fixture Fallback</display-name><icon src="https://logos.example.org/fallback.svg"/></channel>
<channel id="hidden"><display-name>Fixture Hidden</display-name><icon src="https://logos.example.org/hidden.png"/></channel>
</tv>`},
		{ID: "guide-remote", Name: "Remote guide", Guide: `<tv>
<channel id="shared"><display-name>Remote Channel</display-name><icon src="https://logos.example.org/remote.png"/></channel>
<programme channel="shared" start="20261018110000 +0000" stop="20261018130000 +0000"><title>Fixture Bulletin</title></programme>
<programme channel="shared" start="20261018130000 +0000" stop="20261018140000 +0000"><title>Fixture Bulletin Later</title></programme>
</tv>`},
	} {
		if _, err := service.ImportSource(ctx, src); err != nil {
			t.Fatal(err)
		}
	}
	channels, err := service.Channels(ctx)
	if err != nil || len(channels) != 4 {
		t.Fatalf("channels: %+v, %v", channels, err)
	}
	byName := make(map[string]string, len(channels))
	for _, c := range channels {
		c.GuideSourceID = "guide-local"
		if c.Name == "Remote Channel" {
			c.GuideSourceID = "guide-remote"
			c.GuideID = "shared"
		}
		// Exercise matched guide logos even if the import matched an icon.
		c.Logo = ""
		c.CustomLogo = true
		if _, err := service.SaveChannel(ctx, c); err != nil {
			t.Fatal(err)
		}
		byName[c.Name] = c.ID
	}
	if err := service.SetChannelViewers(ctx, byName["Fixture Hidden"], livetv.ChannelViewers{Deny: []int64{friendUser.ID}}); err != nil {
		t.Fatal(err)
	}
	search := live.(frontend.LiveTVSearch)
	for deadline := time.Now().Add(5 * time.Second); ; {
		results, err := search.SearchLiveTV(ctx, &friendUser, "Fixture", 24)
		if err != nil {
			t.Fatal(err)
		}
		if !results.Partial {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Live TV search index did not become ready")
		}
		time.Sleep(10 * time.Millisecond)
	}

	for _, tc := range []struct {
		method, query string
		logoRows      int64
	}{
		{http.MethodGet, "Fixture", 3},
		{http.MethodHead, "Fixture", 3},
		{http.MethodGet, "Bulletin", 1},
	} {
		t.Run(tc.method+"/"+tc.query, func(t *testing.T) {
			ctx, stats := store.WithQueryStats(t.Context())
			req := httptest.NewRequest(tc.method, liveProviderPath+"/library/search?query="+tc.query+"&limit=24", nil).WithContext(ctx)
			req.RemoteAddr = "192.168.1.50:51000"
			req.Header.Set("Accept", "application/json")
			req.Header.Set("X-Plex-Token", friendToken)
			req.Header.Set("X-Plex-Product", "Plex for Apple TV")
			req.Header.Set("X-Plex-Platform", "tvOS")
			rec := httptest.NewRecorder()
			f.srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("search status %d: %s", rec.Code, rec.Body)
			}
			var batches, rows int64
			for _, stmt := range stats.Statements() {
				if strings.Contains(stmt.SQL, "SELECT logo FROM livetv_guide_channels") {
					t.Errorf("search issued %d individual guide logo reads", stmt.Count)
				}
				if strings.Contains(stmt.SQL, "JOIN livetv_guide_channels g") {
					batches += stmt.Count
					rows += stmt.Rows
				}
			}
			if batches != 1 || rows != tc.logoRows {
				t.Fatalf("guide logo reads: %d batches, %d rows, want one batch and %d rows", batches, rows, tc.logoRows)
			}
			if tc.method == http.MethodHead {
				if rec.Body.Len() != 0 {
					t.Fatal("HEAD returned a response body")
				}
				return
			}

			var response struct {
				MediaContainer struct {
					SearchResult []struct {
						Channel  *struct{ ID, Thumb, CoverPoster string }
						Metadata *struct {
							Media []struct{ ChannelIdentifier, ChannelThumb string }
						}
					}
				}
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			wantChannels := map[string]string{}
			if tc.query == "Fixture" {
				fallback := byName["Fixture Fallback"]
				wantChannels[byName["Fixture Local"]] = "https://logos.example.org/local.png"
				wantChannels[fallback] = publicOrigin + signedLogoPrefix + fallback + "/" + f.srv.liveLogoSignature(fallback) + ".png"
			}
			programmes := 0
			for _, hit := range response.MediaContainer.SearchResult {
				if c := hit.Channel; c != nil {
					want, ok := wantChannels[c.ID]
					if !ok || c.Thumb != want || c.CoverPoster != want {
						t.Fatalf("unexpected channel hit: %+v", c)
					}
					delete(wantChannels, c.ID)
					continue
				}
				if hit.Metadata == nil || len(hit.Metadata.Media) != 1 {
					t.Fatalf("unexpected programme hit: %+v", hit)
				}
				media := hit.Metadata.Media[0]
				if media.ChannelIdentifier != byName["Remote Channel"] || media.ChannelThumb != "https://logos.example.org/remote.png" {
					t.Fatalf("unexpected programme media: %+v", media)
				}
				programmes++
			}
			if len(wantChannels) != 0 || programmes != 2 {
				t.Fatalf("missing channel hits: %v, programme hits: %d, want 2", wantChannels, programmes)
			}
		})
	}
}
