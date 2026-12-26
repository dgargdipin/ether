package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

var lifecycleKinds = []string{"realdebrid", "alldebrid", "torbox", "debridlink", "offcloud", "premiumize", "torrin", "debridge", "plugin"}

// An account can acknowledge an add before it appears in a hash search.
// Count only provisioning calls, not availability, status or link requests.
type lifecycleAccount struct {
	t             *testing.T
	kind          string
	url           string
	clock         *testClock
	state         atomic.Value
	listed        atomic.Bool
	cached        atomic.Bool // the cache checks report the hash cached
	adds, removes atomic.Int32
	requests      atomic.Int32           // every provider request
	downloading   atomic.Int32           // AllDebrid: other magnets the listing shows downloading
	hash          atomic.Value           // the release's info hash; testHash when unset
	hold          atomic.Pointer[func()] // when set, runs at the start of every provider request (and a plugin's Find and Acquire)
	unsupported   atomic.Bool            // the plugin's Find answers ErrUnsupported
	// onItem, when set, runs with the request's context before an answer
	// to a read of item 77 by its id, outside any lock; onDelete likewise
	// before the answer to a delete (counted already).
	onItem, onDelete atomic.Value // func(context.Context)
	// deleteStatus, when set, is the HTTP status every delete answers.
	deleteStatus atomic.Int32
	// itemHash, when set, is the hash a read of item 77 by its id reports
	// ("-" for none).
	itemHash atomic.Value // string
}

func (f *lifecycleAccount) held() {
	if h := f.hold.Load(); h != nil {
		(*h)()
	}
}

func (f *lifecycleAccount) cur() string {
	if h, ok := f.hash.Load().(string); ok && h != "" {
		return h
	}
	return testHash
}

func newLifecycle(t *testing.T, kind, state string) *lifecycleAccount {
	t.Helper()
	f := &lifecycleAccount{t: t, kind: kind, clock: newClock()}
	f.state.Store(state)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func (f *lifecycleAccount) service(db *sql.DB, node clusterbus.Node) *Service {
	return f.serviceAs(db, node, "account")
}

// serviceAs configures the account under each of ids, in that order of
// priority: one account's credentials under several provider ids. An id
// starting "elsewhere" is another account (other credentials); "off:id"
// configures id disabled.
func (f *lifecycleAccount) serviceAs(db *sql.DB, node clusterbus.Node, ids ...string) *Service {
	opts := fastOpts(f.url)
	opts.Now = f.clock.now
	opts.ReadyPolls = 1
	cfg := config.Debrid{RemoveUncached: f.state.Load() == "cleanup"}
	for _, id := range ids {
		key, on := testKey, true
		if strings.HasPrefix(id, "elsewhere") {
			key = testKey + "-elsewhere"
		}
		if rest, ok := strings.CutPrefix(id, "off:"); ok {
			id, on = rest, false
		}
		cfg.Providers = append(cfg.Providers, config.DebridProvider{ID: id, Kind: f.kind, Enabled: on, APIKey: key})
	}
	if f.kind == "debridge" {
		cfg.Providers[0].BaseURL = f.url
	}
	if f.kind == "plugin" {
		cfg.Providers = nil
	}
	s := NewService(cfg, Options{DB: db, UncachedTTL: time.Second, Now: f.clock.now, ProviderOptions: opts, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), InstallID: claimTestInstall})
	if f.kind == "plugin" {
		s.RegisterPluginProvider("fixture", "fixture", &lifecyclePlugin{f: f})
	}
	if node != nil {
		s.SetCluster(node)
	}
	f.t.Cleanup(func() { s.SetCluster(nil); s.Close() })
	return s
}

func (f *lifecycleAccount) run(ctx context.Context, s *Service) error {
	ctx = bindTicket(ctx, s, f.cur())
	_, err := s.acquireOn(ctx, s.active()[0], Payload{InfoHash: f.cur(), Magnet: bareMagnet(f.cur()), Private: f.state.Load() == "private"}, acquireReq(false).Choose, f.state.Load() != "cleanup", false)
	return err
}

func (f *lifecycleAccount) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.held()
	f.requests.Add(1)
	state := f.state.Load().(string)
	ready := state == "ready" || state == "blockfile" // blockfile: the add is served, the file link refused
	q := r.URL.Query()
	path := r.URL.Path
	send := func(v string, args ...any) { fmt.Fprintf(w, v, args...) }
	class := endpointClass(apiRequest{method: r.Method, path: path, query: q})
	if class == "add" || path == "/v1/streams" {
		f.adds.Add(1)
		switch state {
		case "reject":
			w.WriteHeader(401)
			if f.kind == "debridge" {
				send(`{"error":"unauthenticated"}`)
				return
			}
			send(`{"success":false,"error":"NOAUTH","status":"error","message":"Not logged in."}`)
			return
		case "server-error":
			w.WriteHeader(503)
			send(`{"success":false,"error":"NOT_CACHED"}`)
			return
		case "503":
			w.Header().Set("Retry-After", "1")
			http.Error(w, "unknown", http.StatusServiceUnavailable)
			return
		case "refuse":
			f.refuse(w)
			return
		case "broken":
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		case "no-upstream", "quota":
			// Debridge's two account answers.
			w.WriteHeader(http.StatusBadRequest)
			if state == "no-upstream" {
				send(`{"error":"no_upstream_configured"}`)
			} else {
				send(`{"error":"quota_exceeded"}`)
			}
			return
		case "job-not-complete", "conflict-not-cached":
			// Torrin's two 409 answers to a job submit.
			w.WriteHeader(http.StatusConflict)
			if state == "job-not-complete" {
				send(`{"error":"job not complete"}`)
			} else {
				send(`{"error":"not cached"}`)
			}
			return
		case "private-unsupported", "private-paid":
			// Torrin's two answers about a private torrent.
			if state == "private-unsupported" {
				w.WriteHeader(http.StatusBadRequest)
				send(`{"error":"private torrents aren't supported yet"}`)
			} else {
				w.WriteHeader(http.StatusForbidden)
				send(`{"error":"seeding private trackers requires a paid plan"}`)
			}
			return
		}
	}
	if class == "delete" {
		f.removes.Add(1)
		if code := f.deleteStatus.Load(); code != 0 {
			w.WriteHeader(int(code))
			send(`{"success":false,"error":"INTERNAL"}`)
			return
		}
		if hook, _ := f.onDelete.Load().(func(context.Context)); hook != nil {
			// The server sees the client go away only once the body is read.
			_, _ = io.Copy(io.Discard, r.Body)
			hook(r.Context())
		}
		switch f.kind {
		case "realdebrid":
			w.WriteHeader(http.StatusNoContent)
		case "torrin":
			send(`{"status":"deleted"}`)
		case "alldebrid":
			send(`{"status":"success","data":{"message":"Magnet was successfully deleted"}}`)
		default:
			send(`{"status":"success","success":true,"data":{},"value":{}}`)
		}
		return
	}
	if hook, _ := f.onItem.Load().(func(context.Context)); hook != nil && class == "info" &&
		(path == "/torrents/info/77" || path == "/api/jobs/77" || q.Get("id") == "77") {
		hook(r.Context())
	}
	h := f.cur()
	if v, _ := f.itemHash.Load().(string); v != "" {
		h = strings.TrimPrefix(v, "-")
	}
	if class == "info" && state == "throttle" {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(429)
		return
	}
	if class == "info" && state == "failure" {
		http.Error(w, "unknown", http.StatusBadGateway)
		return
	}
	switch path {
	case "/torrents/addMagnet", "/torrents/addTorrent":
		w.WriteHeader(201)
		send(`{"id":"77"}`)
	case "/torrents":
		if f.listed.Load() {
			send(`[{"id":"77","hash":"%s","status":"downloaded"}]`, f.cur())
		} else {
			send("[]")
		}
	case "/torrents/info/88": // a remembered torrent that is gone from the account
		http.NotFound(w, r)
	case "/torrents/info/77":
		if state == "invisible" {
			http.NotFound(w, r)
			return
		}
		status := "downloading"
		if ready {
			status = "downloaded"
		} else if state == "terminal" {
			status = "dead"
		}
		send(`{"id":"77","hash":"%s","status":"%s","files":[{"id":1,"path":"/Film.mkv","bytes":2000000000,"selected":1}],"links":["https://rd.example/film"]}`, h, status)
	case "/unrestrict/link":
		if state == "blockfile" {
			w.WriteHeader(http.StatusUnavailableForLegalReasons)
			send(`{"error":"infringing_file","error_code":35}`)
			return
		}
		send(`{"download":"https://cdn.example/film","filesize":2000000000}`)
	case "/v4/magnet/upload":
		send(`{"status":"success","data":{"magnets":[{"id":77,"hash":%q,"ready":false}]}}`, f.cur())
	case "/v4.1/magnet/status":
		code := 1
		if ready {
			code = 4
		} else if state == "terminal" {
			code = 11
		}
		if q.Get("id") == "" && f.downloading.Load() > 0 {
			var ms []string
			for i := range f.downloading.Load() {
				ms = append(ms, fmt.Sprintf(`{"id":%d,"hash":"%040x","statusCode":1}`, 1000+i, 1000+i))
			}
			send(`{"status":"success","data":{"magnets":[%s]}}`, strings.Join(ms, ","))
			return
		}
		if q.Get("id") == "" && !f.listed.Load() || state == "invisible" {
			send(`{"status":"success","data":{"magnets":[]}}`)
			return
		}
		send(`{"status":"success","data":{"magnets":[{"id":77,"hash":"%s","statusCode":%d}]}}`, h, code)
	case "/v4/magnet/files":
		send(`{"status":"success","data":{"magnets":[{"id":"77","files":[{"n":"Film.mkv","s":2000000000,"l":"https://alldebrid.com/f/film"}]}]}}`)
	case "/v4/link/unlock":
		if state == "blockfile" {
			send(`{"status":"error","error":{"code":"LINK_INFRINGING_FILE","message":"blocked"}}`)
			return
		}
		send(`{"status":"success","data":{"link":"https://cdn.example/film","filesize":2000000000}}`)
	case "/torrents/createtorrent":
		w.Header().Set("Date", f.clock.now().UTC().Format(http.TimeFormat))
		tbOK(w, `{"torrent_id":77}`)
	case "/torrents/mylist":
		if q.Get("id") == "" {
			if f.listed.Load() {
				tbOK(w, fmt.Sprintf(`[{"id":77,"hash":"%s","download_present":true}]`, f.cur()))
			} else {
				tbOK(w, "[]")
			}
			return
		}
		if state == "invisible" {
			tbOK(w, "[]")
			return
		}
		status := "downloading"
		if state == "terminal" {
			status = "removed"
		}
		tbOK(w, fmt.Sprintf(`{"id":77,"hash":"%s","created_at":"%s","download_state":"%s","download_present":%t,"files":[{"id":1,"name":"Film.mkv","size":2000000000}]}`, h, f.clock.now().UTC().Format(time.RFC3339), status, ready))
	case "/torrents/checkcached":
		if f.cached.Load() {
			tbOK(w, fmt.Sprintf(`{"%s":{"name":"Film","size":2000000000,"hash":"%s"}}`, f.cur(), f.cur()))
			return
		}
		tbOK(w, "{}")
	case "/torrents/requestdl":
		tbOK(w, `"https://cdn.example/film"`)
	case "/seedbox/add":
		send(`{"success":true,"value":{"id":"77"}}`)
	case "/seedbox/list":
		if q.Get("ids") == "" && !f.listed.Load() || state == "invisible" {
			send(`{"success":true,"value":[]}`)
			return
		}
		pct := 10
		if ready || state == "terminal" {
			pct = 100
		}
		send(`{"success":true,"value":[{"id":"77","hashString":"%s","downloadPercent":%d,"isZip":%t,"files":[{"id":"1","name":"Film.mkv","size":2000000000,"downloadPercent":%d,"downloadUrl":"https://cdn.example/film"}]}]}`, f.cur(), pct, state == "terminal", pct)
	case "/cloud":
		send(`{"requestId":"77"}`)
	case "/cloud/status":
		status := "downloading"
		if ready {
			status = "downloaded"
		} else if state == "terminal" {
			status = "error"
		}
		if state == "invisible" {
			send("{}")
			return
		}
		send(`{"status":"%s"}`, status)
	case "/cloud/history":
		if f.listed.Load() {
			send(`[{"requestId":"77","status":"downloaded","originalLink":"%s"}]`, bareMagnet(f.cur()))
		} else {
			send("[]")
		}
	case "/cloud/explore/77":
		send(`[{"id":"1","path":"Film.mkv","size":2000000000,"url":"https://cdn.example/film"}]`)
	case "/cache/info":
		send(`[{"cached":true}]`)
	case "/cache/check":
		send(`{"status":"success","response":[%t]}`, ready || f.cached.Load())
	case "/transfer/create":
		if state == "terminal" {
			send(`{"status":"error","message":"not cached"}`)
			return
		}
		if state == "invisible" {
			send(`{"status":"success"}`)
			return
		}
		send(`{"status":"success","id":"77"}`)
	case "/transfer/directdl":
		send(`{"status":"success","content":[{"path":"Film.mkv","size":2000000000,"link":"https://cdn.example/film"}]}`)
	case "/api/availability":
		send(`{"%s":{"available":true}}`, f.cur())
	case "/api/jobs", "/api/jobs/77":
		if class == "list" {
			if f.listed.Load() {
				send(`[{"id":"77","info_hash":"%s","status":"complete"}]`, f.cur())
			} else {
				send("[]")
			}
			return
		}
		if r.Method == "POST" {
			w.WriteHeader(202)
		} else if state == "invisible" {
			http.NotFound(w, r)
			return
		}
		if ready {
			send(`{"id":"77","status":"complete","stream_urls":[{"file_name":"Film.mkv","size":2000000000,"signed_url":"https://cdn.example/film"}]}`)
			return
		}
		status := "queued"
		if state == "terminal" {
			status = "evicted"
		} else if state == "failed" {
			status = "failed"
		} else if state == "invisible" || state == "failure" {
			status = "complete"
		}
		send(`{"id":"77","info_hash":"%s","status":"%s"}`, h, status)
	case "/v1/streams":
		if ready {
			send(`{"files":[{"path":"Film.mkv","size":2000000000,"link":"https://cdn.example/film"}],"ttl_seconds":3600}`)
			return
		}
		if state == "invisible" {
			send(`{"files":[]}`)
			return
		}
		reason := "verify_timeout"
		if state == "terminal" {
			reason = "not_cached_slate"
		}
		send(`{"transient":true,"transient_reason":"%s"}`, reason)
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, path)
		http.NotFound(w, r)
	}
}

type lifecyclePlugin struct {
	Provider
	f       *lifecycleAccount
	entered chan string
	gate    chan struct{}
}

func (p *lifecyclePlugin) CheckCached(_ context.Context, hashes []string) (map[string]bool, error) {
	if !p.f.cached.Load() {
		return nil, ErrUnsupported
	}
	out := map[string]bool{}
	for _, h := range hashes {
		out[h] = true
	}
	return out, nil
}

func (p *lifecyclePlugin) Find(context.Context, string) (string, error) {
	p.f.held()
	p.f.requests.Add(1)
	if p.f.unsupported.Load() {
		return "", ErrUnsupported
	}
	if p.f.listed.Load() {
		return "77", nil
	}
	return "", nil
}
func (p *lifecyclePlugin) Acquire(ctx context.Context, r AcquireRequest) (*Acquired, error) {
	p.f.held()
	p.f.requests.Add(1)
	if p.entered != nil {
		p.entered <- r.TorrentID
		<-p.gate
	}
	state := p.f.state.Load().(string)
	added := r.TorrentID == ""
	if added {
		p.f.adds.Add(1)
		claim := r.ClaimAdd(ctx)
		if state == "reject" {
			r.ClaimAnswered(ctx, claim, "", false, nil)
			return nil, core.ErrNotCached
		}
		if state == "503" || state == "broken" {
			r.ClaimAnswered(ctx, claim, "", false, ErrTransport)
			return nil, ErrTransport
		}
		if state == "refuse" {
			r.ClaimAnswered(ctx, claim, "", false, ErrAddRefused)
			return nil, ErrAddRefused // nothing was created
		}
		claim = r.ClaimAnswered(ctx, claim, "77", true, nil)
		if state == "cleanup" {
			r.RemoveAdded(ctx, claim, "77", func(context.Context, string) error { p.f.removes.Add(1); return nil })
			return nil, core.ErrNotCached
		}
	}
	switch state {
	case "refuse":
		return nil, ErrAddRefused
	case "pending":
		return nil, pending("77", core.ErrNotCached)
	case "terminal":
		return nil, ErrGone
	case "ready", "blockfile":
		return &Acquired{TorrentID: "77", Added: added, File: File{ID: "1", Path: "Film.mkv", Size: 2000000000}, direct: &DirectLink{URL: "https://cdn.example/film", Size: 2000000000}}, nil
	}
	return nil, ErrTransient
}

func lifecycleAnswer(s *Service) string {
	p := s.active()[0].api
	a := p.answer(context.Background(), answerKey{hash: testHash}, p.clock())
	if a.verdict == "" {
		return "-"
	}
	return a.verdict + "/" + a.torrentID
}

// Two successive foreground acquisitions against the same account.
// Captured on beta with this fixture. Each cell gives the answer after
// either call and the total number of provisioning calls after both.
type replayResult struct {
	answer string
	adds   int32
}

var replayStates = []string{"pending", "invisible", "terminal", "failure", "ready"}
var replayResults = map[string][]replayResult{
	"realdebrid": {{"pending/77", 1}, {"pending/77", 2}, {"cold/", 2}, {"pending/77", 1}, {"cached/77", 1}},
	"alldebrid":  {{"pending/77", 1}, {"-", 2}, {"-", 2}, {"-", 2}, {"cached/77", 1}},
	"torbox":     {{"pending/77", 1}, {"pending/77", 2}, {"pending/77", 1}, {"-", 2}, {"cached/77", 1}},
	"debridlink": {{"pending/77", 1}, {"pending/77", 2}, {"-", 2}, {"-", 2}, {"cached/77", 1}},
	"offcloud":   {{"pending/77", 1}, {"-", 2}, {"cold/", 2}, {"-", 2}, {"cached/77", 1}},
	"premiumize": {{"-", 2}, {"-", 2}, {"cold/", 2}, {"-", 2}, {"cached/", 0}},
	"torrin":     {{"-", 2}, {"-", 2}, {"-", 2}, {"-", 2}, {"-", 2}},
	"debridge":   {{"-", 2}, {"-", 2}, {"-", 2}, {"-", 2}, {"-", 2}},
	"plugin":     {{"pending/77", 1}, {"-", 2}, {"-", 2}, {"-", 2}, {"cached/77", 1}},
}

func TestPlayAdapterLifecycle(t *testing.T) {
	for _, kind := range lifecycleKinds {
		for i, state := range replayStates {
			t.Run(kind+"/"+state, func(t *testing.T) {
				f := newLifecycle(t, kind, state)
				s := f.service(nil, nil)
				play := core.WithExplicitPlay(t.Context())
				want := replayResults[kind][i]
				for attempt := 1; attempt <= 2; attempt++ {
					err := f.run(play, s)
					if (err == nil) != (state == "ready") || errors.Is(err, core.ErrPreparing) || lifecycleAnswer(s) != want.answer {
						t.Errorf("call %d: answer %q, want %q, error %v", attempt, lifecycleAnswer(s), want.answer, err)
					}
				}
				if got := f.adds.Load(); got != want.adds {
					t.Errorf("provisioning calls %d, want %d", got, want.adds)
				}
			})
		}
	}
}
