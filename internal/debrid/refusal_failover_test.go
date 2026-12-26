package debrid

import (
	"context"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// refusingRD is a Real-Debrid API that refuses addMagnet with
// infringing_file (35) for the listed hashes and serves every other torrent
// as cached.
type refusingRD struct {
	mu       sync.Mutex
	refuse   map[string]bool
	adds     map[string]int
	selected map[string]bool
}

func newRefusingRD(t *testing.T, refuse ...string) (*refusingRD, *realDebrid) {
	f := &refusingRD{refuse: map[string]bool{}, adds: map[string]int{}, selected: map[string]bool{}}
	for _, h := range refuse {
		f.refuse[h] = true
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /torrents/addMagnet", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		m := r.PostForm.Get("magnet")
		hash, _, _ := strings.Cut(strings.ToLower(m[strings.Index(m, "btih:")+5:]), "&")
		f.mu.Lock()
		f.adds[hash]++
		refused := f.refuse[hash]
		f.mu.Unlock()
		if refused {
			w.WriteHeader(451)
			fmt.Fprint(w, `{"error":"infringing_file","error_code":35}`)
			return
		}
		w.WriteHeader(201)
		fmt.Fprintf(w, `{"id":"T%s","uri":"x"}`, hash)
	})
	mux.HandleFunc("GET /torrents", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `[]`) })
	mux.HandleFunc("GET /torrents/info/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		f.mu.Lock()
		sel := f.selected[id]
		f.mu.Unlock()
		if !sel {
			fmt.Fprintf(w, `{"id":%q,"status":"waiting_files_selection","files":[{"id":1,"path":"/Movie.2024.1080p.mkv","bytes":4000000000,"selected":0}],"links":[]}`, id)
			return
		}
		fmt.Fprintf(w, `{"id":%q,"status":"downloaded","files":[{"id":1,"path":"/Movie.2024.1080p.mkv","bytes":4000000000,"selected":1}],"links":["https://rd.example/d/%s"]}`, id, id)
	})
	mux.HandleFunc("POST /torrents/selectFiles/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.selected[r.PathValue("id")] = true
		f.mu.Unlock()
		w.WriteHeader(204)
	})
	mux.HandleFunc("DELETE /torrents/delete/{id}", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("POST /unrestrict/link", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"download":"https://cdn.example/Movie.mkv","filesize":4000000000}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return f, newRealDebrid(testKey, fastOpts(srv.URL))
}

func (f *refusingRD) addCount(hash string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.adds[hash]
}

func hashN(n int) string { return strings.Repeat(fmt.Sprintf("%02x", n), 20) }

// refusalService wires Real-Debrid first and, when tb is set, a TorBox
// account second.
func refusalService(t *testing.T, rd *realDebrid, tb *fakeProvider, cachedOnly bool, now *time.Time) *Service {
	cfg := config.Debrid{CachedOnly: cachedOnly, RemoveUncached: true, Providers: []config.DebridProvider{
		{ID: "rd", Name: "Real-Debrid", Kind: "realdebrid", APIKey: testKey, Priority: 0, Enabled: true}}}
	if tb != nil {
		cfg.Providers = append(cfg.Providers, config.DebridProvider{ID: "tb", Name: "TorBox", Kind: "torbox", APIKey: "k", Priority: 1, Enabled: true})
	}
	return NewService(cfg, Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return *now },
		NewProvider: func(c config.DebridProvider, _ ProviderOptions) (Provider, error) {
			if c.ID == "tb" {
				return tb, nil
			}
			return rd, nil
		}})
}

// Real-Debrid refusing a torrent (infringing_file) hands the same release
// to the next debrid account in the owner's order, remembers the refusal so
// the next Play does not ask Real-Debrid again, and opens a release whose
// name Real-Debrid filters on the other account without asking it at all.
func TestRealDebridRefusalFailsOverToNextAccount(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h1, h2 := hashN(1), hashN(2)
	f, rd := newRefusingRD(t, h1)
	tb := newFakeProvider("torbox", newMediaServer(t, 1<<10), movieFiles(1<<30))
	tb.cached[h1], tb.cached[h2] = true, true
	svc := refusalService(t, rd, tb, true, &now)

	rel := core.Release{ID: "r1", Name: "Movie.2024.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: h1}
	b, err := svc.Acquire(t.Context(), rel)
	if err != nil {
		t.Fatalf("refused on Real-Debrid but not served by TorBox: %v", err)
	}
	if p, _ := DecodePayload(b); p.Provider != "tb" {
		t.Fatalf("served by %q", p.Provider)
	}
	if f.addCount(h1) != 1 {
		t.Fatalf("Real-Debrid adds %d", f.addCount(h1))
	}

	// Another release of the same torrent (no stored payload) skips the
	// account that refused it.
	now = now.Add(time.Minute)
	rel2 := rel
	rel2.ID = "r2"
	if _, err := svc.Acquire(t.Context(), rel2); err != nil {
		t.Fatal(err)
	}
	if f.addCount(h1) != 1 {
		t.Fatalf("refused torrent asked again: %d adds", f.addCount(h1))
	}

	if st := svc.Stats()[0]; st.State != "ok" || st.Failures != 0 || st.Blocked != 1 {
		t.Fatalf("Real-Debrid stats %+v", st)
	}
}

// A refusal while the account waits records no verdict for that release:
// a locked account refuses every add. The release that started the wait is
// marked; a Play sent during the first wait and refused is not; another
// add during the wait is not sent and fails over at once.
func TestRealDebridRefusalDuringWaitRecordsNoVerdict(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h1, h2, h3 := hashN(11), hashN(12), hashN(13)
	f, rd := newRefusingRD(t, h1, h2)
	tb := newFakeProvider("torbox", newMediaServer(t, 1<<10), movieFiles(1<<30))
	tb.cached[h1], tb.cached[h2], tb.cached[h3] = true, true, true
	svc := refusalService(t, rd, tb, true, &now)
	rd.pace.configureRDAdds(time.Millisecond, nil)
	newRDTestClock(rd.pace)

	play := func(ctx context.Context, id, hash string) {
		t.Helper()
		rel := core.Release{ID: id, Name: "Movie.2024.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: hash}
		b, err := svc.Acquire(ctx, rel)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if p, _ := DecodePayload(b); p.Provider != "tb" {
			t.Fatalf("%s served by %q", id, p.Provider)
		}
	}

	play(t.Context(), "first", h1)
	play(core.WithExplicitPlay(t.Context()), "second", h2)
	play(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole), "held", h3)
	if f.addCount(h1) != 1 || f.addCount(h2) != 1 || f.addCount(h3) != 0 {
		t.Fatalf("Real-Debrid adds h1=%d h2=%d h3=%d", f.addCount(h1), f.addCount(h2), f.addCount(h3))
	}
	if got := rd.pace.answer(t.Context(), answerKey{hash: h1}, time.Now()); got.verdict != answerBlockedHash {
		t.Fatalf("first refusal verdict = %q", got.verdict)
	}
	if got := rd.pace.answer(t.Context(), answerKey{hash: h2}, time.Now()); got.verdict != "" {
		t.Fatalf("refusal during the wait recorded verdict %q", got.verdict)
	}
	if st := svc.Stats()[0]; st.Blocked != 1 || st.Failures != 0 {
		t.Fatalf("Real-Debrid stats %+v", st)
	}
}

// A release refused again and again while the account waits (a Play during
// the first wait) is asked each time, but that says nothing new about the
// account: the wait is not extended and other releases add once it ends.
func TestRealDebridRepeatedAddDeclineDoesNotExtendHold(t *testing.T) {
	for _, base32Magnet := range []bool{false, true} {
		t.Run(fmt.Sprint("base32=", base32Magnet), func(t *testing.T) {
			now := time.Unix(1_800_000_000, 0)
			h1, h2, h3 := hashN(21), hashN(22), hashN(23)
			var magnet, asked string // the second release's magnet and the hash Real-Debrid sees
			if base32Magnet {
				raw, _ := hex.DecodeString(h2)
				asked = strings.ToLower(base32.StdEncoding.EncodeToString(raw))
				magnet = "magnet:?xt=urn:btih:" + strings.ToUpper(asked)
			} else {
				asked = h2
			}
			f, rd := newRefusingRD(t, h1, asked)
			tb := newFakeProvider("torbox", newMediaServer(t, 1<<10), movieFiles(1<<30))
			tb.cached[h1], tb.cached[h2], tb.cached[h3] = true, true, true
			svc := refusalService(t, rd, tb, true, &now)
			rd.pace.configureRDAdds(time.Millisecond, nil)
			clock := newRDTestClock(rd.pace)
			start := clock.now()
			viewer := core.WithExplicitPlay(t.Context())

			play := func(ctx context.Context, id, hash, magnet, want string) {
				t.Helper()
				rel := core.Release{ID: id, Name: "Movie.2024.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: hash, MagnetURL: magnet}
				b, err := svc.Acquire(ctx, rel)
				if err != nil {
					t.Fatalf("%s: %v", id, err)
				}
				if p, _ := DecodePayload(b); p.Provider != want {
					t.Fatalf("%s served by %q, want %q", id, p.Provider, want)
				}
			}

			play(t.Context(), "first", h1, "", "tb")
			play(viewer, "second", h2, magnet, "tb")
			// Clear the fallback account's copy so the next play asks Real-Debrid again.
			if err := tb.Remove(t.Context(), tb.torrents[h2]); err != nil {
				t.Fatal(err)
			}
			play(viewer, "second-again", h2, magnet, "tb")
			clock.set(start.Add(2 * time.Minute))
			play(t.Context(), "other", h3, "", "rd")
			if f.addCount(asked) != 2 || f.addCount(h3) != 1 {
				t.Fatalf("Real-Debrid adds h2=%d h3=%d", f.addCount(asked), f.addCount(h3))
			}
		})
	}
}

// With cached-only off, a torrent Real-Debrid refused is not reported as
// sent to download, and it is never queued on Real-Debrid again: the
// download goes to an account that accepted it.
func TestRefusedTorrentIsNotQueuedForDownload(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h1 := hashN(1)
	f, rd := newRefusingRD(t, h1)
	rel := core.Release{ID: "r1", Name: "Movie.2024.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: h1}

	solo := refusalService(t, rd, nil, false, &now)
	if _, err := solo.Acquire(t.Context(), rel); !errors.Is(err, core.ErrNotCached) || errors.Is(err, core.ErrDownloadQueued) {
		t.Fatalf("refused torrent reported as %v", err)
	}
	for i := range 2 {
		if _, err := solo.QueueDownload(t.Context(), rel); !errors.Is(err, core.ErrDownloadRefused) || errors.Is(err, core.ErrDownloadQueued) {
			t.Fatalf("queue %d: %v", i, err)
		}
	}
	if f.addCount(h1) != 1 {
		t.Fatalf("refused torrent queued on Real-Debrid: %d adds", f.addCount(h1))
	}

	f2, rd2 := newRefusingRD(t, h1)
	tb := newFakeProvider("torbox", newMediaServer(t, 1<<10), movieFiles(1<<30))
	svc := refusalService(t, rd2, tb, false, &now)
	if _, err := svc.Acquire(t.Context(), rel); !errors.Is(err, core.ErrNotCached) || errors.Is(err, core.ErrDownloadQueued) {
		t.Fatalf("check: %v", err)
	}
	for i := range 2 {
		if _, err := svc.QueueDownload(t.Context(), rel); !errors.Is(err, core.ErrDownloadQueued) {
			t.Fatalf("play %d: %v", i, err)
		}
	}
	if f2.addCount(h1) != 1 || tb.adds != 1 || tb.callCount("acquire") < 2 {
		t.Fatalf("Real-Debrid adds %d, TorBox adds %d, acquires %d", f2.addCount(h1), tb.adds, tb.callCount("acquire"))
	}
}
