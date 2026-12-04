package m3u

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func TestPlaylistEscapesChannelMetadataAndRejectsUnsafeURLs(t *testing.T) {
	var out bytes.Buffer
	err := writePlaylist(&out, "https://ether.example/m3u/grant/guide.xml", []playlistEntry{{ID: "channel\"\n#EXTINF:bad", Name: "News\r\nInjected", Group: "News\"\r\nWeather", StreamURL: "https://ether.example/m3u/scoped"}})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 3 || lines[2] != "https://ether.example/m3u/scoped" || strings.Contains(lines[1], "\r") {
		t.Fatalf("unexpected playlist: %q", out.String())
	}
	if !strings.Contains(lines[1], `group-title="News   Weather"`) {
		t.Fatalf("group not escaped: %s", lines[1])
	}
	for _, bad := range []string{"https://ether.example/a\nhttp://evil.example", "https://user:pass@ether.example/a", "file:///tmp/media", "/relative"} {
		out.Reset()
		if err := writePlaylist(&out, "https://ether.example/m3u/grant/guide.xml", []playlistEntry{{StreamURL: bad}}); err == nil {
			t.Fatalf("accepted unsafe URL %q", bad)
		}
		if out.Len() != 0 {
			t.Fatalf("wrote partial playlist for %q", bad)
		}
	}
}

func TestPlaylistContainsOnlyViewerChannelsAndScopedMediaURLs(t *testing.T) {
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(_ context.Context, credential string) (*frontend.Viewer, error) {
			if credential != "grant" {
				return nil, errors.New("bad grant")
			}
			return &frontend.Viewer{ID: 7}, nil
		}},
		Sessions:     frontendtest.Sessions{},
		LazyStreams:  &channelIssuer{path: "/sessions/lineup/opaque/"},
		Capabilities: frontendtest.Capabilities{},
		ClientIP:     func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("192.168.1.7"), true },
		LiveTV: frontendtest.LiveTV{ChannelsFunc: func(_ context.Context, viewer *frontend.Viewer) ([]frontend.LiveChannel, error) {
			if viewer.ID != 7 {
				t.Fatal("wrong viewer")
			}
			return []frontend.LiveChannel{{ID: "allowed", Name: "News", Group: "Provider Raw", Groups: []frontend.LiveGroup{{ID: "owners-news", Name: "World News"}}, Images: []frontend.Image{{}}}}, nil
		}},
		ImageGrants: frontendtest.ImageGrants{IssueFunc: func(_ context.Context, req frontend.ImageGrantRequest) (string, error) {
			if req.Credential != "grant" || req.Channel != "allowed" {
				t.Fatal("image scope")
			}
			return "image-capability", nil
		}},
		SurfaceURL: func(context.Context, *http.Request) (string, error) { return "https://ether.example/m3u", nil },
	}
	inst, err := (Frontend{}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	guide := httptest.NewRecorder()
	inst.Handler().ServeHTTP(guide, httptest.NewRequest("GET", "/m3u/grant/guide.xml", nil))
	if guide.Code != 200 || strings.Contains(guide.Body.String(), "grant") || !strings.Contains(guide.Body.String(), "/image/image-capability") {
		t.Fatal("XMLTV exposed credential or lost scoped artwork", guide.Code, guide.Body)
	}
	for _, tc := range []struct {
		credential string
		status     int
	}{{"grant", 200}, {"invalid", 401}} {
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/m3u/"+tc.credential+"/playlist.m3u", nil))
		if w.Code != tc.status {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		if tc.status == 200 && (!strings.HasPrefix(w.Body.String(), `#EXTM3U url-tvg="https://ether.example/m3u/grant/guide.xml" x-tvg-url="https://ether.example/m3u/grant/guide.xml"`+"\n") || !strings.Contains(w.Body.String(), `tvg-id="allowed"`) || !strings.Contains(w.Body.String(), `group-title="World News"`) || strings.Contains(w.Body.String(), "Provider Raw") || !strings.Contains(w.Body.String(), "https://ether.example/m3u/sessions/lineup/opaque/YWxsb3dlZA/live/index.m3u8")) {
			t.Fatalf("playlist %q", w.Body.String())
		}
		if tc.status == 200 {
			want := "#EXTM3U url-tvg=\"https://ether.example/m3u/grant/guide.xml\" x-tvg-url=\"https://ether.example/m3u/grant/guide.xml\"\n" +
				"#EXTINF:-1 tvg-id=\"allowed\" tvg-name=\"News\" tvg-logo=\"https://ether.example/m3u/image/image-capability\" group-title=\"World News\",News\n" +
				"https://ether.example/m3u/sessions/lineup/opaque/YWxsb3dlZA/live/index.m3u8\n"
			if w.Body.String() != want {
				t.Fatalf("playlist bytes changed:\n got %q\nwant %q", w.Body.String(), want)
			}
		}
	}
}
