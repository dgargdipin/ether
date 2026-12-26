package debrid

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The sweep drives acquisitions through the service's own entry, for every
// combination of lane, where the item id comes from and what state the
// item is in, on each provider kind it covers. This file runs on the code
// before claims too: that is where the request sequences in
// testdata/claims_sweep.golden were recorded.

type sweepCase struct {
	kind string
	lane string // play, ask
	ids  string // none, supplied, remembered
	item string // absent (no id), present, gone (the provider says so)
}

func (c sweepCase) name() string { return c.kind + "/" + c.lane + "/" + c.ids + "/" + c.item }

func sweepCases() []sweepCase {
	var out []sweepCase
	for _, kind := range []string{config.DebridTorBox, config.DebridRealDebrid} {
		for _, ln := range []string{"play", "ask"} {
			out = append(out, sweepCase{kind, ln, "none", "absent"})
			for _, ids := range []string{"supplied", "remembered"} {
				for _, item := range []string{"present", "gone"} {
					out = append(out, sweepCase{kind, ln, ids, item})
				}
			}
		}
	}
	return out
}

// sweepKind is what the sweep needs of one provider kind's fake.
type sweepKind struct {
	handler  func(t *testing.T) http.Handler
	provider func(base string) Provider
	release  core.Release
	present  string // the id the fake's account holds
	// gone answers a look at id as the provider does for an item it no
	// longer has, and reports whether r was that look.
	gone func(w http.ResponseWriter, r *http.Request, id string) bool
}

var sweepKinds = map[string]sweepKind{
	config.DebridTorBox: {
		handler:  func(t *testing.T) http.Handler { return (&fakeTorBox{cached: true}).handler(t) },
		provider: func(b string) Provider { return newTorBox(testKey, fastOpts(b)) },
		release:  core.Release{ID: "ep2", Name: "Show.S01", Protocol: core.ProtocolTorrent, InfoHash: testHash, Target: &core.ReleaseTarget{Season: 1, Episode: 2}},
		present:  "77",
		gone: func(w http.ResponseWriter, r *http.Request, id string) bool {
			if r.URL.Path != "/torrents/mylist" || r.URL.Query().Get("id") != id {
				return false
			}
			fmt.Fprint(w, `{"success":true,"error":null,"detail":"ok","data":null}`)
			return true
		},
	},
	config.DebridRealDebrid: {
		handler:  func(t *testing.T) http.Handler { return (&fakeRD{cached: true}).handler(t) },
		provider: func(b string) Provider { return newRealDebrid(testKey, fastOpts(b)) },
		release:  core.Release{ID: "movie", Name: "Movie.2024", Protocol: core.ProtocolTorrent, InfoHash: testHash},
		present:  "T1",
		gone: func(w http.ResponseWriter, r *http.Request, id string) bool {
			if r.URL.Path != "/torrents/info/"+id {
				return false
			}
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"unknown_ressource","error_code":7}`)
			return true
		},
	},
}

// sweepEnv is one case's service, fake and request log.
type sweepEnv struct {
	svc *Service
	db  *sql.DB
	log requestLog
	mu  sync.Mutex
	// goneID is the id the fake answers as gone, once; goneUsed records
	// that it did.
	goneID   string
	goneUsed bool
}

func newSweepEnv(t *testing.T, c sweepCase, opts func(*Options)) *sweepEnv {
	t.Helper()
	k := sweepKinds[c.kind]
	env := &sweepEnv{db: store.OpenTest(t)}
	base := k.handler(t)
	srv := httptest.NewServer(env.log.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		gone := env.goneID != "" && !env.goneUsed
		env.mu.Unlock()
		if gone && k.gone(w, r, env.goneID) {
			env.mu.Lock()
			env.goneUsed = true
			env.mu.Unlock()
			return
		}
		base.ServeHTTP(w, r)
	})))
	t.Cleanup(srv.Close)
	p := k.provider(srv.URL)
	cfg := config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{{ID: "p", Kind: c.kind, APIKey: testKey, Enabled: true}}}
	o := Options{
		DB:              env.db,
		ProviderOptions: ProviderOptions{RealDebridAddSpacing: time.Millisecond},
		NewProvider:     func(config.DebridProvider, ProviderOptions) (Provider, error) { return p, nil },
	}
	if opts != nil {
		opts(&o)
	}
	env.svc = NewService(cfg, o)
	t.Cleanup(env.svc.Close)
	return env
}

// sweepResult is what one case did on the provider.
type sweepResult struct {
	Requests []string `json:"requests"`
	Torrent  string   `json:"torrent"`
	Err      string   `json:"err"`
}

func sweepLaneCtx(lane string) context.Context {
	if lane == "ask" {
		return core.WithIndexerPurpose(context.Background(), core.IndexerPurposeConsole)
	}
	return context.Background()
}

// runSweepCase seeds the case, calls before (the database's state), then
// runs the acquisition under test and returns its requests. The scripted
// gone answer, when the case has one, must have been used.
func runSweepCase(t *testing.T, c sweepCase, opts func(*Options), before func(env *sweepEnv)) (*sweepEnv, sweepResult) {
	t.Helper()
	k := sweepKinds[c.kind]
	env := newSweepEnv(t, c, opts)
	rel := k.release
	if c.ids == "remembered" {
		if _, err := env.svc.Acquire(context.Background(), rel); err != nil { // the account now holds the item
			t.Fatalf("seed: %v", err)
		}
		rel.ID += "-again" // no stored payload: the acquisition looks again, from what it remembers
	}
	if c.item == "gone" {
		env.goneID = k.present
		if c.ids == "supplied" {
			env.goneID = "GONE1"
		}
	}
	if before != nil {
		before(env)
	}
	env.log.mu.Lock()
	env.log.lines = nil // only the acquisition under test
	env.log.mu.Unlock()
	var out sweepResult
	var data []byte
	var p Payload
	var err error
	ctx, cancel := context.WithTimeout(sweepLaneCtx(c.lane), 30*time.Second) // a hang guard only
	defer cancel()
	switch c.ids {
	case "supplied":
		id := k.present
		if c.item == "gone" {
			id = "GONE1"
		}
		e := env.svc.active()[0]
		p, err = env.svc.acquireOn(ctx, e, Payload{TorrentID: id, InfoHash: testHash, Magnet: bareMagnet(testHash), Release: rel.Name, Target: rel.Target},
			func(files []File) (File, error) { return ChooseFile(files, rel.Target) }, false, false)
	default:
		data, err = env.svc.Acquire(ctx, rel)
		if err == nil {
			p, _ = DecodePayload(data)
		}
	}
	if ctx.Err() != nil {
		t.Errorf("%s: the acquisition ran until its hang guard ended it", c.name())
	}
	out.Torrent = p.TorrentID
	if err != nil {
		out.Err = err.Error()
	}
	env.mu.Lock()
	if env.goneID != "" && !env.goneUsed {
		t.Errorf("%s: the provider's gone answer for %s was never asked for", c.name(), env.goneID)
	}
	env.mu.Unlock()
	out.Requests = env.log.snapshot()
	return env, out
}
