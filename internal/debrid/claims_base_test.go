package debrid

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// These fakes and cases use nothing the claims added, so the expected
// request sequences below were recorded on the code before claims and pin
// that behaviour, not merely claims on against claims off.

// requestLog records the method and path of every provider request, and
// the body of a form-encoded one.
type requestLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *requestLog) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		line := r.Method + " " + r.URL.Path
		if r.Header.Get("Content-Type") == "application/x-www-form-urlencoded" {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			line += " " + string(body)
		}
		l.mu.Lock()
		l.lines = append(l.lines, line)
		l.mu.Unlock()
		h.ServeHTTP(w, r)
	})
}

func (l *requestLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.lines)
}

func debridgeStreamHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/streams" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{"redirectable":false,"ttl_seconds":3600,"files":[{"path":"Movie.2024/Movie.2024.mkv","size":3000000000,"link":"https://cdn.example/movie"}]}`)
	})
}

func premiumizeHandler(t *testing.T, creates *int) http.Handler {
	srv := premiumizeServer(t, false, creates)
	srv.Close()
	return srv.Config.Handler
}

func tbOK(w http.ResponseWriter, data string) {
	fmt.Fprintf(w, `{"success":true,"error":null,"detail":"ok","data":%s}`, data)
}

// tbQueuedHandler queues every add: createtorrent answers with a queued id.
func tbQueuedHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/torrents/createtorrent":
			tbOK(w, fmt.Sprintf(`{"queued_id":456,"hash":"%s"}`, testHash))
		case "/queued/controlqueued":
			tbOK(w, `null`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

// baseCase is one provider kind's fake and acquisition.
type baseCase struct {
	name     string
	handler  func(t *testing.T) http.Handler
	provider func(base string) Provider
	req      func() AcquireRequest
	wantErr  bool
	// requests is what the acquisition sent before claims existed, and err
	// the error it ended with ("" for none).
	requests []string
	err      string
	// ruleKeeps: the removal rule keeps the item today's last request
	// deleted (see ruleRequests).
	ruleKeeps bool
}

func baseCases() []baseCase {
	return []baseCase{
		{name: config.DebridRealDebrid, handler: func(t *testing.T) http.Handler { return (&fakeRD{cached: true}).handler(t) },
			provider: func(b string) Provider { return newRealDebrid(testKey, fastOpts(b)) }, req: func() AcquireRequest { return acquireReq(true) },
			requests: []string{"POST /torrents/addMagnet magnet=magnet%3A%3Fxt%3Durn%3Abtih%3Aabababababababababababababababababababab", "GET /torrents/info/T1", "POST /torrents/selectFiles/T1 files=1", "GET /torrents/info/T1"},
			err:      ""},
		{name: config.DebridAllDebrid, handler: func(t *testing.T) http.Handler { return (&fakeAD{ready: true}).handler(t) },
			provider: func(b string) Provider { return newAllDebrid(testKey, fastOpts(b)) }, req: func() AcquireRequest { return acquireReq(true) },
			requests: []string{"GET /v4.1/magnet/status", "POST /v4/magnet/upload magnets%5B%5D=magnet%3A%3Fxt%3Durn%3Abtih%3Aabababababababababababababababababababab", "POST /v4/magnet/files id%5B%5D=555"},
			err:      ""},
		{name: config.DebridTorBox, handler: func(t *testing.T) http.Handler { return (&fakeTorBox{cached: true}).handler(t) },
			provider: func(b string) Provider { return newTorBox(testKey, fastOpts(b)) }, req: func() AcquireRequest { return episodeReq(true) },
			requests: []string{"POST /torrents/createtorrent", "GET /torrents/mylist"},
			err:      ""},
		{name: config.DebridDebridLink, handler: func(t *testing.T) http.Handler { return (&fakeDL{cached: true}).handler(t) },
			provider: func(b string) Provider { return newDebridLink(testKey, fastOpts(b)) }, req: func() AcquireRequest { return episodeReq(true) },
			requests: []string{"POST /seedbox/add url=abababababababababababababababababababab", "GET /seedbox/list"},
			err:      ""},
		{name: config.DebridOffcloud, handler: func(t *testing.T) http.Handler { return (&fakeOC{cached: true}).handler(t) },
			provider: func(b string) Provider { return newOffcloud(testKey, fastOpts(b)) }, req: func() AcquireRequest { return episodeReq(true) },
			requests: []string{"POST /cache/info", "POST /cloud", "GET /cloud/explore/R1"},
			err:      ""},
		{name: config.DebridPremiumize, handler: func(t *testing.T) http.Handler { var n int; return premiumizeHandler(t, &n) },
			provider: func(b string) Provider { return newPremiumize(testKey, fastOpts(b)) }, req: func() AcquireRequest { return acquireReq(false) }, wantErr: true,
			requests: []string{"GET /cache/check", "POST /transfer/create apikey=test-key-123&src=magnet%3A%3Fxt%3Durn%3Abtih%3Aabababababababababababababababababababab"},
			err:      "premiumize: not cached by any debrid provider: not available yet"},
		{name: config.DebridDebridge, handler: func(*testing.T) http.Handler { return debridgeStreamHandler() },
			provider: func(b string) Provider { return newDebridge(testKey, fastOpts(b)) }, req: func() AcquireRequest { return acquireReq(true) },
			requests: []string{"POST /v1/streams"},
			err:      ""},
		{name: config.DebridRealDebrid + "/uncached", handler: func(t *testing.T) http.Handler { return (&fakeRD{cached: false}).handler(t) },
			provider: func(b string) Provider { return newRealDebrid(testKey, fastOpts(b)) }, req: func() AcquireRequest { return acquireReq(true) }, wantErr: true,
			requests: []string{"POST /torrents/addMagnet magnet=magnet%3A%3Fxt%3Durn%3Abtih%3Aabababababababababababababababababababab", "GET /torrents/info/T1", "POST /torrents/selectFiles/T1 files=1", "GET /torrents/info/T1", "DELETE /torrents/delete/T1"},
			err:      "real-debrid: torrent is downloading: not cached by any debrid provider: not available yet"},
		{name: config.DebridAllDebrid + "/not-ready", handler: func(t *testing.T) http.Handler { return (&fakeAD{ready: false}).handler(t) },
			provider: func(b string) Provider { return newAllDebrid(testKey, fastOpts(b)) }, req: func() AcquireRequest { return acquireReq(true) }, wantErr: true,
			requests: []string{"GET /v4.1/magnet/status", "POST /v4/magnet/upload magnets%5B%5D=magnet%3A%3Fxt%3Durn%3Abtih%3Aabababababababababababababababababababab", "GET /v4.1/magnet/status", "GET /v4.1/magnet/status", "GET /v4.1/magnet/status", "POST /v4/magnet/delete id=555"},
			err:      "alldebrid: magnet is not ready: not cached by any debrid provider: not available yet"},
		{name: config.DebridTorBox + "/not-cached", handler: func(t *testing.T) http.Handler { return (&fakeTorBox{cached: false}).handler(t) },
			provider: func(b string) Provider { return newTorBox(testKey, fastOpts(b)) }, req: func() AcquireRequest { return episodeReq(true) }, wantErr: true,
			requests: []string{"POST /torrents/createtorrent"},
			err:      "torbox: not cached: not cached by any debrid provider: not available yet"},
		{name: config.DebridTorBox + "/queued", handler: func(*testing.T) http.Handler { return tbQueuedHandler() },
			provider: func(b string) Provider { return newTorBox(testKey, fastOpts(b)) }, req: func() AcquireRequest { return acquireReq(true) }, wantErr: true,
			requests: []string{"POST /torrents/createtorrent", "POST /queued/controlqueued"},
			err:      "torbox: torrent queued: not cached by any debrid provider: not available yet", ruleKeeps: true},
		{name: config.DebridDebridLink + "/uncached", handler: func(t *testing.T) http.Handler { return (&fakeDL{cached: false}).handler(t) },
			provider: func(b string) Provider { return newDebridLink(testKey, fastOpts(b)) }, req: func() AcquireRequest { return episodeReq(false) }, wantErr: true,
			requests: []string{"POST /seedbox/add url=magnet%3A%3Fxt%3Durn%3Abtih%3Aabababababababababababababababababababab", "GET /seedbox/list", "GET /seedbox/list", "GET /seedbox/list"},
			err:      "debrid-link: torrent is not ready: not cached by any debrid provider: not available yet"},
		{name: config.DebridOffcloud + "/not-ready", handler: func(t *testing.T) http.Handler { return (&fakeOC{cached: true, state: "downloading"}).handler(t) },
			provider: func(b string) Provider { return newOffcloud(testKey, fastOpts(b)) }, req: func() AcquireRequest { return episodeReq(true) }, wantErr: true,
			requests: []string{"POST /cache/info", "POST /cloud", "POST /cloud/status", "POST /cloud/status", "POST /cloud/remove"},
			err:      "offcloud: cloud download is not ready: not cached by any debrid provider: not available yet", ruleKeeps: true},
	}
}

// runBase runs one acquisition against a fresh fake, with edit applied to
// the request, and returns the requests it sent. Like every acquisition
// the service makes, it has a claim scope (this installation, a working
// record) unless edit sets another; with its own scope the requests are
// read once the acquisition settled and any removal it deferred finished.
func runBase(t *testing.T, tc baseCase, ctx context.Context, edit func(*AcquireRequest)) ([]string, *Acquired, error) {
	t.Helper()
	own := claimTestScope(store.OpenTest(t), strings.Split(tc.name, "/")[0], true)
	log, req, acq, err := runBaseLog(t, tc, ctx, func(r *AcquireRequest) {
		r.claims = own
		if edit != nil {
			edit(r)
		}
	})
	if req.claims == own {
		own.settle(acq, err)
		settleRemovals(t, own)
	}
	return log.snapshot(), acq, err
}

// runBaseLog is runBase for a caller that reads the requests itself, after
// settling the request's claims.
func runBaseLog(t *testing.T, tc baseCase, ctx context.Context, edit func(*AcquireRequest)) (*requestLog, AcquireRequest, *Acquired, error) {
	t.Helper()
	log := &requestLog{}
	srv := httptest.NewServer(log.wrap(tc.handler(t)))
	t.Cleanup(srv.Close)
	req := tc.req()
	if edit != nil {
		edit(&req)
	}
	acq, err := tc.provider(srv.URL).Acquire(ctx, req)
	if err != nil {
		err = scrubbedErr{msg: strings.ReplaceAll(err.Error(), srv.URL, "URL"), err: err}
	}
	return log, req, acq, err
}

// ruleRequests is what tc sends under the removal rule: the requests
// recorded before claims, less the delete the rule no longer makes. The
// rule keeps TorBox's queued entry and Offcloud's item (no proof it made
// it), and every item whose claim did not commit.
func ruleRequests(tc baseCase, committed bool) []string {
	return ruleTrace(tc.requests, tc.ruleKeeps, committed)
}

// ruleTrace applies the removal rule to a trace recorded before claims.
func ruleTrace(requests []string, keeps, committed bool) []string {
	if len(requests) == 0 || !isRemoveRequest(requests[len(requests)-1]) {
		return requests
	}
	if keeps || !committed {
		return requests[:len(requests)-1]
	}
	last := len(requests) - 1
	if requestPath(requests[last]) == "POST /v4/magnet/delete" {
		return slices.Insert(slices.Clone(requests), last, "GET /v4.1/magnet/status")
	}
	return requests
}

func isRemoveRequest(line string) bool {
	switch requestPath(line) {
	case "POST /v4/magnet/delete", "DELETE /torrents/delete/T1", "POST /cloud/remove", "POST /queued/controlqueued":
		return true
	}
	return false
}

// scrubbedErr is an error with the fake's address taken out of its text.
type scrubbedErr struct {
	msg string
	err error
}

func (e scrubbedErr) Error() string { return e.msg }
func (e scrubbedErr) Unwrap() error { return e.err }

// tbGone answers TorBox's looks at torrent id as gone, once each: a list
// read (/torrents/mylist) and, when asked for, a link request
// (/torrents/requestdl). It fails the test if any of those answers was
// never asked for: a test that means to reach the provider's answer must
// reach it.
func tbGone(t *testing.T, base http.Handler, id string, paths ...string) http.Handler {
	if len(paths) == 0 {
		paths = []string{"/torrents/mylist"}
	}
	var mu sync.Mutex
	used := map[string]bool{}
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, p := range paths {
			if !used[p] {
				t.Errorf("TorBox's gone answer at %s for torrent %s was never asked for", p, id)
			}
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mu.Lock()
		hit := slices.Contains(paths, r.URL.Path) && !used[r.URL.Path] && (q.Get("id") == id || q.Get("torrent_id") == id)
		if hit {
			used[r.URL.Path] = true
		}
		mu.Unlock()
		switch {
		case !hit:
			base.ServeHTTP(w, r)
		case r.URL.Path == "/torrents/requestdl":
			fmt.Fprint(w, `{"success":false,"error":"ITEM_NOT_FOUND","detail":"Item not found.","data":null}`)
		default:
			tbOK(w, `null`)
		}
	})
}

// requestPath is a logged request without its body.
func requestPath(line string) string {
	method, rest, _ := strings.Cut(line, " ")
	path, _, _ := strings.Cut(rest, " ")
	return method + " " + path
}

// errText is err's message, "" for nil.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestBaseRequestSequences(t *testing.T) {
	for _, tc := range baseCases() {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := runBase(t, tc, context.Background(), nil)
			if (err != nil) != tc.wantErr {
				t.Fatalf("acquire: %v", err)
			}
			if errText(err) != tc.err {
				t.Fatalf("error %q, want %q", errText(err), tc.err)
			}
			if want := ruleRequests(tc, true); !slices.Equal(got, want) {
				t.Fatalf("requests\n%q\nwant\n%q", got, want)
			}
		})
	}
}

// baseClaimCheck, set where claims exist, checks that a pinned run left
// one claim per add. Nil on the code before claims, where the pins were
// recorded.
var baseClaimCheck func(t *testing.T, svc *Service, adds int)

// A forced refresh outside Play, under the file's link gate, whose link
// request the provider answers with "not found" adds the torrent anew, as
// before claims: the requests and the result are those recorded on the
// code before claims. The re-add has its claim.
func TestBaseGatedRefreshReaddsGoneItem(t *testing.T) {
	f := &fakeTorBox{cached: true}
	var log requestLog
	base := f.handler(t)
	srv := httptest.NewServer(log.wrap(tbGone(t, base, "99", "/torrents/requestdl"))) // the provider says the file's torrent is gone
	defer srv.Close()
	p := newTorBox(testKey, fastOpts(srv.URL))
	cfg := config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{{ID: "tb", Kind: config.DebridTorBox, APIKey: testKey, Enabled: true}}}
	svc := NewService(cfg, Options{DB: store.OpenTest(t), NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return p, nil }})
	defer svc.Close()
	eng := NewEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), BlockSize: testBlock, Logger: svc.log})
	defer eng.Close()
	file := &remoteFile{e: eng, expiredGen: -1, size: 1400000000, pl: Payload{Kind: config.DebridTorBox, Provider: "tb", TorrentID: "99", InfoHash: testHash,
		Magnet: bareMagnet(testHash), Key: "k", ReleaseID: "ep2", Release: "Show.S01", Target: &core.ReleaseTarget{Season: 1, Episode: 2},
		Path: "Show.S01/Show.S01E02.mkv", FileID: "1", Size: 1400000000}}
	ask := core.WithIndexerPurpose(context.Background(), core.IndexerPurposeConsole)
	got, _, err := file.link(ask, true, 0)
	lines := log.snapshot()
	want := []string{"GET /torrents/requestdl", "POST /torrents/createtorrent", "GET /torrents/mylist", "GET /torrents/requestdl"}
	if !slices.Equal(lines, want) {
		t.Fatalf("requests\n%q\nwant\n%q", lines, want)
	}
	if err != nil || got.TorrentID != "77" || f.created != 1 {
		t.Fatalf("refresh: %v, torrent %q, created %d, requests %q", err, got.TorrentID, f.created, lines)
	}
	if baseClaimCheck != nil {
		baseClaimCheck(t, svc, 1)
	}
}
