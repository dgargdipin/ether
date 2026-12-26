package match

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

type privateIndex []core.Release

func (privateIndex) Name() string { return "index" }
func (i privateIndex) Search(context.Context, core.SearchRequest) ([]core.Release, error) {
	return slices.Clone(i), nil
}
func (privateIndex) FetchNZB(context.Context, core.Release) ([]byte, error) { panic("unexpected grab") }

type hintCounter struct{ calls atomic.Int32 }

func (*hintCounter) Enabled() bool           { return true }
func (*hintCounter) SearchReady(string) bool { return true }
func (h *hintCounter) CacheHints(context.Context, []debrid.CacheHintCandidate, func(map[string][]string)) {
	h.calls.Add(1)
}
func (h *hintCounter) SearchCacheHints(context.Context, string, []debrid.CacheHintCandidate, func(map[string][]string)) {
	h.calls.Add(1)
}

type readInventory struct{ held bool }

func (i readInventory) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet {
		panic("provider mutation")
	}
	var body string
	h := make(http.Header)
	switch r.URL.Path {
	case "/user":
		body = `{"username":"owner","type":"premium"}`
	case "/torrents":
		body = "[]"
		h.Set("X-Total-Count", "0")
		if i.held {
			body = fmt.Sprintf(`[{"id":"b","hash":%q,"status":"downloaded"}]`, fixtureHash)
			h.Set("X-Total-Count", "1")
		}
	case "/torrents/info/b":
		body = fmt.Sprintf(`{"id":"b","hash":%q,"status":"downloaded","files":[{"id":1,"path":"/The.Signal.1999.mkv","bytes":1073741824,"selected":1}],"links":["unused"]}`, fixtureHash)
	default:
		panic(r.URL.Path)
	}
	return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestPrivateSearchAndPass(t *testing.T) {
	for _, mode := range []string{"private", "absent", "twin", "legacy twin", "dead", "old tracker", "mixed", "fallback", "hashless", "public", "entry failure", "late death", "late private"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			v := must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db}))
			st := keep.NewStore(db, nil)
			title := &core.Title{Key: core.MovieKey(603), Type: core.TypeMovie, IDs: core.IDs{TMDB: 603}, Title: "The Signal", Year: 1999}
			k := must(st.Add(ctx, keep.Keep{TitleKey: title.Key, Profile: "1080p"}, keep.Reason{Reason: "owner"}))
			j := must(st.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
			pub := core.Release{ID: "public", IndexerID: "idx", InfoHash: fixtureHash, Protocol: core.ProtocolTorrent, Name: "The.Signal.1999.1080p.BluRay.x264-GRP", Size: 1 << 30}
			priv := pub
			priv.ID, priv.Private = "private", true
			priv.MagnetURL = "magnet:?xt=urn:btih:" + fixtureHash + "&tr=hidden"
			key := vault.TorrentKey(fixtureHash)
			index := privateIndex{pub}
			switch mode {
			case "private", "absent":
				index = privateIndex{priv}
			case "twin", "legacy twin", "dead", "old tracker":
				path := "The.Signal.1999.mkv"
				if mode == "dead" || mode == "old tracker" {
					path = "other.mkv"
				}
				stored := priv
				if mode == "twin" {
					// Play writes a private record with a bare hash.
					stored.SetTorrentSource("", nil)
				}
				must(v.Put(ctx, vault.TorrentRecord(stored, []vault.TorrentFile{{Path: path, Size: 1 << 30}}, nil)))
				if mode == "dead" {
					check(t, v.MarkHealth(ctx, key, vault.HealthDead))
				}
			case "mixed":
				index = append(index, priv)
			case "fallback":
				index[0].Fallbacks = []core.Release{priv}
			case "hashless":
				index[0].InfoHash = ""
				index[0].NZBURL = "unused"
			}
			core.ForgetPrivateHashes()
			defer core.ForgetPrivateHashes()
			cfg := config.Defaults(t.TempDir())
			cfg.Debrid.Providers = []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, Enabled: true, APIKey: "fixture"}}
			svc := debrid.NewService(cfg.Debrid, debrid.Options{DB: db, ProviderOptions: debrid.ProviderOptions{BaseURL: "https://fixture.invalid", HTTPClient: &http.Client{Transport: readInventory{mode != "absent"}}}})
			hints := new(hintCounter)
			svc.SetCacheHinter(hints)
			defer func() {
				svc.Close()
				if hints.calls.Load() != 0 {
					t.Error("unexpected cache hint")
				}
			}()
			if !svc.Enabled() {
				t.Fatal("disabled provider")
			}
			res := resolver.New(debrid.NewIndexer(index, svc), nil, db, cfg, resolver.Options{Vault: v})
			defer res.Close()
			s := Sources{RemovalStarted: svc.KeepAdoptionRemovalStarted, Store: st, Vault: v, Title: func(context.Context, core.RatingKey) (*core.Title, error) { return title, nil }, Search: res.SearchForKeep, Inventories: svc.KeepInventories}
			j = leaseJob(t, s, j)
			rows, err := s.Search(ctx, title, k.Profile)
			check(t, err)
			if (len(rows) == 0) != (mode == "hashless") {
				t.Errorf("ranked %d releases", len(rows))
			}
			private := mode != "public" && mode != "hashless" && !strings.HasPrefix(mode, "late") && mode != "entry failure"
			if core.PrivateHashSeen(fixtureHash) != private {
				t.Errorf("private hash after search = %v", !private)
			}
			if mode == "entry failure" {
				s.Vault = flakyVault{Store: v, fail: "Entry"}
				first := s.NewPass().Run(ctx, j)
				if first.Release != nil {
					first.Release()
				}
				if first.Verdict != runner.Retry || !errors.Is(first.Err, errBusy) || first.Publish != nil {
					t.Errorf("entry failure: %+v", first)
				}
				s.Vault = v
			}
			step := s.NewPass()
			r := step.Run(ctx, j)
			if r.Release != nil {
				defer r.Release()
			}
			if mode == "absent" || mode == "dead" || mode == "hashless" {
				if r.Verdict != runner.AwaitingAdd || r.Publish != nil || must(st.Bindings(ctx, k.ID))[0].HoldID != 0 {
					t.Errorf("unexpected match %+v", r)
				}
				if mode == "dead" && must(v.Entry(ctx, key)).Health != vault.HealthDead {
					t.Error("revived dead copy")
				}
				return
			}
			if r.Verdict != runner.Matched {
				t.Fatal(r)
			}
			if mode == "late death" || mode == "late private" {
				if mode == "late death" {
					check(t, v.MarkHealth(ctx, key, vault.HealthDead))
				} else {
					core.NotePrivateHashes(ctx, []string{fixtureHash})
				}
				if err := r.Publish(ctx, st, j); !errors.Is(err, keep.ErrStale) {
					t.Errorf("stale publish %v", err)
				}
				cached := step.Run(ctx, j)
				if cached.Release != nil {
					defer cached.Release()
				}
				if cached.Publish != nil {
					t.Error("stale cache hit")
				}
				if mode == "late death" {
					return
				}
				private = true
				r = s.NewPass().Run(ctx, j)
				if r.Release != nil {
					defer r.Release()
				}
				if r.Verdict != runner.Matched {
					t.Fatal(r)
				}
			}
			check(t, r.Publish(ctx, st, j))
			binding := must(st.Bindings(ctx, k.ID))[0]
			if binding.HoldID == 0 || binding.FilePath != "The.Signal.1999.mkv" || must(st.Hold(ctx, binding.HoldID)).VaultKey != string(key) {
				t.Fatal(binding)
			}
			entry := must(v.Entry(core.WithExplicitPlay(ctx), key))
			rec := must(v.Get(core.WithExplicitPlay(ctx), key))
			// A record that already covers the file is Play's own and is
			// bound as it is; Keep copies tracker data into no record.
			if entry.Private != private || core.HasTorrentTrackers(rec.Torrent.Magnet) != (mode == "legacy twin") || len(rec.Torrent.Info) != 0 {
				t.Error("wrong privacy or tracker data")
			}
		})
	}
}

func TestPrivateDeathBeforeWrite(t *testing.T) {
	s, _ := fixture(t)
	ctx := t.Context()
	req := vault.TorrentRecord(pack, []vault.TorrentFile{{Path: member, Size: 1 << 30}}, nil)
	key := must(s.Vault.Put(ctx, req))
	check(t, s.Vault.MarkHealth(ctx, key, vault.HealthDead))
	if _, err := s.Vault.Put(core.WithKeptBackground(ctx), req); err == nil || must(s.Vault.Entry(ctx, key)).Health != vault.HealthDead {
		t.Fatal("Keep revived a dead record")
	}
	must(s.Vault.Put(core.WithExplicitPlay(ctx), req))
	if must(s.Vault.Entry(ctx, key)).Health == vault.HealthDead {
		t.Fatal("Play could not restore its record")
	}
}
