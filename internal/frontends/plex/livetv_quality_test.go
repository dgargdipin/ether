package plex

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func TestLivePlaybackQualityUsesExplicitRequestLimits(t *testing.T) {
	for _, tc := range []struct {
		name, query            string
		width, height, bitrate int
	}{
		{"tablet", "maxVideoBitrate=4000&videoResolution=1280x720", 1280, 720, 4000},
		{"lower bitrate wins", "maxVideoBitrate=6000&videoBitrate=4000&videoResolution=1920%3A1080", 1920, 1080, 4000},
		{"height only", "videoResolution=720p", 0, 720, 0},
		{"portrait dimensions", "videoResolution=720X1280", 1280, 720, 0},
		{"decoder profile only", "X-Plex-Client-Profile-Extra=add-limitation&videoQuality=100", 0, 0, 0},
		{"invalid limits", "maxVideoBitrate=-1&videoBitrate=Auto&videoResolution=0x720", 0, 0, 0},
		{"no limits", "protocol=hls", 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, err := url.ParseQuery(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			got := livePlaybackQuality(q)
			want := frontend.LiveTVPlaybackQuality{MaxWidth: tc.width, MaxHeight: tc.height, MaxBitrateKbps: tc.bitrate}
			if got != want {
				t.Fatalf("limits = %+v, want %+v", got, want)
			}
		})
	}
}

type liveQualityRouteFixture struct {
	frontendtest.LiveTV
	info  frontend.LiveTVSessionInfo
	tunes int
}

func (f *liveQualityRouteFixture) AllowedChannel(_ context.Context, _ *frontend.User, id string) (frontend.LiveTVChannel, error) {
	if id != f.info.Channel.ID {
		return frontend.LiveTVChannel{}, frontend.ErrNotFound
	}
	return f.info.Channel, nil
}

func (f *liveQualityRouteFixture) TuneWithSession(_ context.Context, _ *frontend.User, _ string, _ frontend.ClientCaps, _ string) (frontend.LiveTVSessionInfo, error) {
	f.tunes++
	return f.info, nil
}

func (f *liveQualityRouteFixture) Session(_ context.Context, id string, u *frontend.User) (frontend.LiveTVSessionInfo, error) {
	if id != f.info.ID {
		return frontend.LiveTVSessionInfo{}, frontend.ErrNotFound
	}
	if u == nil || u.ID != ownerUser.ID {
		return frontend.LiveTVSessionInfo{}, frontend.ErrForbidden
	}
	return f.info, nil
}

func (f *liveQualityRouteFixture) SessionWithQuality(ctx context.Context, id string, u *frontend.User, quality frontend.LiveTVPlaybackQuality) (frontend.LiveTVSessionInfo, error) {
	if _, err := f.Session(ctx, id, u); err != nil {
		return frontend.LiveTVSessionInfo{}, err
	}
	f.info.MediaInfo = &frontend.MediaInfo{
		BitrateKbps: quality.MaxBitrateKbps,
		Streams:     []frontend.StreamInfo{{Type: "video", Codec: "h264", Width: quality.MaxWidth, Height: quality.MaxHeight}},
	}
	return f.info, nil
}

func (f *liveQualityRouteFixture) ServePlaylist(w http.ResponseWriter, r *http.Request, id string, u *frontend.User) {
	info, err := f.Session(r.Context(), id, u)
	if err != nil {
		writeHTTPError(w, http.StatusForbidden)
		return
	}
	fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=%d,RESOLUTION=%dx%d\n/livetv/sessions/%s/0/index.m3u8\n",
		info.MediaInfo.BitrateKbps*1000, info.MediaInfo.Video().Width, info.MediaInfo.Video().Height, id)
}

func TestPlexLivePlaybackKeepsLateQualityOnTheTune(t *testing.T) {
	const sessionPath = "/livetv/sessions/live-quality-fixture"
	const universal = "/video/:/transcode/universal/"
	for _, tc := range []struct {
		name        string
		negotiateAt string
	}{
		{"decision", "decision"},
		{"start", "start.m3u8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			t.Cleanup(func() { _ = f.srv.Close() })
			live := &liveQualityRouteFixture{info: frontend.LiveTVSessionInfo{
				ID: "live-quality-fixture", Channel: frontend.LiveTVChannel{ID: "7", Name: "Fixture channel"}, StartedAt: fixedNow,
				MediaInfo: &frontend.MediaInfo{BitrateKbps: 8000, Streams: []frontend.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}},
			}}
			f.srv.setLiveTV(live)
			f.srv.setTestSubscription(true)
			if tune := f.request(t, http.MethodPost, "/livetv/dvrs/1/channels/7/tune", nil); tune.Code != http.StatusOK || !strings.Contains(tune.Body.String(), sessionPath) {
				t.Fatalf("tune did not publish the expected session: %d %s", tune.Code, tune.Body.String())
			}
			path := "?path=" + url.QueryEscape(sessionPath)
			capped := universal + tc.negotiateAt + path + "&maxVideoBitrate=4000&videoResolution=1280x720"
			if resp := f.get(t, capped, "X-Plex-Token", friendToken); resp.Code != http.StatusForbidden {
				t.Fatalf("viewer without access to the tune was admitted: %d %s", resp.Code, resp.Body.String())
			}
			if resp := f.request(t, http.MethodHead, universal+"decision"+path+"&maxVideoBitrate=1000", nil); resp.Code != http.StatusOK {
				t.Fatalf("decision HEAD status = %d", resp.Code)
			}
			if got := live.info.MediaInfo.BitrateKbps; got != 8000 {
				t.Fatalf("request without negotiation rights changed the bitrate to %d", got)
			}
			if resp := f.get(t, capped); resp.Code != http.StatusOK {
				t.Fatalf("late quality request: %d %s", resp.Code, resp.Body.String())
			} else if tc.negotiateAt == "start.m3u8" && !strings.Contains(resp.Body.String(), "BANDWIDTH=4000000,RESOLUTION=1280x720") {
				t.Fatalf("first playlist used an uncapped rendition: %s", resp.Body.String())
			}
			start := f.get(t, universal+"start.m3u8"+path)
			if start.Code != http.StatusOK || !strings.Contains(start.Body.String(), "BANDWIDTH=4000000,RESOLUTION=1280x720") {
				t.Fatalf("start lost the negotiated quality: %d %s", start.Code, start.Body.String())
			}
			if live.tunes != 1 {
				t.Fatalf("late quality request retuned the channel: tunes = %d", live.tunes)
			}
		})
	}
}
