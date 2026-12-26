package debrid

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

func TestKeepReadOnly(t *testing.T) {
	opts := fastOpts("https://provider.invalid")
	user := "owner"
	opts.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || lane.Of(r.Context()).Lane != lane.BackgroundKept {
			t.Fatalf("unexpected departure %s %s", r.Method, r.URL.Path)
		}
		var body string
		h := make(http.Header)
		switch r.URL.Path {
		case "/user":
			body = fmt.Sprintf(`{"username":%q,"type":"premium"}`, user)
		case "/torrents":
			body = fmt.Sprintf(`[{"id":"a","hash":%q,"status":"queued"},{"id":"b","hash":%q,"status":"downloaded"}]`, testHash, testHash)
			h.Set("X-Total-Count", "2")
		case "/torrents/info/b":
			body = fmt.Sprintf(`{"id":"b","hash":%q,"status":"downloaded","files":[{"id":1,"path":"/a.mkv","bytes":123,"selected":0},{"id":2,"path":"/b.mkv","bytes":456,"selected":1}],"links":["https://invalid"]}`, testHash)
		default:
			t.Fatal(r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	e := newEntry(config.DebridProvider{Enabled: true, Kind: config.DebridRealDebrid, ID: "rd"}, 4)
	e.p = newRealDebrid(testKey, opts)
	svc := &Service{entries: []*entry{e}, now: time.Now}
	ctx := t.Context()
	a := svc.KeepInventories(ctx)[0]
	if a.Err != nil || a.Fingerprint == "" || len(a.Items[testHash]) != 2 || !a.Items[testHash][0].Pending {
		t.Fatal(a.Err, a.Items)
	}
	files, err := a.Files(ctx, testHash, "b")
	if err != nil || len(files) != 2 || files[0].Selected || !files[1].Selected || files[1].Path != "b.mkv" {
		t.Fatal(files, err)
	}
	user = ""
	unknown := svc.KeepInventories(ctx)[0]
	if unknown.Err == nil || unknown.Fingerprint != "" || len(unknown.Items) != 0 {
		t.Fatal("anonymous snapshot")
	}
	svc.entries = nil
	if a.Current() {
		t.Fatal("old configuration")
	}
}
func TestKeepHintLane(t *testing.T) {
	var r hintRunner
	defer r.close()
	ctx := core.WithIndexerPurpose(core.WithKeptBackground(context.Background()), core.IndexerPurposeKeep)
	r.enqueue(ctx, "movie", func(c context.Context) {
		if !core.KeepWork(c) || searchHintsAllowed(c) {
			t.Error("Keep hints can reserve playback slots")
		}
	})
	r.wait()
}

func TestKeepAdapters(t *testing.T) {
	ctx := core.WithKeptBackground(t.Context())
	opts := fastOpts("https://provider.invalid")
	opts.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if lane.Of(r.Context()).Lane != lane.BackgroundKept {
			t.Fatal("unmarked read")
		}
		var body string
		switch r.Method + " " + r.URL.Path {
		case "GET /v4.1/magnet/status":
			body = `{"status":"success","data":{"magnets":[{"id":7,"hash":"HASH","statusCode":4}]}}`
		case "POST /v4/magnet/files":
			body = `{"status":"success","data":{"magnets":[{"id":7,"files":[{"n":"Movie.mkv","s":99,"l":"redact"}]}]}}`
		case "GET /queued/getqueued":
			if r.URL.Query().Get("type") != "torrent" || r.URL.Query().Get("bypass_cache") != "true" {
				t.Error("queue parameters")
			}
			body = `{"success":true,"data":[{"id":7,"type":"torrent","hash":"0123456789abcdef0123456789abcdef01234567"}]}`
		case "GET /torrents/mylist":
			row := `{"id":7,"hash":"HASH","download_finished":true,"download_present":true,"files":[{"id":8,"name":"Movie.mkv","size":99}]}`
			if r.URL.Query().Get("id") == "" {
				row = "[" + row + "]"
			}
			body = `{"success":true,"data":` + row + "}"
		case "GET /seedbox/list":
			body = `{"success":true,"value":[{"id":"7","hashString":"HASH","downloadPercent":100,"files":[{"name":"Movie.mkv","size":99}]}]}`
		case "GET /cloud/history":
			body = `[{"requestId":"7","originalLink":"magnet:?xt=urn:btih:HASH","status":"downloaded"}]`
		case "POST /cloud/status":
			body = `{"status":"downloaded"}`
		case "GET /cloud/explore/7":
			body = `[{"path":"Movie.mkv","size":99,"url":"redact"}]`
		case "GET /api/jobs":
			body = `[{"id":"7","info_hash":"HASH","status":"complete"}]`
		case "GET /api/jobs/7":
			body = `{"id":"7","info_hash":"HASH","status":"complete","stream_urls":[{"file_name":"Movie.mkv","size":99,"signed_url":"redact"}]}`
		default:
			t.Fatalf("unexpected provider call %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(strings.ReplaceAll(body, "HASH", testHash)))}, nil
	})}
	for _, p := range []Provider{newAllDebrid(testKey, opts), newTorBox(testKey, opts), newDebridLink(testKey, opts), newOffcloud(testKey, opts), newTorrin(testKey, opts)} {
		t.Run(p.Kind(), func(t *testing.T) {
			inv := KeepInventory{Items: map[string][]KeepItem{}}
			if err := inv.list(ctx, p); err != nil {
				t.Fatal(err)
			}
			if p.Kind() == "torbox" {
				queued := inv.Items["0123456789abcdef0123456789abcdef01234567"]
				if len(queued) != 1 || !queued[0].Pending {
					t.Fatal("queue-only item missing", queued)
				}
			}
			items := inv.Items[testHash]
			if len(items) != 1 || items[0].Pending {
				t.Fatal(inv.Items)
			}
			files, err := keepFiles(ctx, p, testHash, items[0].ID)
			if err != nil || len(files) != 1 || files[0] != (KeepFile{"Movie.mkv", 99, true}) {
				t.Fatal(files, err)
			}
		})
	}
}

func TestKeepSkipsUnlistedAdaptersBeforeAccountRead(t *testing.T) {
	opts := fastOpts("https://provider.invalid")
	called := false
	opts.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		called = true
		return nil, ErrListIncomplete
	})}
	e := newEntry(config.DebridProvider{Enabled: true, Kind: config.DebridPremiumize, ID: "pm"}, 4)
	e.p = newPremiumize(testKey, opts)
	db := newEntry(config.DebridProvider{Enabled: true, Kind: config.DebridDebridge, ID: "db"}, 4)
	db.p = newDebridge(testKey, opts)
	svc := &Service{entries: []*entry{e, db}, now: time.Now}
	if accounts := svc.KeepInventories(t.Context()); called || len(accounts) != 0 {
		t.Fatal("nonbinding account included", called, len(accounts))
	}
}
