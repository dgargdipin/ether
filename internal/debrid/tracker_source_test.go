package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
)

func TestQueuePrivateTorrentSource(t *testing.T) {
	const secret = "fixture-passkey-47"
	trackers := []string{
		"https://tracker.example/" + secret + "/announce",
		"https://backup.example/announce?passkey=" + secret,
	}
	bstr := func(v string) string { return fmt.Sprintf("%d:%s", len(v), v) }
	info := "d6:lengthi1234e4:name9:Movie.mkv7:privatei1ee"
	doc := "d8:announce" + bstr(trackers[0]) + "13:announce-listll" + bstr(trackers[1]) + "ee4:info" + info + "e"
	meta, err := newznab.ParseTorrent([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	magnet := newznab.MagnetFor(meta.InfoHash, "Movie.mkv", trackers)

	for _, tc := range []struct {
		name, kind string
		file       bool
	}{
		{"uploads original file", config.DebridAllDebrid, true},
		{"sends all trackers from a redirect", config.DebridOffcloud, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("GET /release", func(w http.ResponseWriter, r *http.Request) {
				if tc.file {
					fmt.Fprint(w, doc)
				} else {
					http.Redirect(w, r, magnet, http.StatusFound)
				}
			})
			mux.HandleFunc("GET /v4.1/magnet/status", func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, `{"status":"success","data":{"magnets":[]}}`)
			})
			mux.HandleFunc("GET /cloud/history", func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, `[]`)
			})
			mux.HandleFunc("POST /v4/magnet/upload/file", func(w http.ResponseWriter, r *http.Request) {
				sent.Add(1)
				f, _, err := r.FormFile("files[]")
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				defer f.Close()
				got, err := io.ReadAll(f)
				if err != nil || string(got) != doc {
					t.Error("provider did not receive the original torrent with both announce URLs")
				}
				fmt.Fprintf(w, `{"status":"success","data":{"files":[{"error":{"code":"MAGNET_INVALID_FILE","message":%q}}]}}`, "tracker credentials rejected: "+secret)
			})
			mux.HandleFunc("POST /cloud", func(w http.ResponseWriter, r *http.Request) {
				sent.Add(1)
				var in struct {
					URL string `json:"url"`
				}
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					t.Error(err)
				}
				u, err := url.Parse(in.URL)
				if err != nil || u.Scheme != "magnet" || !slices.Equal(u.Query()["tr"], trackers) {
					t.Error("provider magnet did not carry both announce URLs")
				}
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(w, `{"error":%q}`, "tracker credentials rejected: "+secret)
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			inner := newznab.NewManager(nil, []config.Indexer{{
				ID: "fixture", Name: "fixture", URL: server.URL, Enabled: true, Protocol: "torrent", DailyGrabs: 10,
			}}, newznab.Options{})
			var logs bytes.Buffer
			svc := NewService(config.Debrid{Providers: []config.DebridProvider{{
				ID: "test", Kind: tc.kind, APIKey: testKey, Enabled: true,
			}}}, Options{ProviderOptions: fastOpts(server.URL), Logger: slog.New(slog.NewTextHandler(&logs, nil))})
			idx := NewIndexer(inner, svc)
			rel := core.Release{
				ID: "fixture-release", GUID: "fixture-release", Indexer: "fixture", IndexerID: "fixture",
				Name: "Movie.mkv", Protocol: core.ProtocolTorrent, Private: true, InfoHash: meta.InfoHash, NZBURL: server.URL + "/release",
			}

			_, err := idx.QueueDownload(t.Context(), rel)
			if err == nil || errors.Is(err, core.ErrPrivateUncached) || sent.Load() != 1 {
				t.Fatalf("wanted one tracker-bearing provider request, got %d with %v", sent.Load(), err)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(logs.String(), secret) {
				t.Fatal("provider error or logs exposed the tracker passkey")
			}
			if !strings.Contains(logs.String(), "[redacted]") {
				t.Fatal("expected a redacted upstream diagnostic")
			}
		})
	}
}

func TestProviderDiagnosticRedactsEmbeddedSecrets(t *testing.T) {
	const key = "fixture-api-key"
	const passkey = "fixture-passkey-47"
	tracker := "https://tracker.example/announce/" + passkey + "?user=kip&passkey=track+secret"
	ctx := withTrackerRedaction(context.Background(), "magnet:?tr="+url.QueryEscape(tracker))
	for _, tc := range []struct{ message, key, want string }{
		{"skipped k kip", "k", "skipped k kip"},
		{"apikey-" + key + " rejected", key, "apikey-[redacted] rejected"},
		{"key_" + key + " rejected", key, "key_[redacted] rejected"},
		{key + "XYZ", key, "[redacted]XYZ"},
		{"api_key=k", "k", "api_key=[redacted]"},
		{`api_key="k" passkey='track secret'`, "k", "api_key=[redacted] passkey=[redacted]"},
		{"tr=http%3A%2F%2Ftracker%2Fannounce%2F" + passkey, "", "tr=[redacted-url]"},
		{"announce%3Fpasskey%3D" + passkey, "", "[redacted]%3Fpasskey%3D[redacted]"},
		{"passkey%3ak", "k", "passkey%3a[redacted]"},
		{"'track secret' track+secret track%20secret", "", "'[redacted]' [redacted] [redacted]"},
		{"failed to open " + tracker, "", "failed to open [redacted-url]"},
	} {
		if got := cleanProviderDiagnostic(ctx, tc.message, tc.key); got != tc.want {
			t.Errorf("diagnostic for %q = %q, want %q", tc.message, got, tc.want)
		}
	}
}
