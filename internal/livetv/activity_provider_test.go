package livetv

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestProviderForInputPrefersSourceNameOverHost(t *testing.T) {
	t.Parallel()

	t.Run("preserves configured names with punctuation and normal stream URLs", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			entry authEntry
			src   StreamSource
			want  string
		}{
			{
				name:  "plain source name",
				entry: authEntry{name: "My IPTV Source", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/live/stream.m3u8"},
				want:  "My IPTV Source",
			},
			{
				name:  "ampersand in source name",
				entry: authEntry{name: "Sports & Live Events", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/live/1/channel.ts?type=m3u&output=ts"},
				want:  "Sports & Live Events",
			},
			{
				name:  "slash colon and hash punctuation",
				entry: authEntry{name: "US / UK: IPTV #1 (HD)", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/live/1/stream.m3u8"},
				want:  "US / UK: IPTV #1 (HD)",
			},
			{
				name:  "at sign with spaces is not userinfo URL",
				entry: authEntry{name: "Live TV @ Home", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/live/stream.m3u8"},
				want:  "Live TV @ Home",
			},
			{
				name:  "output=ts query param does not scrub Sports",
				entry: authEntry{name: "Sports", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/live/1/channel.ts?type=m3u&output=ts"},
				want:  "Sports",
			},
			{
				name:  "ordinary path segments do not scrub source name",
				entry: authEntry{name: "My live IPTV 1", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/live/1/sports/channel.m3u8"},
				want:  "My live IPTV 1",
			},
			{
				name:  "short query credential does not substring-scrub unrelated name",
				entry: authEntry{name: "Alpha TV", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/live/ch.m3u8?u=a"},
				want:  "Alpha TV",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := providerForInput(tc.entry, tc.src, nil)
				if got.provider.SourceName != tc.want {
					t.Fatalf("SourceName = %q, want %q", got.provider.SourceName, tc.want)
				}
			})
		}
	})

	t.Run("scrubs raw URLs and credentials to host", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			entry authEntry
			src   StreamSource
			want  string
		}{
			{
				name:  "raw URL as source name falls back to playlist host",
				entry: authEntry{name: "https://user:pass@panel.example/get.php?username=u&password=p", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", Name: "Stream 1", URL: "https://cdn.example/live/1.ts"},
				want:  "panel.example",
			},
			{
				name:  "scheme-relative URL as source name",
				entry: authEntry{name: "//panel.example/live.m3u", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/live/1.ts"},
				want:  "panel.example",
			},
			{
				name:  "userinfo without scheme",
				entry: authEntry{name: "alice:secret@panel.example/live", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/live/1.ts"},
				want:  "panel.example",
			},
			{
				name:  "query-bearing URL without scheme",
				entry: authEntry{name: "panel.example/get.php?token=abc123", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/live/1.ts"},
				want:  "panel.example",
			},
			{
				name: "source name leaking auth password",
				entry: authEntry{
					name:         "Provider s3cr3t-pass",
					playlistHost: "panel.example",
					auth:         &SourceAuth{Type: "xtream", Username: "alice", Password: "s3cr3t-pass"},
				},
				src:  StreamSource{ID: "in1", URL: "https://cdn.example/live/1.ts"},
				want: "panel.example",
			},
			{
				name:  "source name leaking URL userinfo password",
				entry: authEntry{name: "My url-secret TV", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://user:url-secret@cdn.example/live/1.ts"},
				want:  "panel.example",
			},
			{
				name:  "source name leaking query token credential",
				entry: authEntry{name: "My tok-9999 TV", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/live/1.ts?token=tok-9999"},
				want:  "panel.example",
			},
			{
				name:  "source name leaking Xtream path password",
				entry: authEntry{name: "Provider path-secret", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/live/path-user/path-secret/1.ts"},
				want:  "panel.example",
			},
			{
				name:  "source name leaking opaque M3U path token",
				entry: authEntry{name: "Provider tok_123456789abcdef", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/hls/tok_123456789abcdef/channel.m3u8"},
				want:  "panel.example",
			},
			{
				name:  "source name leaking generic M3U path password",
				entry: authEntry{name: "Provider pathpass", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/pathuser/pathpass/123.ts"},
				want:  "panel.example",
			},
			{
				name:  "exact short path credential label",
				entry: authEntry{name: "pw", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/custom/pw/1.ts"},
				want:  "panel.example",
			},
			{
				name:  "exact match on short query credential scrubs name",
				entry: authEntry{name: "ab", playlistHost: "panel.example"},
				src:   StreamSource{ID: "in1", URL: "https://cdn.example/live/1.ts?sid=ab"},
				want:  "panel.example",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := providerForInput(tc.entry, tc.src, nil)
				if got.provider.SourceName != tc.want {
					t.Fatalf("SourceName = %q, want %q", got.provider.SourceName, tc.want)
				}
			})
		}
	})

	t.Run("standalone channel without source falls back to input name then host", func(t *testing.T) {
		noName := providerForInput(authEntry{}, StreamSource{ID: "ad-hoc", URL: "https://stream.example/live.m3u8"}, nil)
		if noName.provider.SourceName != "stream.example" {
			t.Fatalf("standalone without name = %q, want %q", noName.provider.SourceName, "stream.example")
		}
		named := providerForInput(authEntry{}, StreamSource{ID: "ad-hoc", Name: "Local Feed", URL: "https://stream.example/live.m3u8"}, nil)
		if named.provider.SourceName != "Local Feed" {
			t.Fatalf("standalone with input name = %q, want %q", named.provider.SourceName, "Local Feed")
		}
	})
}

func TestProviderSourceIDCoversMultiInputAndPluginSources(t *testing.T) {
	t.Parallel()

	chID := "ch-multi"
	playlistIn := StreamSource{ID: stableID(chID, "playlist"), URL: "https://a.example/1.m3u8", Enabled: true}
	primaryIn := StreamSource{ID: stableID(chID, "primary"), URL: "https://a.example/primary.m3u8", Enabled: true}
	addonIn0 := StreamSource{ID: AddonInputID(chID, 0), URL: "https://addon.example/0.m3u8", Enabled: true}
	addonIn1 := StreamSource{ID: AddonInputID(chID, 1), URL: "https://addon.example/1.m3u8", Enabled: true}
	eventExpandedIn := StreamSource{ID: AddonInputPrefix + stableID(chID, "evt1", "https://cdn.example/e.m3u8"), URL: "https://cdn.example/e.m3u8", Enabled: true}
	pluginIn := StreamSource{ID: stableID(chID, "plugin://p/open/2"), AuthSourceID: "src-main", URL: "plugin://p/open/2", Enabled: true}
	resolvedPluginIn := StreamSource{ID: pluginIn.ID, URL: "https://cdn.example/resolved.m3u8", Enabled: true}
	resolvedPluginIn.AuthSourceID = pluginIn.AuthSourceID
	manualPluginBackup := StreamSource{ID: "owner-plugin-backup", URL: "plugin://other/open/2", Enabled: true}
	explicitOther := StreamSource{ID: "merged-1", AuthSourceID: "src-other", MergedFrom: "ch-donor", URL: "https://b.example/1.m3u8", Enabled: true}
	addonAutoUnset := StreamSource{ID: AddonInputPrefix + "auto-xyz", AutoFrom: "ch-donor", URL: "https://b.example/auto.m3u8", Enabled: true}
	anonBackup := StreamSource{ID: "owner-backup", URL: "https://other.example/backup.m3u8", Enabled: true}

	ch := Channel{
		ID:       chID,
		SourceID: "src-main",
		StreamSources: []StreamSource{
			playlistIn,
			primaryIn,
			addonIn0,
			addonIn1,
			pluginIn,
			manualPluginBackup,
			explicitOther,
			addonAutoUnset,
			anonBackup,
		},
	}

	for _, tc := range []struct {
		name string
		ch   Channel
		src  StreamSource
		want string
	}{
		{"playlist input", ch, playlistIn, "src-main"},
		{"legacy primary input", ch, primaryIn, "src-main"},
		{"addon input 0", ch, addonIn0, "src-main"},
		{"addon input 1", ch, addonIn1, "src-main"},
		{"expanded event addon input", ch, eventExpandedIn, "src-main"},
		{"plugin input raw", ch, pluginIn, "src-main"},
		{"plugin input after URL resolution", ch, resolvedPluginIn, "src-main"},
		{"manual plugin backup is not attributed by URL shape", ch, manualPluginBackup, ""},
		{"explicit AuthSourceID wins", ch, explicitOther, "src-other"},
		{"auto-backup without AuthSourceID does not inherit channel source", ch, addonAutoUnset, ""},
		{"anonymous owner backup does not inherit channel source", ch, anonBackup, ""},
		{"standalone channel has no source", Channel{ID: "solo"}, StreamSource{ID: "s1", URL: "https://solo.example/live.m3u8"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := providerSourceID(tc.ch, tc.src); got != tc.want {
				t.Fatalf("providerSourceID = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMergeImportedInputsBackfillsAuthSourceID(t *testing.T) {
	t.Parallel()

	chID := "ch-plugin"
	in0 := stableID(chID, "playlist")
	in1 := stableID(chID, "plugin://p/open/backup")
	imported := Channel{
		ID:        chID,
		StreamURL: "plugin://p/stream/tv/main",
		StreamSources: []StreamSource{
			{ID: in0, Name: "Main", URL: "plugin://p/stream/tv/main", AuthSourceID: "src-p", Enabled: true},
			{ID: in1, Name: "Backup", URL: "plugin://p/open/backup", AuthSourceID: "src-p", Enabled: true},
		},
	}
	previous := Channel{
		ID: chID,
		StreamSources: []StreamSource{
			{ID: in0, Name: "Main", URL: "plugin://p/stream/tv/main", Enabled: true},
			{ID: in1, Name: "Backup", URL: "plugin://p/open/backup", Enabled: true},
			{ID: "owner-manual", Name: "Owner backup", URL: "https://manual.example/live.m3u8", Enabled: true},
		},
	}

	got := mergeImportedInputs(imported, previous, importedPluginStreams)
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3", len(got))
	}
	if got[0].AuthSourceID != "src-p" || got[1].AuthSourceID != "src-p" {
		t.Fatalf("imported streams did not backfill AuthSourceID: %+v", got)
	}
	if got[2].AuthSourceID != "" {
		t.Fatalf("owner backup unexpectedly gained AuthSourceID: %+v", got[2])
	}
}

func TestActivityProviderShowsConfiguredSourceNameEndToEnd(t *testing.T) {
	t.Parallel()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/playlist.m3u":
			w.Header().Set("Content-Type", "audio/x-mpegurl")
			fmt.Fprintf(w, "#EXTM3U\n#EXTINF:-1 tvg-id=\"esp\",ESPN\nhttp://%s/live/1/stream.m3u8?type=m3u&output=ts\n", r.Host)
		case "/live/1/stream.m3u8", "/standalone.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n")
		case "/live/1/seg.ts", "/seg.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write([]byte("media-segment-bytes"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	ctx := context.Background()
	s := testService(t, Options{Transcoder: &authLiveProbeFixture{}, HTTPClient: up.Client()})
	owner := &core.User{ID: 1, IsOwner: true}

	src := Source{
		ID:          "src-sports",
		Name:        "Sports & Live Events",
		PlaylistURL: up.URL + "/playlist.m3u",
	}
	if _, err := s.ImportSource(ctx, src); err != nil {
		t.Fatalf("ImportSource: %v", err)
	}
	chs, err := s.SourceChannels(ctx, src.ID)
	if err != nil || len(chs) != 1 {
		t.Fatalf("SourceChannels: %+v err=%v", chs, err)
	}

	info, err := s.Tune(ctx, owner, chs[0].ID, core.ClientCaps{})
	if err != nil {
		t.Fatalf("Tune source-backed channel: %v", err)
	}
	defer s.Stop(ctx, info.ID, owner)

	if info.Provider == nil || info.Provider.SourceName != "Sports & Live Events" {
		t.Fatalf("SessionInfo.Provider = %+v, want SourceName %q", info.Provider, "Sports & Live Events")
	}
	viewerInfo, err := s.Session(ctx, info.ID, &core.User{ID: owner.ID})
	if err != nil {
		t.Fatalf("viewer Session: %v", err)
	}
	if viewerInfo.Provider != nil || viewerInfo.PreviousProvider != nil {
		t.Fatalf("viewer received owner-only provider metadata: provider=%+v previous=%+v", viewerInfo.Provider, viewerInfo.PreviousProvider)
	}
	found := false
	for _, vs := range s.ViewingSessions() {
		if vs.LiveChannel != nil && vs.LiveChannel.ID == chs[0].ID {
			found = true
			if vs.LiveChannel.Provider == nil || vs.LiveChannel.Provider.SourceName != "Sports & Live Events" {
				t.Fatalf("ViewingSessions Provider = %+v, want SourceName %q", vs.LiveChannel.Provider, "Sports & Live Events")
			}
		}
	}
	if !found {
		t.Fatal("tuned channel not found in ViewingSessions")
	}

	// Standalone channel with no SourceID and URL-only input label falls back to host.
	solo := Channel{
		ID:        "solo-ch",
		Name:      "Ad-hoc Channel",
		Number:    "999",
		Kind:      "iptv",
		Enabled:   true,
		StreamURL: up.URL + "/standalone.m3u8",
		StreamSources: []StreamSource{{
			ID:      "solo-in",
			Name:    up.URL + "/standalone.m3u8",
			URL:     up.URL + "/standalone.m3u8",
			Enabled: true,
		}},
	}
	if _, err := s.SaveChannel(ctx, solo); err != nil {
		t.Fatalf("SaveChannel solo: %v", err)
	}
	soloInfo, err := s.Tune(ctx, owner, solo.ID, core.ClientCaps{})
	if err != nil {
		t.Fatalf("Tune standalone channel: %v", err)
	}
	defer s.Stop(ctx, soloInfo.ID, owner)
	if soloInfo.Provider == nil || soloInfo.Provider.SourceName != "127.0.0.1" {
		t.Fatalf("standalone Provider = %+v, want host fallback 127.0.0.1", soloInfo.Provider)
	}
}

// Add-on input IDs are positions, so an input's owner state follows its
// address when the add-on lists its streams in another order.
func TestMergeImportedInputsAddonStateFollowsAddress(t *testing.T) {
	t.Parallel()
	chID := "addon-ch"
	in := func(n int, url string, enabled bool) StreamSource {
		return StreamSource{ID: AddonInputID(chID, n), Name: url, URL: url, Enabled: enabled}
	}
	previous := Channel{ID: chID, StreamSources: []StreamSource{
		in(0, "https://a.example/1", true), in(1, "https://b.example/1", false),
		{ID: "mine", Name: "Mine", URL: "https://mine.example/1", Enabled: true},
	}}
	previous.ImportedInputs = recordImportedInputs(Channel{ID: chID, StreamSources: previous.StreamSources[:2]})
	imported := Channel{ID: chID, StreamSources: []StreamSource{
		in(0, "https://b.example/1", true), in(1, "https://c.example/1", true),
	}}
	got := mergeImportedInputs(imported, previous, importedAddonInputs)
	var urls []string
	for _, src := range got {
		urls = append(urls, fmt.Sprintf("%s %v", src.URL, src.Enabled))
	}
	want := []string{"https://b.example/1 false", "https://c.example/1 true", "https://mine.example/1 true"}
	if !slices.Equal(urls, want) {
		t.Fatalf("inputs %q, want %q", urls, want)
	}
}
