package debrid

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// keepAdding are the provider kinds Keep may switch on; keepRefusedKinds
// the ones it cannot (no measured numbers).
var (
	keepAdding       = []string{"realdebrid", "alldebrid", "torbox", "offcloud"}
	keepRefusedKinds = []string{"debridlink", "premiumize", "torrin", "debridge", "plugin"}
)

// Without a database Keep cannot count Play's uncached TorBox adds, so it
// sends a cached add there.
func keepDownload(kind string) bool { return kind != "torbox" }

// An add without its authorizations, an explicit-Play context (its add
// would leave as Play's, outside the boundary) or a hash that is not a v1
// hash is refused before anything: no provider request, no allowance
// taken, nothing to refund, an unsent receipt.
func TestKeepReceiptEntryRefusals(t *testing.T) {
	for _, kind := range lifecycleKinds {
		for _, c := range []struct {
			name string
			ctx  func(context.Context) context.Context
			req  func(KeepAdd) KeepAdd
		}{
			{"no authorize", nil, func(r KeepAdd) KeepAdd { r.Authorize = nil; return r }},
			{"explicit play", core.WithExplicitPlay, nil},
			{"non-hex hash", nil, func(r KeepAdd) KeepAdd { r.Release.InfoHash = strings.Repeat("zz", 20); return r }},
			{"v2 hash", nil, func(r KeepAdd) KeepAdd { r.Release.InfoHash = strings.Repeat("ab", 32); return r }},
			{"short hash", nil, func(r KeepAdd) KeepAdd { r.Release.InfoHash = "abcd"; return r }},
			{"empty hash", nil, func(r KeepAdd) KeepAdd { r.Release.InfoHash = ""; return r }},
			{"no select authorization", nil, func(r KeepAdd) KeepAdd { r.AuthorizeSelect = nil; return r }},
		} {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				f := newLifecycle(t, kind, "ready")
				s := keepAll(f.service(store.OpenTest(t), nil))
				e := s.active()[0]
				ctx := t.Context()
				if c.ctx != nil {
					ctx = c.ctx(ctx)
				}
				req := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: keepDownload(kind)})
				if c.req != nil {
					req = c.req(req)
				}
				r, err := s.AcquireForKeep(ctx, e.config().ID, req)
				if c.name == "no select authorization" && kind != "realdebrid" {
					// Only Real-Debrid has a selection step.
					if err != nil && !errors.Is(err, core.ErrNotAvailable) {
						t.Fatalf("an add without a selection step needs no selection authorization: %v", err)
					}
					return
				}
				st, serr := s.readKeepState(t.Context(), e)
				if !errors.Is(err, ErrKeepInvalid) || f.requests.Load() != 0 || r.Sent || r.Outcome != KeepUnsent || serr != nil || len(st.Sends)+len(st.Uncached) != 0 {
					t.Fatalf("%s: %v, %d requests, receipt %+v, allowance %d/%d %v", c.name, err, f.requests.Load(), r, len(st.Sends), len(st.Uncached), serr)
				}
			})
		}
	}
}

// rdSelectAccount serves Real-Debrid item 77 waiting for its files to be
// selected, then downloaded with the files the selection named.
type rdSelectAccount struct {
	f        *lifecycleAccount
	listed   bool // the account list shows item 77 before any add
	files    []rdFile
	denyPack bool   // a selection of more than one file is refused (451)
	after    string // the item's status once selected (default downloaded)
	onAdd    func() // run when the add request arrives
	mu       sync.Mutex
	chosen   []string
	bodies   []string
}

func newRDSelect(t *testing.T, listed, denyPack bool, paths ...string) *rdSelectAccount {
	f := newLifecycle(t, "realdebrid", "ready")
	a := &rdSelectAccount{f: f, listed: listed, denyPack: denyPack}
	for i, p := range paths {
		a.files = append(a.files, rdFile{ID: i + 1, Path: p, Bytes: 2000000000})
	}
	intercept(t, f, a.serve)
	return a
}

func (a *rdSelectAccount) selects() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.bodies)
}

func (a *rdSelectAccount) serve(w http.ResponseWriter, r *http.Request) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.URL.Path == "/torrents/addMagnet" && a.onAdd != nil {
		a.onAdd()
	}
	switch {
	case r.URL.Path == "/torrents" && a.listed:
		a.f.requests.Add(1)
		fmt.Fprintf(w, `[{"id":"77","hash":"%s","status":"waiting_files_selection"}]`, a.f.cur())
	case r.URL.Path == "/torrents/info/77":
		a.f.requests.Add(1)
		info := rdInfo{ID: "77", Hash: a.f.cur(), Status: "waiting_files_selection", Links: []string{}}
		for _, f := range a.files {
			if slices.Contains(a.chosen, strconv.Itoa(f.ID)) {
				f.Selected = 1
				info.Links = append(info.Links, "https://rd.example/"+strconv.Itoa(f.ID))
			}
			info.Files = append(info.Files, f)
		}
		if len(a.chosen) > 0 {
			info.Status = "downloaded"
			if a.after != "" {
				info.Status = a.after
				info.Links = []string{}
			}
		}
		b, _ := json.Marshal(info)
		_, _ = w.Write(b)
	case strings.HasPrefix(r.URL.Path, "/torrents/selectFiles/"):
		a.f.requests.Add(1)
		_ = r.ParseForm()
		ids := r.Form.Get("files")
		a.bodies = append(a.bodies, strings.TrimPrefix(r.URL.Path, "/torrents/selectFiles/")+":"+ids)
		if a.denyPack && strings.Contains(ids, ",") {
			w.WriteHeader(http.StatusUnavailableForLegalReasons)
			fmt.Fprint(w, `{"error":"infringing_file","error_code":35}`)
			return true
		}
		a.chosen = strings.Split(ids, ",")
		w.WriteHeader(http.StatusNoContent)
	default:
		return false
	}
	return true
}

// Real-Debrid file selection on Keep's own add: the pack, then the chosen
// file alone when the pack is refused; the receipt names the file the
// adapter returned. Play selects as before.
func TestKeepRealDebridSelection(t *testing.T) {
	pack := []string{"/Show.S01E01.mkv", "/Show.S01E02.mkv"}
	t.Run("unowned item", func(t *testing.T) {
		a := newRDSelect(t, true, false, "/Film.mkv")
		s := keepAll(a.f.service(store.OpenTest(t), nil))
		before := playState(t, s, a.f.clock.now(), testHash)
		var auth keepAuth
		r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
		adds, sel := auth.counts()
		if after := playState(t, s, a.f.clock.now(), testHash); after != before {
			t.Errorf("Play's state changed:\n before %s\n after  %s", before, after)
		}
		if len(a.selects()) != 0 || a.f.adds.Load() != 0 || adds != 0 || len(sel) != 0 || r.Sent || r.Outcome != KeepUnsent ||
			!errors.Is(err, ErrKeepDenied) || !errors.Is(err, errKeepSelectOwner) {
			t.Fatalf("selection on an item Keep did not create: selects %v, adds %d, Authorize %d/%v, receipt %+v, %v", a.selects(), a.f.adds.Load(), adds, sel, r, err)
		}
	})
	t.Run("own pack denied", func(t *testing.T) {
		a := newRDSelect(t, false, true, pack...)
		s := keepAll(a.f.service(nil, nil))
		var auth keepAuth
		r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepEpisode(), Download: true}))
		adds, sel := auth.counts()
		want := []string{"77:2,1", "77:2"}
		if err != nil || !slices.Equal(a.selects(), want) || adds != 1 || !slices.Equal(sel, []string{"77", "77"}) || !r.Sent || r.Outcome != KeepReady ||
			r.ItemID != "77" || r.Origin != originCreated || r.Proof != proofStrong || r.Chosen != (KeepReceiptFile{keepPath(pack[1]), 2000000000}) {
			t.Fatalf("own pack: %v, selects %v, Authorize %d/%v, receipt %+v", err, a.selects(), adds, sel, r)
		}
	})
	t.Run("selection refused", func(t *testing.T) {
		a := newRDSelect(t, false, false, pack...)
		s := keepAll(a.f.service(nil, nil))
		cause := errors.New("job superseded")
		auth := keepAuth{selErr: cause}
		r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepEpisode(), Download: true}))
		if len(a.selects()) != 0 || a.f.adds.Load() != 1 || !r.Sent || r.Outcome != KeepInterrupted || r.ItemID != "77" || !errors.Is(err, ErrKeepDenied) || !errors.Is(err, cause) {
			t.Fatalf("refused selection: selects %v, adds %d, receipt %+v, %v", a.selects(), a.f.adds.Load(), r, err)
		}
	})
	// Play parity, values captured on the unchanged code with this fixture:
	// a Play selects on a found item it did not add (one request), and on
	// its own pack after a denied selection tries the file alone.
	for _, c := range []struct {
		name   string
		listed bool
		deny   bool
		files  []string
		want   []string
	}{
		{"play found item", true, false, []string{"/Film.mkv"}, []string{"77:1"}},
		{"play own pack denied", false, true, pack, []string{"77:2,1", "77:2"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := newRDSelect(t, c.listed, c.deny, c.files...)
			s := a.f.service(nil, nil)
			rel := keepFilm()
			if len(c.files) > 1 {
				rel = keepEpisode()
			}
			_, err := s.acquireOn(core.WithExplicitPlay(t.Context()), s.active()[0], Payload{InfoHash: testHash, Magnet: bareMagnet(testHash), Target: rel.Target, Release: rel.Name}, func(files []File) (File, error) { return chooseReleaseFile(files, rel) }, true, false)
			if !slices.Equal(a.selects(), c.want) {
				t.Fatalf("Play selections %v, want %v (%v)", a.selects(), c.want, err)
			}
		})
	}
}

// An episode add uses Keep's file chooser, which never
// takes the unnumbered single-video fallback Keep's matching refuses
// later. Play's chooser is unchanged.
func TestKeepEpisodeChooser(t *testing.T) {
	files := []File{{ID: "1", Path: "/Show.Special.Feature.mkv", Size: 2000000000}}
	if f, err := chooseReleaseFile(files, keepEpisode()); err != nil || f.ID != "1" {
		t.Fatalf("Play's chooser changed: %+v %v", f, err)
	}
	if _, err := chooseKeepReleaseFile(files, keepEpisode()); !errors.Is(err, core.ErrWrongContent) {
		t.Fatalf("Keep's chooser took the unnumbered file: %v", err)
	}
	a := newRDSelect(t, false, false, files[0].Path)
	s := keepAll(a.f.service(nil, nil))
	r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepEpisode(), Download: true}))
	if len(a.selects()) != 0 || !errors.Is(err, core.ErrWrongContent) || !r.Sent || r.Outcome != KeepFailed || r.ItemID != "77" || a.f.removes.Load() != 0 {
		t.Fatalf("Keep episode add: selects %v, %d removes, receipt %+v, %v", a.selects(), a.f.removes.Load(), r, err)
	}
}

// The item read of each provider, where a takeover is staged.
func keepItemRead(kind string, r *http.Request) bool {
	q := r.URL.Query()
	switch kind {
	case "realdebrid":
		return r.URL.Path == "/torrents/info/77"
	case "alldebrid":
		return r.URL.Path == "/v4.1/magnet/status" && q.Get("id") == "77"
	case "torbox":
		return r.URL.Path == "/torrents/mylist" && q.Get("id") == "77"
	case "offcloud":
		return r.URL.Path == "/cloud/status"
	}
	return false
}

// keepAddPaths are each provider's add requests.
func keepAddPath(path string) bool {
	return endpointClass(apiRequest{method: http.MethodPost, path: path}) == "add"
}

// keepLinkPath is each provider's link request.
func keepLinkPath(kind, path string) bool {
	switch kind {
	case "realdebrid":
		return path == "/unrestrict/link"
	case "alldebrid":
		return path == "/v4/link/unlock"
	case "torbox":
		return path == "/torrents/requestdl"
	}
	return false
}

// The receipt of each provider Keep can switch on says exactly what
// happened: whether the add left, the outcome, the item (and TorBox's
// queue entry), the claim and the file returned, also when the file's link
// fails, when a Play takes the hash over, and when a 200 answer after the
// send cannot be read (uncertain: neither success nor failure).
func TestKeepReceiptProviders(t *testing.T) {
	origin := map[string]string{"realdebrid": originCreated, "alldebrid": originCreated, "torbox": originCreated, "offcloud": originUnknown}
	film := map[string]string{"realdebrid": "/Film.mkv", "alldebrid": "Film.mkv", "torbox": "Film.mkv", "offcloud": "Film.mkv"}
	type want struct {
		sent    bool
		outcome KeepOutcome
		item    string
		chosen  bool
		err     error
	}
	for _, kind := range keepAdding {
		for _, c := range []struct {
			name  string
			state string
			setup func(t *testing.T, f *lifecycleAccount, s **Service)
			want  want
		}{
			{"ready", "ready", nil, want{true, KeepReady, "77", true, nil}},
			{"pending", "pending", nil, want{true, KeepPending, "77", false, core.ErrNotCached}},
			{"refused", "refuse", nil, want{true, KeepRejected, "", false, nil}},
			{"unanswered", "broken", nil, want{true, KeepUncertain, "", false, nil}},
			{"unreadable answer", "ready", func(t *testing.T, f *lifecycleAccount, _ **Service) {
				intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
					if !keepAddPath(r.URL.Path) {
						return false
					}
					f.adds.Add(1)
					switch f.kind {
					case "realdebrid":
						w.WriteHeader(http.StatusCreated)
						fmt.Fprint(w, `{}`)
					case "alldebrid":
						fmt.Fprint(w, `{"status":"success","data":{"magnets":[]}}`)
					case "torbox":
						tbOK(w, `{}`)
					default:
						fmt.Fprint(w, `{}`)
					}
					return true
				})
			}, want{true, KeepUncertain, "", false, nil}},
			// The add's connection drops after the request was written: no
			// retry sends it again, and the outcome is open.
			{"connection dropped", "ready", func(t *testing.T, f *lifecycleAccount, _ **Service) {
				intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
					if !keepAddPath(r.URL.Path) {
						return false
					}
					f.adds.Add(1)
					conn, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						_ = conn.Close()
					}
					return true
				})
			}, want{true, KeepUncertain, "", false, nil}},
			{"link fails", "ready", func(t *testing.T, f *lifecycleAccount, _ **Service) {
				intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
					if !keepLinkPath(f.kind, r.URL.Path) {
						return false
					}
					http.Error(w, "unavailable", http.StatusBadGateway)
					return true
				})
			}, want{true, KeepUncertain, "77", false, nil}},
			{"play takeover", "ready", func(t *testing.T, f *lifecycleAccount, s **Service) {
				var once atomic.Bool
				intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
					if keepItemRead(f.kind, r) && !once.Swap(true) {
						// A Play on the same node takes the hash while Keep
						// reads its new item.
						_ = f.run(core.WithExplicitPlay(context.Background()), *s)
					}
					return false
				})
			}, want{true, KeepInterrupted, "77", false, core.ErrBudgetExhausted}},
		} {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				if c.name == "link fails" && kind == "offcloud" {
					t.Skip("Offcloud's link comes from the file listing the acquisition just read")
				}
				f := newLifecycle(t, kind, c.state)
				var s *Service
				if c.setup != nil {
					c.setup(t, f, &s)
				}
				s = keepAll(f.service(nil, nil))
				want := c.want
				r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: keepDownload(kind)}))
				ok := f.adds.Load() == 1 && r.Sent == want.sent && r.Outcome == want.outcome && r.ItemID == want.item &&
					r.ClaimID != "" && r.ProviderID == "account" && r.Kind == kind && r.InfoHash == testHash && r.CredentialFP == s.active()[0].accountFP() &&
					r.Purpose == KeepPurposeNew && (r.Chosen.Path == keepPath(film[kind])) == want.chosen &&
					(want.err == nil || errors.Is(err, want.err)) && (want.outcome == KeepReady) == (err == nil)
				if want.item != "" {
					ok = ok && r.ItemKind == itemTorrent
				}
				if c.name == "ready" {
					ok = ok && r.Origin == origin[kind]
				}
				if !ok {
					t.Fatalf("receipt %+v, error %v, %d adds", r, err, f.adds.Load())
				}
			})
		}
	}
}

// TorBox: a queue-only answer keeps the queue id apart from the
// torrent id.
func TestKeepReceiptTorBox(t *testing.T) {
	t.Run("queued", func(t *testing.T) {
		f := newLifecycle(t, "torbox", "pending")
		intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/torrents/createtorrent" {
				return false
			}
			f.adds.Add(1)
			tbOK(w, fmt.Sprintf(`{"queued_id":555,"hash":"%s"}`, testHash))
			return true
		})
		s := keepAll(f.service(store.OpenTest(t), nil))
		r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
		if f.adds.Load() != 1 || !r.Sent || r.Outcome != KeepPending || r.QueueID != "555" || r.ItemID != "" || r.ItemKind != itemQueued {
			t.Fatalf("queued: receipt %+v, %v", r, err)
		}
	})

}

// Offcloud: a cache miss on a cached-only add sends nothing; an
// acknowledged request still downloading is one send, pending, and nothing
// is deleted.
func TestKeepReceiptOffcloud(t *testing.T) {
	f := newLifecycle(t, "offcloud", "pending")
	intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/cache/info" || f.adds.Load() != 0 {
			return false
		}
		fmt.Fprint(w, `[{"cached":false}]`)
		return true
	})
	s := keepAll(f.service(nil, nil))
	id := s.active()[0].config().ID
	r, err := s.AcquireForKeep(t.Context(), id, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
	if f.adds.Load() != 0 || r.Sent || r.Outcome != KeepUnsent || !errors.Is(err, core.ErrNotCached) {
		t.Fatalf("cache miss: %d adds, receipt %+v, %v", f.adds.Load(), r, err)
	}
	r, err = s.AcquireForKeep(t.Context(), id, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
	if f.adds.Load() != 1 || f.removes.Load() != 0 || !r.Sent || r.Outcome != KeepPending || r.ItemID != "77" {
		t.Fatalf("pending: %d adds, %d removes, receipt %+v, %v", f.adds.Load(), f.removes.Load(), r, err)
	}
}

// Classes Keep cannot switch on stay refused, with nothing sent.
func TestKeepReceiptRefusedClasses(t *testing.T) {
	for _, kind := range keepRefusedKinds {
		t.Run(kind, func(t *testing.T) {
			f := newLifecycle(t, kind, "ready")
			s := f.service(nil, nil)
			if err := s.SetKeepAdds(true, s.active()[0].config().Kind); !errors.Is(err, ErrKeepUnmeasured) {
				t.Fatalf("switched on: %v", err)
			}
			r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
			if !errors.Is(err, ErrKeepAddsOff) || f.requests.Load() != 0 || r.Sent || r.Outcome != KeepUnsent {
				t.Fatalf("refused class: %v, %d requests, receipt %+v", err, f.requests.Load(), r)
			}
		})
	}
}

// Settlement does not depend on the caller still waiting. A veto
// whose caller is gone gives the allowance back; a refusal is recorded;
// and a sent add's success resets Keep's ladder on a cancelled context.
func TestKeepSettlementWithoutCaller(t *testing.T) {
	for _, side := range []string{"memory", "database"} {
		t.Run(side, func(t *testing.T) {
			f := newLifecycle(t, "realdebrid", "ready")
			var s *Service
			if side == "database" {
				s = keepAll(f.service(store.OpenTest(t), nil))
			} else {
				s = keepAll(f.service(nil, nil))
			}
			e := s.active()[0]
			ctx, cancel := context.WithCancel(t.Context())
			_, err := s.AcquireForKeep(ctx, e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true,
				Recheck: func(context.Context) error { cancel(); return core.ErrNotAvailable }}))
			if st, serr := s.readKeepState(t.Context(), e); !errors.Is(err, ErrKeepVetoed) || serr != nil || len(st.Sends)+len(st.Uncached) != 0 {
				t.Fatalf("veto with the caller gone: %v, allowance %d/%d %v", err, len(st.Sends), len(st.Uncached), serr)
			}
		})
	}
	// The provider's answer arrives after the caller stopped waiting: the
	// refusal is still recorded, and a later success still resets the
	// ladder (a plugin cancels the caller while it adds).
	for _, side := range []string{"memory", "database"} {
		t.Run(side+"/answered", func(t *testing.T) {
			f := newLifecycle(t, "plugin", "ready")
			var db *sql.DB
			if side == "database" {
				db = store.OpenTest(t)
			}
			s := f.service(db, nil)
			p := &cancellingPlugin{err: ErrAddRefused}
			s.RegisterPluginProvider("fixture", "fixture", p)
			keepAll(s)
			e := s.active()[0]
			ctx, cancel := context.WithCancel(t.Context())
			p.cancel = cancel
			_, err := s.AcquireForKeep(ctx, e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
			if st, serr := s.readKeepState(t.Context(), e); p.adds.Load() != 1 || serr != nil || st.Refusals == 0 || len(st.Marks) == 0 {
				t.Fatalf("refusal with the caller gone not recorded: %v, %d adds, %+v %v", err, p.adds.Load(), st, serr)
			}
			ctx, cancel = context.WithCancel(t.Context())
			p.cancel, p.err = cancel, nil
			rel := keepFilm()
			rel.InfoHash = otherHash
			_, err = s.AcquireForKeep(ctx, e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: rel, Download: true}))
			if st, serr := s.readKeepState(t.Context(), e); p.adds.Load() != 2 || serr != nil || st.Rung != 0 || st.Refusals != 0 {
				t.Fatalf("success with the caller gone left the ladder: %v, %d adds, %+v %v", err, p.adds.Load(), st, serr)
			}
		})
	}
}

// cancellingPlugin stops its caller while it adds, then answers.
type cancellingPlugin struct {
	Provider
	adds   atomic.Int32
	cancel func()
	err    error
}

func (p *cancellingPlugin) CheckCached(context.Context, []string) (map[string]bool, error) {
	return nil, ErrUnsupported
}
func (p *cancellingPlugin) Find(context.Context, string) (string, error) { return "", nil }
func (p *cancellingPlugin) Acquire(ctx context.Context, r AcquireRequest) (*Acquired, error) {
	p.adds.Add(1)
	p.cancel()
	if p.err != nil {
		return nil, p.err
	}
	return &Acquired{TorrentID: "78", Added: true, File: File{ID: "1", Path: "Film.mkv", Size: 2000000000}, direct: &DirectLink{URL: "https://cdn.example/film", Size: 2000000000}}, nil
}

// An add that succeeds and whose item is then gone: one add, and the
// receipt names the item the add made.
func TestKeepGoneAfterAdd(t *testing.T) {
	// The provider says the item is gone (failed); TorBox reads a missing
	// item right after its add as not listed yet (pending).
	goneOutcome := map[string]KeepOutcome{"realdebrid": KeepFailed, "alldebrid": KeepFailed, "torbox": KeepPending, "offcloud": KeepFailed}
	for _, kind := range keepAdding {
		t.Run(kind, func(t *testing.T) {
			f := newLifecycle(t, kind, "ready")
			intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
				if keepAddPath(r.URL.Path) {
					f.state.Store("invisible") // the item is gone right after the add
				}
				return false
			})
			s := keepAll(f.service(nil, nil))
			r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: keepDownload(kind)}))
			if f.adds.Load() != 1 || !r.Sent || err == nil || r.ItemID != "77" || r.Outcome != goneOutcome[kind] {
				t.Fatalf("gone after the add: %d adds, receipt %+v, %v", f.adds.Load(), r, err)
			}
		})
	}
}

const otherHash = "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"

// keepTicketWith is a ticket whose last attempt ended on res, sent or not.
func keepTicketWith(sent bool, res keepResult) *keepTicket {
	return &keepTicket{sent: sent, result: res}
}

// One rule for every id and the chosen file's path: with surrounding space
// removed, a value that reads as a link (absolute or scheme-relative), or
// that is the payload's own link or URL as Keep's inventory normalizes
// paths, is not carried. The path is normalized as the inventory does.
func TestKeepReceiptLinkLike(t *testing.T) {
	for _, c := range []struct {
		name string
		p    Payload
		want string
	}{
		{"plain", Payload{Path: "/Show/Film.mkv"}, "Show/Film.mkv"},
		{"backslashes", Payload{Path: "\\Show\\a.mkv"}, "Show/a.mkv"},
		{"absolute link", Payload{Path: " https://cdn.example/a.mkv"}, ""},
		{"scheme-relative", Payload{Path: "//cdn.example/a.mkv"}, ""},
		{"scheme-relative once normalized", Payload{Path: "/ //cdn.example/token.mkv"}, ""},
		{"a link once normalized", Payload{Path: "x:\\\\cdn.example\\a.mkv"}, ""},
		{"the payload's link, relative", Payload{Path: "/download/token.mkv", Link: "download/token.mkv"}, ""},
		{"the payload's URL", Payload{Path: "dl/token.mkv", URL: " /dl/token.mkv"}, ""},
		{"a link that normalizes to nothing", Payload{Path: "Film.mkv", Link: "/"}, "Film.mkv"},
	} {
		c.p.TorrentID, c.p.Size = "77", 5
		r := keepTicketWith(true, keepResult{}).receipt(KeepReceipt{}, c.p, nil, false)
		if r.Chosen != (KeepReceiptFile{Path: c.want, Size: 5}) || r.ItemID != "77" || r.Outcome != KeepReady {
			t.Errorf("%s: receipt %+v", c.name, r)
		}
	}
	// No payload, no chosen file.
	if r := keepTicketWith(true, keepResult{itemID: "77"}).receipt(KeepReceipt{}, Payload{Path: "Film.mkv"}, pending("77", core.ErrNotCached), false); r.Chosen != (KeepReceiptFile{}) {
		t.Errorf("pending: chosen %+v", r.Chosen)
	}
}

// The receipt carries the ids the adapter used, in whatever form, unless
// one reads as a link (keepLinkLike): then it is not carried, an unsent or rejected
// outcome stays, and any other is open. An outcome that names an item
// (ready, reused, pending) with no id left is open.
func TestKeepReceiptIDRules(t *testing.T) {
	for _, c := range []struct {
		res  keepResult
		err  error
		sent bool
		want KeepOutcome
	}{
		{keepResult{queueID: "//evil.example/555"}, ErrTransport, true, KeepUncertain},
		{keepResult{queueID: " //evil.example/555"}, ErrTransport, true, KeepUncertain},
		{keepResult{itemID: "https://evil.example/77"}, core.ErrNotCached, true, KeepUncertain},
		{keepResult{itemID: "//evil.example/77"}, nil, false, KeepUncertain},
		{keepResult{itemID: "/ //evil.example/77"}, core.ErrNotCached, true, KeepUncertain},
		{keepResult{itemID: " https://evil.example/77"}, core.ErrNotCached, false, KeepUnsent},
		{keepResult{}, nil, true, KeepUncertain},
		{keepResult{}, nil, false, KeepUncertain},
		// A pending answer whose id the receipt does not hold.
		{keepResult{}, pending("77", core.ErrNotCached), true, KeepUncertain},
		{keepResult{}, pending("77", core.ErrNotCached), false, KeepUncertain},
		{keepResult{itemID: "https://evil.example/77"}, pending("77", core.ErrNotCached), true, KeepUncertain},
	} {
		r := keepTicketWith(c.sent, c.res).receipt(KeepReceipt{Kind: "realdebrid"}, Payload{TorrentID: c.res.itemID}, c.err, false)
		if r.ItemID != "" || r.QueueID != "" || r.ItemKind != "" || r.Outcome != c.want {
			t.Fatalf("%+v: receipt %+v", c, r)
		}
	}
	// The payload's own link.
	if r := keepTicketWith(true, keepResult{}).receipt(KeepReceipt{}, Payload{TorrentID: "download/token.mkv", Link: "/download/token.mkv"}, nil, false); r.ItemID != "" || r.Outcome != KeepUncertain {
		t.Fatalf("an item id that is the payload's link: %+v", r)
	}
	// A link that normalizes to nothing names nothing: a queue entry stays
	// pending.
	tk := keepTicketWith(true, keepResult{queueID: "555"})
	if r := tk.receipt(KeepReceipt{}, Payload{Link: "/", URL: " "}, &queuedPending{queuedID: "555", err: core.ErrNotCached}, false); r.QueueID != "555" || r.Outcome != KeepPending {
		t.Fatalf("a queue entry with an empty link: %+v", r)
	}
	tk = &keepTicket{sent: true, noItem: true, result: keepResult{itemID: " https://evil.example/77"}}
	if r := tk.receipt(KeepReceipt{}, Payload{}, core.ErrNotCached, false); r.ItemID != "" || r.Outcome != KeepRejected {
		t.Fatalf("rejected with a link-like id: %+v", r)
	}
	for _, id := range []string{"77", " 77", "-77", "0", "077", "ABC_12-x", "6a1f"} {
		tk := keepTicketWith(true, keepResult{itemID: id})
		if r := tk.receipt(KeepReceipt{Kind: "torbox"}, Payload{}, core.ErrNotCached, false); r.ItemID != id || r.Outcome != KeepFailed {
			t.Fatalf("%q: receipt %+v", id, r)
		}
	}
}

// The receipt names the item the last attempt ended on, never an earlier
// attempt's: from its result, else from the last add the attempt sent that
// the provider answered.
func TestKeepReceiptItemOfLastAttempt(t *testing.T) {
	tk := &keepTicket{sent: true}
	ctx := context.WithValue(t.Context(), keepTicketKey{}, tk)
	keepNoteResult(ctx, nil, pending("77", core.ErrNotCached))
	keepNoteResult(ctx, nil, ErrGone)
	if r := tk.receipt(KeepReceipt{}, Payload{}, ErrGone, false); r.ItemID != "" || r.Outcome != KeepUncertain {
		t.Fatalf("an earlier attempt's item: %+v", r)
	}
	keepNoteResult(ctx, nil, pending("78", core.ErrNotCached))
	if r := tk.receipt(KeepReceipt{}, Payload{}, pending("78", core.ErrNotCached), false); r.ItemID != "78" || r.Outcome != KeepPending {
		t.Fatalf("re-added item: %+v", r)
	}
	// A refused choice after an add: the result names no item, the add's
	// answer does.
	a := &claimAttempt{id: "c1", answered: true, state: claimAcked, itemID: "77", itemKind: itemTorrent, origin: originCreated, proof: proofStrong}
	tk = &keepTicket{sent: true, adds: []*claimAttempt{a}}
	keepNoteResult(context.WithValue(t.Context(), keepTicketKey{}, tk), nil, core.ErrWrongContent)
	if r := tk.receipt(KeepReceipt{}, Payload{}, core.ErrWrongContent, false); r.ItemID != "77" || r.Outcome != KeepFailed || r.ClaimID != "c1" {
		t.Fatalf("a refused choice on the added item: %+v", r)
	}
}

// The receipt's claim is the claim of the add whose answer named the
// reported item; with no item named, the last add's.
func TestKeepReceiptClaimOfItsItem(t *testing.T) {
	added := func(id, item string) *claimAttempt {
		a := &claimAttempt{id: id}
		if item != "" {
			a.answered, a.state, a.itemID, a.itemKind, a.origin, a.proof = true, claimAcked, item, itemTorrent, originCreated, proofStrong
		}
		return a
	}
	first, second := added("c1", "77"), added("c2", "78")
	tk := &keepTicket{sent: true, adds: []*claimAttempt{first, second}}
	tk.result = keepResult{from: 1, to: 2}
	if r := tk.receipt(KeepReceipt{}, Payload{}, pending("78", core.ErrNotCached), false); r.ItemID != "78" || r.ClaimID != "c2" {
		t.Fatalf("second add's item: %+v", r)
	}
	tk.result = keepResult{itemID: "77"}
	if r := tk.receipt(KeepReceipt{}, Payload{}, pending("77", core.ErrNotCached), false); r.ClaimID != "c1" {
		t.Fatalf("first add's item: %+v", r)
	}
	tk.result = keepResult{itemID: "90"}
	if r := tk.receipt(KeepReceipt{}, Payload{}, pending("90", core.ErrNotCached), false); r.ClaimID != "" || r.Origin != "" {
		t.Fatalf("an item no add created: %+v", r)
	}
	// A takeover after a queue answer: the attempt's add names the entry.
	queued := &claimAttempt{id: "c4", answered: true, state: claimAcked, itemKind: itemQueued, altID: "555", origin: originCreated, proof: proofStrong}
	tk = &keepTicket{sent: true, adds: []*claimAttempt{queued}, result: keepResult{err: core.ErrBudgetExhausted, to: 1}}
	if r := tk.receipt(KeepReceipt{}, Payload{}, core.ErrBudgetExhausted, false); r.QueueID != "555" || r.ItemID != "" || r.ItemKind != itemQueued ||
		r.ClaimID != "c4" || r.Outcome != KeepInterrupted {
		t.Fatalf("queue entry taken over: %+v", r)
	}
	// An answer that named no item (unclear) names none here.
	unclear := &claimAttempt{id: "c5", answered: true, state: claimUnclear, itemKind: itemTorrent}
	tk = &keepTicket{sent: true, adds: []*claimAttempt{unclear}, result: keepResult{err: ErrTransport, to: 1}}
	if r := tk.receipt(KeepReceipt{}, Payload{}, ErrTransport, false); r.ItemID != "" || r.ClaimID != "c5" || r.Outcome != KeepUncertain {
		t.Fatalf("unclear answer: %+v", r)
	}
	// An answer that added nothing (a plugin's reused item) names no item.
	notAdded := &claimAttempt{id: "c6", answered: true, state: claimNotAdded, itemID: "90", itemKind: itemPlugin}
	tk = &keepTicket{sent: true, adds: []*claimAttempt{notAdded}, result: keepResult{err: ErrTransport, to: 1}}
	if r := tk.receipt(KeepReceipt{}, Payload{}, ErrTransport, false); r.ItemID != "" || r.ClaimID != "c6" || r.Outcome != KeepUncertain {
		t.Fatalf("an add that added nothing: %+v", r)
	}
	// Nor is its claim the claim of the item it named.
	tk.result = keepResult{itemID: "90", err: pending("90", core.ErrNotCached), to: 1}
	if r := tk.receipt(KeepReceipt{}, Payload{}, pending("90", core.ErrNotCached), false); r.ItemID != "90" || r.ClaimID != "" {
		t.Fatalf("an add that added nothing, its item named: %+v", r)
	}
	unanswered := added("c3", "")
	tk = &keepTicket{sent: true, adds: []*claimAttempt{first, unanswered}, result: keepResult{err: ErrTransport}}
	if r := tk.receipt(KeepReceipt{}, Payload{}, ErrTransport, false); r.ItemID != "" || r.ClaimID != "c3" || r.Outcome != KeepUncertain {
		t.Fatalf("no item named: %+v", r)
	}
}

// The claim of the reported item is matched in the namespace of the add's
// answer: a queue entry's id against the receipt's queue id, an item's id
// against its item id, never an empty id.
func TestKeepReceiptClaimNamespaces(t *testing.T) {
	acked := func(id, kind, item, alt string) *claimAttempt {
		return &claimAttempt{id: id, answered: true, state: claimAcked, itemKind: kind, itemID: item, altID: alt,
			origin: originCreated, proof: proofStrong}
	}
	for _, c := range []struct {
		name string
		adds []*claimAttempt
		res  keepResult
		want string
	}{
		{"a later queue entry, another id", []*claimAttempt{acked("c1", itemTorrent, "78", ""), acked("c2", itemQueued, "", "555")},
			keepResult{itemID: "78", to: 2}, "c1"},
		{"a later queue entry with no id", []*claimAttempt{acked("c1", itemTorrent, "78", ""), acked("c2", itemQueued, "", "")},
			keepResult{itemID: "78", to: 2}, "c1"},
		{"a later item carrying the queue id", []*claimAttempt{acked("c1", itemQueued, "", "555"), acked("c2", itemTorrent, "x", "555")},
			keepResult{queueID: "555", to: 2}, "c1"},
		{"a later queue entry with no ids", []*claimAttempt{acked("c1", itemQueued, "", "555"), acked("c2", itemQueued, "", "")},
			keepResult{queueID: "555", to: 2}, "c1"},
		{"a later item with no id", []*claimAttempt{acked("c1", itemQueued, "", "555"), acked("c2", itemTorrent, "", "")},
			keepResult{queueID: "555", to: 2}, "c1"},
		{"a later queue entry carrying the item id", []*claimAttempt{acked("c1", itemTorrent, "78", ""), acked("c2", itemQueued, "78", "999")},
			keepResult{itemID: "78", to: 2}, "c1"},
	} {
		tk := &keepTicket{sent: true, adds: c.adds, result: c.res}
		if r := tk.receipt(KeepReceipt{}, Payload{}, core.ErrNotCached, false); r.ClaimID != c.want {
			t.Errorf("%s: claim %q, want %q (%+v)", c.name, r.ClaimID, c.want, r)
		}
	}
}

// Interrupted needs a stop on this side (the lane, the budget, or the
// caller's own cancel or deadline) and a known item; a pending answer that
// is also a stop is interrupted, not pending.
func TestKeepReceiptStopRules(t *testing.T) {
	for _, c := range []struct {
		name    string
		res     keepResult
		err     error
		stopped bool
		want    KeepOutcome
	}{
		{"pending and refused by the lane", keepResult{itemID: "77"}, errors.Join(pending("77", core.ErrNotCached), errBackgroundUndecided), false, KeepInterrupted},
		{"refused with no item", keepResult{}, core.ErrBudgetExhausted, false, KeepUncertain},
		{"caller cancelled", keepResult{itemID: "77"}, context.Canceled, true, KeepInterrupted},
		{"caller's deadline", keepResult{itemID: "77"}, context.DeadlineExceeded, true, KeepInterrupted},
		{"cancelled, the caller still waiting", keepResult{itemID: "77"}, context.Canceled, false, KeepUncertain},
		{"a provider answer after the caller stopped", keepResult{itemID: "77"}, core.ErrNotCached, true, KeepFailed},
	} {
		r := keepTicketWith(true, c.res).receipt(KeepReceipt{}, Payload{}, c.err, c.stopped)
		if r.Outcome != c.want {
			t.Errorf("%s: outcome %s, want %s (%+v)", c.name, r.Outcome, c.want, r)
		}
	}
}

// keepWaitForClaims lets Keep's removal wait for its claim's own writes
// as long as they take, so a removal test does not depend on how fast the
// claim writer is.
func keepWaitForClaims(t *testing.T) {
	old := keepClaimWait
	keepClaimWait = longClaimWait
	t.Cleanup(func() { keepClaimWait = old })
}

// A cached-only Keep trial with a qualifying create receipt can be removed.
func TestKeepCachedOnlyTrialRemoved(t *testing.T) {
	for _, tc := range []struct{ kind, proof string }{{"realdebrid", proofStrong}, {"alldebrid", proofADFresh}} {
		for _, purpose := range []string{KeepPurposeNew, KeepPurposeRestore} {
			t.Run(tc.kind+"/"+purpose, func(t *testing.T) {
				keepWaitForClaims(t)
				f := newLifecycle(t, tc.kind, "cleanup")
				s := keepAll(f.service(store.OpenTest(t), nil))
				r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: purpose, Release: keepFilm()}))
				flushClaims(t, s.claims)
				s.cleanups.Wait()
				flushClaims(t, s.claims)
				s.Close()
				if f.adds.Load() != 1 || f.removes.Load() != 1 || !r.Sent || r.ItemID != "77" || r.Origin != originCreated || r.Proof != tc.proof || !errors.Is(err, core.ErrNotCached) {
					t.Fatalf("cached-only trial: %d adds, %d removes, receipt %+v, %v", f.adds.Load(), f.removes.Load(), r, err)
				}
			})
		}
	}
}

// A recent TorBox item that did not become ready may belong to another
// app. Keep the item and report it as pending.
func TestKeepTorBoxFailedTrialRetained(t *testing.T) {
	keepWaitForClaims(t)
	f := newLifecycle(t, "torbox", "cleanup")
	intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && r.URL.Path == "/torrents/createtorrent" {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Errorf("decode TorBox create: %v", err)
			} else if _, queued := r.MultipartForm.Value["as_queued"]; queued || r.FormValue("add_only_if_cached") != "true" {
				t.Error("the TorBox create was not cached-only")
			}
		}
		if r.URL.Path == "/torrents/mylist" && r.URL.Query().Get("id") == "77" {
			tbOK(w, tbItem(f, "77", "error", false, false, `[]`))
			return true
		}
		return false
	})
	s := keepAll(f.service(store.OpenTest(t), nil))
	r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
	flushClaims(t, s.claims)
	s.Close()
	if f.adds.Load() != 1 || f.removes.Load() != 0 || !r.Sent || r.Outcome != KeepPending || r.ItemID != "77" || r.Proof != proofPartial || !errors.Is(err, core.ErrNotCached) {
		t.Fatalf("failed cached-only trial: %d adds, %d removes, receipt %+v, %v", f.adds.Load(), f.removes.Load(), r, err)
	}
}

// The trial removal never removes what the unchanged rule keeps: a
// download-allowed add, an Offcloud item, an item already on the account.
func TestKeepCleanupLeavesOthers(t *testing.T) {
	for _, c := range []struct {
		kind             string
		download, listed bool
	}{{"realdebrid", true, false}, {"alldebrid", true, false}, {"offcloud", false, false}, {"offcloud", true, false},
		{"realdebrid", false, true}, {"alldebrid", false, true}} {
		t.Run(fmt.Sprintf("%s/download=%t/listed=%t", c.kind, c.download, c.listed), func(t *testing.T) {
			keepWaitForClaims(t)
			f := newLifecycle(t, c.kind, "cleanup")
			f.listed.Store(c.listed)
			s := keepAll(f.service(store.OpenTest(t), nil))
			r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: c.download}))
			flushClaims(t, s.claims)
			s.Close()
			if f.adds.Load() != int32(boolInt(!c.listed)) || f.removes.Load() != 0 || r.Sent == c.listed {
				t.Fatalf("%d adds, %d removes, receipt %+v, %v", f.adds.Load(), f.removes.Load(), r, err)
			}
		})
	}
}

// An item the account already holds for this hash is used, not added:
// the receipt says reused and nothing was sent.
func TestKeepReusedItem(t *testing.T) {
	f := newLifecycle(t, "alldebrid", "ready")
	f.listed.Store(true)
	s := keepAll(f.service(nil, nil))
	r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
	if err != nil || f.adds.Load() != 0 || r.Sent || r.Outcome != KeepReused || r.ItemID != "77" {
		t.Fatalf("held item: %v, %d adds, receipt %+v", err, f.adds.Load(), r)
	}
}

// An add answer whose id is a link is not named: the receipt carries no
// link and the outcome is open. The adapters handle such an answer as
// before.
func TestKeepReceiptIDsAreClean(t *testing.T) {
	for _, c := range []struct{ kind, path, body string }{
		{"realdebrid", "/torrents/addMagnet", `{"id":"https://evil.example/77"}`},
		{"offcloud", "/cloud", `{"requestId":"//evil.example/77"}`},
	} {
		t.Run(c.kind, func(t *testing.T) {
			f := newLifecycle(t, c.kind, "ready")
			intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
				switch {
				case r.URL.Path == c.path:
					f.adds.Add(1)
					fmt.Fprint(w, c.body)
				case strings.Contains(r.URL.Path, "evil.example"):
					// The adapter follows the id as on the unchanged code.
					http.NotFound(w, r)
				default:
					return false
				}
				return true
			})
			s := keepAll(f.service(store.OpenTest(t), nil))
			r, _ := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
			for _, v := range []string{r.ItemID, r.QueueID} {
				if strings.Contains(v, "/") || strings.Contains(v, ":") {
					t.Fatalf("receipt carries %q: %+v", v, r)
				}
			}
			if !r.Sent || r.Outcome != KeepUncertain || f.removes.Load() != 0 {
				t.Fatalf("receipt %+v, removes %d", r, f.removes.Load())
			}
		})
	}
}

// Real-Debrid: an item still downloading after its selection is pending,
// named, and no file is returned.
func TestKeepRealDebridPendingAfterSelection(t *testing.T) {
	a := newRDSelect(t, false, false, "/Show.S01E01.mkv", "/Show.S01E02.mkv")
	a.after = "downloading"
	s := keepAll(a.f.service(nil, nil))
	r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepEpisode(), Download: true}))
	if r.Outcome != KeepPending || r.ItemID != "77" || r.Chosen != (KeepReceiptFile{}) || !slices.Equal(a.selects(), []string{"77:2,1"}) {
		t.Fatalf("pending after selection: receipt %+v, %v", r, err)
	}
}

// An add whose caller's context is promoted to an explicit Play after
// admission (a latch set by the job's Recheck) proceeds as Keep's: the
// ticket decides the lane. It is reported as sent, with its claim. (An
// explicit Play from the start is refused at entry.)
func TestKeepReceiptSentWhenPromoted(t *testing.T) {
	f := newLifecycle(t, "realdebrid", "ready")
	s := keepAll(f.service(nil, nil))
	ctx, latch := core.WithExplicitPlayLatch(t.Context())
	r, err := s.AcquireForKeep(ctx, s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true,
		Recheck: func(context.Context) error { latch(); return nil }}))
	if f.adds.Load() != 1 || !r.Sent || r.ClaimID == "" || r.ItemID != "77" || r.Outcome != KeepReady || err != nil {
		t.Fatalf("promoted: %d adds, receipt %+v, %v", f.adds.Load(), r, err)
	}
}

// Keep switched off after Real-Debrid took the add and before its
// selection: the lane refuses the selection request, the item is known,
// and the add is interrupted.
func TestKeepReceiptOffBeforeSelection(t *testing.T) {
	a := newRDSelect(t, false, false, "/Film.mkv")
	s := keepAll(a.f.service(nil, nil))
	a.onAdd = func() { s.keepAdds.set(false, keepClass("realdebrid")) }
	r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
	if a.f.adds.Load() != 1 || len(a.selects()) != 0 || !errors.Is(err, errBackgroundUndecided) || !r.Sent || r.ItemID != "77" || r.Outcome != KeepInterrupted {
		t.Fatalf("off before the selection: %d adds, selects %v, receipt %+v, %v", a.f.adds.Load(), a.selects(), r, err)
	}
}

// A Play that takes the hash over while the adapter returns the item's
// file: the item the adapter used is still named, as interrupted.
func TestKeepReceiptTakenOverOnReturn(t *testing.T) {
	f := newLifecycle(t, "plugin", "ready")
	s := f.service(nil, nil)
	p := &takeoverPlugin{s: s}
	s.RegisterPluginProvider("fixture", "fixture", p)
	keepAll(s)
	r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
	if p.adds.Load() != 1 || !r.Sent || r.ItemID != "78" || r.Outcome != KeepInterrupted || !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("taken over on return: %d adds, receipt %+v, %v", p.adds.Load(), r, err)
	}
}

// takeoverPlugin lets a Play take the hash over while its first add
// returns.
type takeoverPlugin struct {
	cancellingPlugin
	s *Service
}

func (p *takeoverPlugin) Acquire(ctx context.Context, r AcquireRequest) (*Acquired, error) {
	if p.adds.Add(1) == 1 {
		_, _ = p.s.acquireOn(core.WithExplicitPlay(context.Background()), p.s.active()[0], Payload{InfoHash: testHash, Magnet: bareMagnet(testHash)}, acquireReq(false).Choose, true, false)
	}
	return &Acquired{TorrentID: "78", Added: true, File: File{ID: "1", Path: "Film.mkv", Size: 2000000000}, direct: &DirectLink{URL: "https://cdn.example/film", Size: 2000000000}}, nil
}
