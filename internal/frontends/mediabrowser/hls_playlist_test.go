package mediabrowser

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func TestSessionPlaylistResourcesResolveFromVideoAlias(t *testing.T) {
	const scope = "/sessions/media/session/scoped/"
	const segment = "g-3c93769fd3536345765c13e2677bb2a4-00000.ts"
	playlists := map[string]string{
		"master.m3u8": "#EXT-X-MEDIA:TYPE=SUBTITLES,URI=\"text-2/index.m3u8\"\n" +
			"#EXT-X-MEDIA:TYPE=AUDIO,URI=\"audio/a/index.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=400000\nbase/index.m3u8\n",
		"base/index.m3u8":    "#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4,\n" + segment + "\n",
		"text-2/index.m3u8":  "#EXTINF:4,\n00000.vtt\n",
		"audio/a/index.m3u8": "#EXTINF:4,\n00000.m4s\n",
	}
	broker := frontendtest.Sessions{ServeMediaFunc: func(w http.ResponseWriter, r *http.Request) {
		resource, scoped := strings.CutPrefix(r.URL.Path, scope)
		if body, ok := playlists[resource]; scoped && ok {
			body = "#EXTM3U\n" + body
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, body)
			}
			return
		}
		if scoped {
			switch resource {
			case "base/init.mp4", "base/" + segment, "text-2/00000.vtt", "audio/a/00000.m4s":
				_, _ = io.WriteString(w, resource)
				return
			}
		}
		http.NotFound(w, r)
	}}
	for _, protocol := range []string{"jellyfin", "emby"} {
		t.Run(protocol, func(t *testing.T) {
			inst := mountAnonTest(t, protocol, broker)
			for _, mount := range []string{"", "/" + protocol} {
				alias, _ := url.Parse("https://ether.example" + mount + "/Videos/item/master.m3u8")
				get := func(path string) *httptest.ResponseRecorder {
					w := httptest.NewRecorder()
					inst.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
					return w
				}
				for playlist, refs := range map[string][]string{
					"master.m3u8":        {"base/index.m3u8", "text-2/index.m3u8", "audio/a/index.m3u8"},
					"base/index.m3u8":    {"base/init.mp4", "base/" + segment},
					"text-2/index.m3u8":  {"text-2/00000.vtt"},
					"audio/a/index.m3u8": {"audio/a/00000.m4s"},
				} {
					w := get(mount + scope + playlist)
					if w.Code != http.StatusOK || w.Header().Get("Content-Length") != strconv.Itoa(w.Body.Len()) {
						t.Fatalf("%s%s response = %d, %v", mount, playlist, w.Code, w.Header())
					}
					for _, resource := range refs {
						path := mount + scope + resource
						body := w.Body.String()
						if !strings.Contains(body, "\n"+path+"\n") && !strings.Contains(body, `URI="`+path+`"`) {
							t.Fatalf("%s URI missing in %s", path, w.Body.String())
						}
						ref, _ := url.Parse(path)
						if target := get(alias.ResolveReference(ref).RequestURI()); target.Code != http.StatusOK {
							t.Fatalf("%s = %d", path, target.Code)
						}
					}
				}
			}
		})
	}
}

func TestVideoHLSBothURLResolvers(t *testing.T) {
	const scope = "/sessions/media/session/scoped/"
	const item = "item"
	const master = "#EXTM3U\n#EXT-X-MEDIA:TYPE=SUBTITLES,URI=\"text-2/index.m3u8\"\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,URI=\"audio/a/index.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=400000\nbase/index.m3u8\n"
	const media = "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4,\n0.ts\n"
	bodies := map[string]string{
		"master.m3u8":        master,
		"base/index.m3u8":    media,
		"text-2/index.m3u8":  "#EXTM3U\n#EXTINF:4,\n0.vtt\n",
		"audio/a/index.m3u8": "#EXTM3U\n#EXTINF:4,\n0.m4s\n",
		"live/index.m3u8":    "#EXTM3U\n#EXT-X-MAP:URI=\"./resource/init\"\n#EXTINF:4,\n./relay/0.ts?offset=1\n",
	}
	broker := frontendtest.Sessions{ServeMediaFunc: func(w http.ResponseWriter, r *http.Request) {
		resource, scoped := strings.CutPrefix(r.URL.Path, scope)
		if !scoped || r.URL.Query().Get(frontend.MediaBrowserHLSItemParam) != item {
			http.NotFound(w, r)
			return
		}
		if body, ok := bodies[resource]; ok {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, body)
			return
		}
		switch resource {
		case "base/init.mp4", "base/0.ts", "text-2/0.vtt", "audio/a/0.m4s", "live/resource/init":
		case "live/relay/0.ts":
			if r.URL.Query().Get("offset") != "1" {
				http.Error(w, "missing offset", http.StatusBadRequest)
				return
			}
		default:
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, resource)
	}}
	for _, protocol := range []string{"jellyfin", "emby"} {
		inst := mountAnonTest(t, protocol, broker)
		for _, mount := range []string{"", "/" + protocol} {
			for kind, entrypoint := range map[string]string{"vod": "master.m3u8", "live": "live/index.m3u8"} {
				t.Run(protocol+mount+"/"+kind, func(t *testing.T) {
					itemBase := "https://ether.example" + mount + "/Videos/" + item + "/"
					fetch := func(raw string) string {
						t.Helper()
						w := httptest.NewRecorder()
						inst.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, raw, nil))
						if w.Code != http.StatusOK {
							t.Fatalf("%s returned %d: %s", raw, w.Code, w.Body)
						}
						return w.Body.String()
					}
					var follow func(string, int) int
					follow = func(raw string, depth int) int {
						t.Helper()
						if depth > 2 {
							t.Fatal("unexpected playlist nesting")
						}
						body := fetch(raw)
						if !strings.HasPrefix(body, "#EXTM3U") {
							return 1
						}
						var refs []string
						for _, line := range strings.Split(body, "\n") {
							if line != "" && !strings.HasPrefix(line, "#") {
								refs = append(refs, line)
							}
							for _, attr := range playlistURIAttribute.FindAllStringSubmatch(line, -1) {
								refs = append(refs, attr[2])
							}
						}
						base, err := url.Parse(raw)
						if err != nil {
							t.Fatal(err)
						}
						leaves := 0
						for _, ref := range refs {
							resolved, err := base.Parse(ref)
							if err != nil {
								t.Fatal(err)
							}
							joined := itemBase + ref
							if resolved.String() != joined {
								t.Fatalf("RFC resolves %q to %q, Infuse to %q", ref, resolved, joined)
							}
							leaves += follow(joined, depth+1)
						}
						return leaves
					}
					want := 4
					if kind == "live" {
						want = 2
					}
					start := "https://ether.example" + mount + videoHLSURL(item, scope+entrypoint)
					if got := follow(start, 0); got != want {
						t.Fatalf("followed %d resources, want %d", got, want)
					}
					if legacy := fetch(itemBase + scope + entrypoint); !strings.Contains(legacy, mount+scope) {
						t.Fatalf("recovery playlist lost its legacy scope: %s", legacy)
					}
				})
			}
		}
	}
}
