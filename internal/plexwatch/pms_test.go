package plexwatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// fakePMS is an in-memory Plex Media Server: accounts with tokens, items
// with Guid arrays, per-account watch state, and a view history that
// /:/scrobble appends to, as a real server's does.
type fakePMS struct {
	mu          sync.Mutex
	machine     string
	clock       func() time.Time
	tokens      map[string]int64 // token → account id (1 is the owner)
	names       map[int64]string
	items       map[int64]pmsMetadata
	viewed      map[[2]int64]*pmsMetadata // (account, item) → state
	history     []fakeView
	nextHist    int64
	writes      []string
	requests    []string
	limitFor    int // answer this many history requests with 429
	inclusiveAt bool
	// metadataReads counts /library/metadata requests.
	metadataReads int
}

func newFakePMS(machine string, clock func() time.Time) *fakePMS {
	return &fakePMS{machine: machine, clock: clock,
		tokens: map[string]int64{"owner-" + machine: 1}, names: map[int64]string{0: "", 1: "owner", 2: "kid"},
		items: map[int64]pmsMetadata{}, viewed: map[[2]int64]*pmsMetadata{}}
}

func (f *fakePMS) addItem(md pmsMetadata) {
	f.mu.Lock()
	f.items[int64(md.RatingKey)] = md
	f.mu.Unlock()
}

// view records a real viewing on the server at the given time.
func (f *fakePMS) view(account, key int64, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.viewLocked(account, key, at)
}

func (f *fakePMS) viewLocked(account, key int64, at time.Time) {
	st := f.stateLocked(account, key)
	st.ViewCount++
	st.ViewOffset = 0
	st.LastViewedAt = flexInt(at.Unix())
	it := f.items[key]
	f.nextHist++
	f.history = append(f.history, fakeView{id: f.nextHist, md: pmsMetadata{RatingKey: flexInt(key), Type: it.Type, Title: it.Title,
		GrandparentTitle: it.GrandparentTitle, GrandparentRatingKey: it.GrandparentRatingKey, ParentIndex: it.ParentIndex, Index: it.Index,
		ViewedAt: flexInt(at.Unix()), AccountID: flexInt(account)}})
}

func (f *fakePMS) stateLocked(account, key int64) *pmsMetadata {
	k := [2]int64{account, key}
	if f.viewed[k] == nil {
		f.viewed[k] = &pmsMetadata{}
	}
	return f.viewed[k]
}

func (f *fakePMS) watched(account, key int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stateLocked(account, key).ViewCount > 0
}

func (f *fakePMS) takeWrites() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.writes
	f.writes = nil
	return w
}

func (f *fakePMS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.URL.Path)
	if r.URL.Query().Get("X-Plex-Token") != "" {
		http.Error(w, "token in URL", http.StatusBadRequest)
		return
	}
	account, ok := f.tokens[r.Header.Get("X-Plex-Token")]
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	q := r.URL.Query()
	out := map[string]any{}
	mc := map[string]any{}
	key, _ := strconv.ParseInt(q.Get("key"), 10, 64)
	switch {
	case r.URL.Path == "/identity":
		mc["machineIdentifier"], mc["version"] = f.machine, "1.43.4.10903"
	case r.URL.Path == "/myplex/account":
		if account != 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		out["MyPlex"] = map[string]any{"username": "owner", "signInState": "ok"}
	case r.URL.Path == "/accounts":
		var list []map[string]any
		for id, name := range f.names {
			list = append(list, map[string]any{"id": id, "name": name, "key": "/accounts/" + strconv.FormatInt(id, 10)})
		}
		mc["Account"] = list
	case r.URL.Path == "/library/sections":
		mc["Directory"] = []map[string]any{{"key": "1", "type": "movie"}, {"key": "2", "type": "show"}}
	case strings.HasPrefix(r.URL.Path, "/library/sections/") && strings.HasSuffix(r.URL.Path, "/all"):
		var hits []pmsMetadata
		wantGUID := q.Get("guid")
		wantType := ""
		switch q.Get("type") {
		case "1":
			wantType = "movie"
		case "2":
			wantType = "show"
		case "4":
			wantType = "episode"
		}
		for _, it := range f.items {
			if wantType != "" && it.Type != wantType {
				continue
			}
			if q.Has("guid") && it.GUID != wantGUID {
				continue
			}
			hits = append(hits, it)
		}
		sort.Slice(hits, func(i, j int) bool { return hits[i].RatingKey < hits[j].RatingKey })
		start, _ := strconv.Atoi(r.Header.Get("X-Plex-Container-Start"))
		size, _ := strconv.Atoi(r.Header.Get("X-Plex-Container-Size"))
		if size > 0 {
			total := len(hits)
			if start > total {
				start = total
			}
			end := min(total, start+size)
			mc["totalSize"], mc["size"], mc["offset"] = total, end-start, start
			if end > start {
				list := make([]map[string]any, end-start)
				for i, it := range hits[start:end] {
					list[i] = pmsWire(it, false)
				}
				mc["Metadata"] = list
			}
		} else {
			pmsPage(mc, hits)
		}
	case strings.HasPrefix(r.URL.Path, "/library/metadata/"):
		id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/library/metadata/"), 10, 64)
		it, ok := f.items[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		st := f.stateLocked(account, id)
		it.ViewCount, it.ViewOffset, it.LastViewedAt = st.ViewCount, st.ViewOffset, st.LastViewedAt
		mc["Metadata"] = []map[string]any{pmsWire(it, false)}
		f.metadataReads++
	case r.URL.Path == "/status/sessions/history/all":
		if f.limitFor > 0 {
			f.limitFor--
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		after, _ := strconv.ParseInt(q.Get("viewedAt>"), 10, 64)
		acct, _ := strconv.ParseInt(q.Get("accountID"), 10, 64)
		var rows []fakeView
		for _, h := range f.history {
			match := int64(h.md.ViewedAt) > after
			if f.inclusiveAt {
				match = int64(h.md.ViewedAt) >= after
			}
			if match && int64(h.md.AccountID) == acct {
				rows = append(rows, h)
			}
		}
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].md.ViewedAt < rows[j].md.ViewedAt })
		start, _ := strconv.Atoi(r.Header.Get("X-Plex-Container-Start"))
		size, _ := strconv.Atoi(r.Header.Get("X-Plex-Container-Size"))
		if start > len(rows) {
			start = len(rows)
		}
		end := min(len(rows), start+size)
		mc["totalSize"], mc["size"], mc["offset"] = len(rows), end-start, start
		if end > start {
			list := make([]map[string]any, 0, end-start)
			for _, h := range rows[start:end] {
				row := pmsWire(h.md, true)
				row["historyKey"] = "/status/sessions/history/" + strconv.FormatInt(h.id, 10)
				list = append(list, row)
			}
			mc["Metadata"] = list
		}
	case r.URL.Path == "/:/scrobble" || r.URL.Path == "/:/unscrobble" || r.URL.Path == "/:/progress":
		if q.Get("identifier") != pmsIdentifier || f.items[key].Type == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.writes = append(f.writes, strings.TrimPrefix(r.URL.Path, "/:/")+" "+strconv.FormatInt(account, 10)+" "+q.Get("key"))
		switch r.URL.Path {
		case "/:/scrobble":
			f.viewLocked(account, key, f.clock())
		case "/:/unscrobble":
			st := f.stateLocked(account, key)
			st.ViewCount, st.ViewOffset = 0, 0
		default:
			ms, _ := strconv.ParseInt(q.Get("time"), 10, 64)
			f.stateLocked(account, key).ViewOffset = flexInt(ms)
		}
		w.WriteHeader(http.StatusOK)
		return
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if len(mc) > 0 {
		out["MediaContainer"] = mc
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// pmsWire renders an item as PMS 1.43.5 does (probed read-only on a real
// server): ratingKey is a string; history rows carry grandparentKey but no
// grandparentRatingKey and no Guid array, and a string librarySectionID;
// viewCount, viewOffset and lastViewedAt are omitted when unset (a finished
// item has no viewOffset at all).
func pmsWire(md pmsMetadata, history bool) map[string]any {
	key := strconv.FormatInt(int64(md.RatingKey), 10)
	out := map[string]any{"ratingKey": key, "key": "/library/metadata/" + key, "type": md.Type, "title": md.Title, "year": int64(md.Year)}
	if md.Type == "episode" {
		out["index"], out["parentIndex"] = int64(md.Index), int64(md.ParentIndex)
		out["grandparentTitle"] = md.GrandparentTitle
		if md.OriginallyAvailableAt != "" {
			out["originallyAvailableAt"] = md.OriginallyAvailableAt
		}
		if md.GrandparentRatingKey > 0 {
			gp := strconv.FormatInt(int64(md.GrandparentRatingKey), 10)
			out["grandparentKey"] = "/library/metadata/" + gp
			if !history {
				out["grandparentRatingKey"] = gp
			}
		}
	}
	if history {
		out["librarySectionID"] = "1"
		out["viewedAt"], out["accountID"], out["deviceID"] = int64(md.ViewedAt), int64(md.AccountID), 3
		return out
	}
	out["guid"] = md.GUID
	if len(md.GUIDs) > 0 {
		out["Guid"] = md.GUIDs
	}
	for name, v := range map[string]flexInt{"viewCount": md.ViewCount, "viewOffset": md.ViewOffset, "lastViewedAt": md.LastViewedAt} {
		if v != 0 {
			out[name] = int64(v)
		}
	}
	return out
}

// pmsPage fills a section result; an empty one has no Metadata key, as a
// real server answers an unknown guid.
func pmsPage(mc map[string]any, items []pmsMetadata) {
	mc["size"], mc["totalSize"], mc["offset"] = len(items), len(items), 0
	if len(items) == 0 {
		return
	}
	list := make([]map[string]any, len(items))
	for i, it := range items {
		list[i] = pmsWire(it, false)
	}
	mc["Metadata"] = list
}

type fakeView struct {
	id int64
	md pmsMetadata
}

type fakeCatalog struct {
	titles   map[core.RatingKey]core.Title
	external map[string]core.RatingKey // "source:id:type"
	aired    map[core.RatingKey][]core.RatingKey
}

func (c *fakeCatalog) StoredTitle(ctx context.Context, k core.RatingKey) (*core.Title, error) {
	return c.Get(ctx, k)
}

func (c *fakeCatalog) Get(_ context.Context, k core.RatingKey) (*core.Title, error) {
	t, ok := c.titles[k]
	if !ok {
		return nil, core.ErrNotFound
	}
	return &t, nil
}

func (c *fakeCatalog) AiredShowEpisodes(_ context.Context, shows []core.RatingKey) (map[core.RatingKey][]core.RatingKey, error) {
	out := map[core.RatingKey][]core.RatingKey{}
	for _, s := range shows {
		if eps, ok := c.aired[s]; ok {
			out[s] = eps
		}
	}
	return out, nil
}

func (c *fakeCatalog) ByExternalIDForType(_ context.Context, source, id string, typ core.MediaType) (*core.Title, error) {
	k, ok := c.external[source+":"+id+":"+string(typ)]
	if !ok {
		return nil, core.ErrNotFound
	}
	return c.Get(context.Background(), k)
}

// prefixSealer is a reversible stand-in for the config sealer.
type prefixSealer struct{}

func (prefixSealer) SealField(plain string, _ ...string) (string, error) {
	return "sealed:" + strings.Map(func(r rune) rune { return r + 1 }, plain), nil
}

func (prefixSealer) OpenField(stored string, _ ...string) (string, bool, error) {
	if !strings.HasPrefix(stored, "sealed:") {
		return "", false, errors.New("not sealed")
	}
	return strings.Map(func(r rune) rune { return r - 1 }, strings.TrimPrefix(stored, "sealed:")), false, nil
}

type pmsHarness struct {
	t       *testing.T
	ctx     context.Context
	clock   *lockedTime
	st      *state.State
	svc     *Servers
	guid    *memGUID
	catalog *fakeCatalog
}

const pmsViewer = 7

var (
	movieA   = core.MovieKey(11974)
	movieB   = core.MovieKey(603)
	movieC   = core.MovieKey(550)
	showS    = core.ShowKey(1399)
	episodeE = core.EpisodeKey(1399, 1, 2)
)

func newPMSHarness(t *testing.T) *pmsHarness {
	t.Helper()
	db := store.OpenTest(t)
	clock := &lockedTime{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	st := state.New(db, state.Options{Now: clock.Now})
	guid := &memGUID{forward: map[core.RatingKey]string{
		movieA: "plex://movie/a", movieB: "plex://movie/b", movieC: "plex://movie/c", episodeE: "plex://episode/e",
	}, reverse: map[string]core.RatingKey{}}
	cat := &fakeCatalog{titles: map[core.RatingKey]core.Title{
		movieA: {Key: movieA, Type: core.TypeMovie, Year: 1989, Title: "The 'Burbs"},
		movieB: {Key: movieB, Type: core.TypeMovie, Year: 1999, Title: "The Matrix"},
		movieC: {Key: movieC, Type: core.TypeMovie, Year: 1999, Title: "Fight Club"},
		showS:  {Key: showS, Type: core.TypeShow, Year: 2011, Title: "Thrones"},
	}, external: map[string]core.RatingKey{
		"imdb:tt0133093:movie": movieB,
		"tvdb:121361:show":     showS,
	}}
	svc, err := NewServers(ServersOptions{DB: db, State: st, Sealer: prefixSealer{}, GUID: guid, Catalog: cat, Now: clock.Now, HTTP: &http.Client{Timeout: 5 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	return &pmsHarness{t: t, ctx: context.Background(), clock: clock, st: st, svc: svc, guid: guid, catalog: cat}
}

// server starts a fake PMS whose items carry the given keys, adds it, and
// maps the owner account to the viewer with direction.
func (h *pmsHarness) server(machine string, keyBase int64, direction int) (*fakePMS, PMSServer) {
	h.t.Helper()
	f := newFakePMS(machine, h.clock.Now)
	g := func(ids ...string) []struct {
		ID string `json:"id"`
	} {
		out := make([]struct {
			ID string `json:"id"`
		}, len(ids))
		for i, id := range ids {
			out[i].ID = id
		}
		return out
	}
	f.addItem(pmsMetadata{RatingKey: flexInt(keyBase + 1), Type: "movie", Year: 1989, Title: "The 'Burbs", GUID: "plex://movie/a", GUIDs: g("imdb://tt0096734", "tmdb://11974")})
	f.addItem(pmsMetadata{RatingKey: flexInt(keyBase + 2), Type: "movie", Year: 1999, Title: "The Matrix", GUID: "plex://movie/b", GUIDs: g("imdb://tt0133093")})
	f.addItem(pmsMetadata{RatingKey: flexInt(keyBase + 3), Type: "movie", Title: "Home Video", GUID: "local://3"})
	f.addItem(pmsMetadata{RatingKey: flexInt(keyBase + 10), Type: "show", Year: 2011, Title: "Thrones", GUID: "plex://show/s", GUIDs: g("tvdb://121361")})
	f.addItem(pmsMetadata{RatingKey: flexInt(keyBase + 11), Type: "episode", Title: "The Kingsroad", GUID: "plex://episode/e",
		GUIDs: g("tmdb://63057", "tvdb://3436411"), GrandparentRatingKey: flexInt(keyBase + 10), ParentIndex: 1, Index: 2})
	srv := httptest.NewServer(f)
	h.t.Cleanup(srv.Close)
	added, err := h.svc.Add(h.ctx, machine, srv.URL, "owner-"+machine)
	if err != nil {
		h.t.Fatal(err)
	}
	if direction != 0 {
		if _, err := h.svc.MapAccount(h.ctx, added.ID, 1, PMSMappingInput{UserID: pmsViewer, Direction: direction, Interval: 5}); err != nil {
			h.t.Fatal(err)
		}
	}
	return f, added
}

// pass advances past every schedule and runs all due mappings once.
func (h *pmsHarness) pass() {
	h.clock.Add(10 * time.Minute)
	h.svc.RunOnce(h.ctx)
}

func (h *pmsHarness) localWatched(key core.RatingKey) bool {
	ok, _, err := h.svc.localWatch(h.ctx, pmsViewer, key)
	if err != nil {
		h.t.Fatal(err)
	}
	return ok
}

// TestPMSSyncNeverBounces is the echo invariant across two servers and both
// directions: a change reaches every other side exactly once and nothing
// ever comes back to where it started, however many passes run.
func TestPMSSyncNeverBounces(t *testing.T) {
	h := newPMSHarness(t)
	a, _ := h.server("server-a", 100, 3)
	b, _ := h.server("server-b", 500, 3)
	quiet := func(step string) {
		t.Helper()
		for i := 0; i < 4; i++ {
			h.pass()
		}
		if w := append(a.takeWrites(), b.takeWrites()...); len(w) != 0 {
			t.Fatalf("%s: writes kept flowing: %v", step, w)
		}
	}

	// Watched on A: Ether imports it, B gets one scrobble, A gets none.
	h.clock.Add(time.Minute)
	a.view(1, 101, h.clock.Now())
	h.pass() // A pulls; B is due too but runs on its own schedule
	h.pass()
	if !h.localWatched(movieA) {
		t.Fatal("view on A was not imported")
	}
	if w := a.takeWrites(); len(w) != 0 {
		t.Fatalf("import echoed back to its own server: %v", w)
	}
	if w := b.takeWrites(); len(w) != 1 || w[0] != "scrobble 1 501" {
		t.Fatalf("server B writes = %v, want one scrobble", w)
	}
	quiet("after A→Ether→B")

	// Unwatched in Ether: one unscrobble each, then silence (an unwatch
	// leaves no history to re-import).
	if err := h.st.Unscrobble(h.ctx, pmsViewer, movieA); err != nil {
		t.Fatal(err)
	}
	h.pass()
	h.pass()
	if got := append(a.takeWrites(), b.takeWrites()...); len(got) != 2 || got[0] != "unscrobble 1 101" || got[1] != "unscrobble 1 501" {
		t.Fatalf("unwatch writes = %v", got)
	}
	if a.watched(1, 101) || b.watched(1, 501) {
		t.Fatal("unwatch did not reach both servers")
	}
	quiet("after Ether unwatch")

	// Watched in Ether: one scrobble each. Both servers log that scrobble in
	// their history; it must not come back as a new view.
	if err := h.st.Scrobble(h.ctx, pmsViewer, movieB); err != nil {
		t.Fatal(err)
	}
	_, before, _ := h.svc.localWatch(h.ctx, pmsViewer, movieB)
	h.pass()
	h.pass()
	if got := append(a.takeWrites(), b.takeWrites()...); len(got) != 2 || got[0] != "scrobble 1 102" || got[1] != "scrobble 1 502" {
		t.Fatalf("Ether watch writes = %v", got)
	}
	quiet("after Ether watch")
	if _, after, _ := h.svc.localWatch(h.ctx, pmsViewer, movieB); after != before {
		t.Fatal("a server's echo of Ether's own scrobble was imported")
	}

	// An episode watched on B lands on A by show identity and numbering.
	b.view(1, 511, h.clock.Now())
	h.pass()
	h.pass()
	if !h.localWatched(episodeE) {
		t.Fatal("episode view on B was not imported")
	}
	if w := a.takeWrites(); len(w) != 1 || w[0] != "scrobble 1 111" {
		t.Fatalf("server A writes = %v, want the episode once", w)
	}
	quiet("after B→Ether→A episode")
}

// TestPMSHistoryCursorAndMatching covers incremental paging (including many
// views in one second across page boundaries), id-only matching, unmatched
// storage, other accounts' rows and newer-wins on import.
func TestPMSHistoryCursorAndMatching(t *testing.T) {
	h := newPMSHarness(t)
	a, srv := h.server("server-a", 100, 2)
	at := h.clock.Now().Add(time.Minute)
	// 260 views stamped with one second (a bulk mark), then later ones.
	for i := 0; i < 260; i++ {
		a.view(1, 101, at)
	}
	a.view(2, 102, at)                    // another account: not this viewer's
	a.view(1, 103, at.Add(time.Second))   // no identifiers: unmatched
	a.view(1, 102, at.Add(2*time.Second)) // IMDb only
	a.view(1, 111, at.Add(3*time.Second)) // episode via show TVDB + numbering
	h.clock.Add(2 * time.Minute)
	h.svc.RunOnce(h.ctx) // 5 pages × 100: the bulk second spans pages
	h.pass()
	for _, k := range []core.RatingKey{movieA, movieB, episodeE} {
		if !h.localWatched(k) {
			t.Fatalf("%v not imported", k)
		}
	}
	// History rows carry no ids: each distinct item is read once (101, 103,
	// 102, episode 111 and its show 110), not once per row.
	if a.metadataReads != 5 {
		t.Fatalf("metadata reads = %d for 263 history rows, want 5", a.metadataReads)
	}
	var cursor, skip int64
	if err := h.svc.db.QueryRow(`SELECT in_cursor,in_skip FROM plexwatch_pms_viewer WHERE server_id=?`, srv.ID).Scan(&cursor, &skip); err != nil {
		t.Fatal(err)
	}
	if cursor != at.Add(3*time.Second).Unix() || skip != 1 {
		t.Fatalf("cursor = %d/%d", cursor, skip)
	}
	un, err := h.svc.Unmatched(h.ctx, srv.ID, pmsViewer, "")
	if err != nil || len(un) != 1 || un[0].Ref != "103" || un[0].Reason != "no_match" || un[0].Title != "Home Video" {
		t.Fatalf("unmatched = %+v, %v", un, err)
	}
	// A late view in the cursor's own second is still read once.
	a.view(1, 101, at.Add(3*time.Second))
	before := len(a.requests)
	h.pass()
	if n := len(a.requests) - before; n != 1 {
		t.Fatalf("a pass made %d requests, want one history page", n)
	}
	if err := h.svc.db.QueryRow(`SELECT in_skip FROM plexwatch_pms_viewer WHERE server_id=?`, srv.ID).Scan(&skip); err != nil || skip != 2 {
		t.Fatalf("skip = %d, %v", skip, err)
	}

	// Newer wins: unwatched in Ether after a PMS view, an older view does
	// not re-mark it.
	h.clock.Add(time.Minute)
	if err := h.st.Unscrobble(h.ctx, pmsViewer, movieB); err != nil {
		t.Fatal(err)
	}
	a.view(1, 102, at.Add(10*time.Second)) // after the cursor, before the unwatch
	h.pass()
	if h.localWatched(movieB) {
		t.Fatal("an older PMS view overrode a newer Ether unwatch")
	}
}

// TestPMSRateLimitAndNewerServer covers Retry-After for every mapping of a
// server, unmatched sends, and not unscrobbling a server that watched later.
func TestPMSRateLimitAndNewerServer(t *testing.T) {
	h := newPMSHarness(t)
	a, srv := h.server("server-a", 100, 3)
	if _, err := h.svc.MapAccount(h.ctx, srv.ID, 2, PMSMappingInput{UserID: 8, Direction: pmsSend, Interval: 5}); !errors.Is(err, ErrPMSNeedsToken) {
		t.Fatalf("send for another account without its token: %v", err)
	}
	if _, err := h.svc.MapAccount(h.ctx, srv.ID, 2, PMSMappingInput{UserID: 8, Direction: pmsReceive, Interval: 5}); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.limitFor = 1
	a.mu.Unlock()
	h.pass()
	var allowed []int64
	rows, err := h.svc.db.Query(`SELECT next_allowed FROM plexwatch_pms_viewer WHERE server_id=?`, srv.ID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n int64
		_ = rows.Scan(&n)
		allowed = append(allowed, n)
	}
	rows.Close()
	limit := h.clock.Now().Add(2 * time.Minute).UnixNano()
	if len(allowed) != 2 || allowed[0] < limit || allowed[1] < limit {
		t.Fatalf("Retry-After not applied to every mapping: %v (want ≥ %d)", allowed, limit)
	}
	before := len(a.requests)
	h.clock.Add(time.Minute)
	h.svc.RunOnce(h.ctx)
	if len(a.requests) != before {
		t.Fatal("contacted a server inside its Retry-After")
	}
	got, _ := h.svc.Server(h.ctx, srv.ID)
	if got.Viewers[0].Problem != "rate_limited" && got.Viewers[1].Problem != "rate_limited" {
		t.Fatalf("problem not reported: %+v", got.Viewers)
	}

	// A title with no Plex identity is recorded, not guessed.
	h.guid.mu.Lock()
	delete(h.guid.forward, movieC)
	h.guid.mu.Unlock()
	if err := h.st.Scrobble(h.ctx, pmsViewer, movieC); err != nil {
		t.Fatal(err)
	}
	// Ether watched, the server later watched again, then Ether unwatched
	// before syncing: the server's later view wins, nothing is unscrobbled.
	if err := h.st.Scrobble(h.ctx, pmsViewer, movieA); err != nil {
		t.Fatal(err)
	}
	h.pass()
	h.pass()
	if w := a.takeWrites(); len(w) != 1 || w[0] != "scrobble 1 101" {
		t.Fatalf("writes = %v", w)
	}
	un, _ := h.svc.Unmatched(h.ctx, srv.ID, pmsViewer, "")
	if len(un) != 1 || un[0].Direction != "out" || un[0].Reason != "no_plex_id" || un[0].Title != "Fight Club" {
		t.Fatalf("unmatched = %+v", un)
	}
	if err := h.st.Unscrobble(h.ctx, pmsViewer, movieA); err != nil {
		t.Fatal(err)
	}
	h.clock.Add(time.Minute)
	a.mu.Lock()
	a.stateLocked(1, 101).LastViewedAt = flexInt(h.clock.Now().Add(time.Hour).Unix())
	a.mu.Unlock()
	h.pass()
	if w := a.takeWrites(); len(w) != 0 {
		t.Fatalf("unscrobbled a server whose view is newer: %v", w)
	}
}

// TestPMSServerValidation: tokens are sealed and checked against the server.
func TestPMSServerValidation(t *testing.T) {
	h := newPMSHarness(t)
	_, srv := h.server("server-a", 100, 0)
	if srv.SharesUplink {
		t.Fatal("new Plex links must default to a separate uplink")
	}
	if updated, err := h.svc.SetSharesUplink(h.ctx, srv.ID, true); err != nil || !updated.SharesUplink {
		t.Fatalf("enable shared uplink: shared=%v, err=%v", updated.SharesUplink, err)
	}
	if links, err := h.svc.LinkedServers(h.ctx); err != nil || len(links) != 1 || !links[0].SharesUplink {
		t.Fatalf("the shared-uplink setting did not reach the linked server reader: %v", err)
	}
	var stored string
	if err := h.svc.db.QueryRow(`SELECT token FROM plexwatch_pms WHERE id=?`, srv.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "owner-server-a") || !strings.HasPrefix(stored, "sealed:") {
		t.Fatalf("token stored as %q", stored)
	}
	if _, err := h.svc.Add(h.ctx, "dup", srv.URL, "owner-server-a"); !errors.Is(err, ErrPMSDuplicate) {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := h.svc.Add(h.ctx, "bad", srv.URL, "wrong"); !errors.Is(err, ErrPMSToken) {
		t.Fatalf("bad token: %v", err)
	}
	if _, err := h.svc.Update(h.ctx, srv.ID, "Renamed", srv.URL, ""); err != nil {
		t.Fatalf("update keeping token: %v", err)
	}
	if _, err := h.svc.Update(h.ctx, srv.ID, "Moved", "https://plex.example.test", ""); !errors.Is(err, ErrPMSAddressNeedsToken) {
		t.Fatalf("update address without token: %v", err)
	}
	accts, err := h.svc.Accounts(h.ctx, srv.ID)
	if err != nil || len(accts) != 2 { // the unnamed id 0 row is not a person
		t.Fatalf("accounts = %+v, %v", accts, err)
	}
	for _, a := range accts {
		if a.Owner != (a.ID == 1) {
			t.Fatalf("owner flag wrong: %+v", a)
		}
	}
}

func TestPMSGlobalSwitchPausesSchedulerAndManualSync(t *testing.T) {
	h := newPMSHarness(t)
	f, srv := h.server("global-switch", 100, 3)
	enabled := false
	h.svc.enabled = func() bool { return enabled }
	before, err := h.svc.Server(h.ctx, srv.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.requests = nil
	f.mu.Unlock()
	h.pass()
	if _, err := h.svc.SyncNow(h.ctx, srv.ID); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	requests := len(f.requests)
	f.mu.Unlock()
	if requests != 0 {
		t.Fatalf("disabled sync made %d requests", requests)
	}
	after, err := h.svc.Server(h.ctx, srv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Viewers) != len(before.Viewers) || after.Viewers[0] != before.Viewers[0] {
		t.Fatal("pausing sync changed mappings or cursors")
	}
	enabled = true
	h.pass()
	f.mu.Lock()
	requests = len(f.requests)
	f.mu.Unlock()
	if requests == 0 {
		t.Fatal("re-enabling did not resume sync")
	}
}

func TestPMSFullHistoryBackfill(t *testing.T) {
	h := newPMSHarness(t)
	movieD := core.MovieKey(680)
	h.guid.forward[movieD] = "plex://movie/d"
	h.catalog.titles[movieD] = core.Title{Key: movieD, Type: core.TypeMovie, Title: "Pulp Fiction"}

	// Seed pre-existing Ether state days before any server mapping is enabled:
	// - movieB watched then unwatched locally 5 days ago (newer than PMS's 25d view)
	// - movieC in progress locally 4 days ago (25m into 120m)
	// - movieD in progress locally 10 days ago (15m into 120m)
	start := h.clock.Now()
	h.clock.Add(-10 * 24 * time.Hour)
	if err := h.st.Progress(h.ctx, pmsViewer, movieD, 15*time.Minute, 2*time.Hour, "stopped"); err != nil {
		t.Fatal(err)
	}
	h.clock.Add(5 * 24 * time.Hour) // start - 5d
	if err := h.st.Scrobble(h.ctx, pmsViewer, movieB); err != nil {
		t.Fatal(err)
	}
	if err := h.st.Unscrobble(h.ctx, pmsViewer, movieB); err != nil {
		t.Fatal(err)
	}
	h.clock.Add(24 * time.Hour) // start - 4d
	if err := h.st.Progress(h.ctx, pmsViewer, movieC, 25*time.Minute, 2*time.Hour, "stopped"); err != nil {
		t.Fatal(err)
	}
	h.clock.Add(4 * 24 * time.Hour) // back to start

	a, srvA := h.server("server-a", 100, 0)
	// 520 old views on movieA + episodeE + unmatched 103 + older movieB view:
	// spans two passes (5 × 100 = 500 per pass) and tests newer-wins.
	oldBase := start.Add(-30 * 24 * time.Hour)
	for i := 0; i < 520; i++ {
		a.view(1, 101, oldBase.Add(time.Duration(i)*time.Second))
	}
	a.view(1, 102, start.Add(-25*24*time.Hour)) // older than Ether's -5d unwatch
	a.view(1, 111, start.Add(-20*24*time.Hour)) // episode
	a.view(1, 103, start.Add(-15*24*time.Hour)) // unmatched

	// Map with receiving only at 60m interval: direction guards hold and
	// incremental sync ignores history older than now-5m.
	if _, err := h.svc.MapAccount(h.ctx, srvA.ID, 1, PMSMappingInput{UserID: pmsViewer, Direction: pmsReceive, Interval: 60}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.BackfillOut(h.ctx, srvA.ID, 1); !errors.Is(err, ErrSendingOff) {
		t.Fatalf("BackfillOut with sending off = %v, want ErrSendingOff", err)
	}
	h.pass()
	if h.localWatched(movieA) || h.localWatched(episodeE) {
		t.Fatal("regular pass imported pre-mapping history")
	}

	prev, err := h.svc.BackfillPreview(h.ctx, srvA.ID, 1)
	if err != nil || !prev.RemoteKnown || prev.RemoteViews != 523 || prev.LocalWatched != 0 || prev.LocalInProgress != 2 {
		t.Fatalf("preview = %+v, %v", prev, err)
	}

	// Starting BackfillIn does zero network work on the request path and is
	// idempotent when pressed twice before or during paging.
	a.mu.Lock()
	reqBefore := len(a.requests)
	a.mu.Unlock()
	got, err := h.svc.BackfillIn(h.ctx, srvA.ID, 1)
	if err != nil || !got.Viewers[0].InBackfill.Running {
		t.Fatalf("BackfillIn = %+v, %v", got, err)
	}
	a.mu.Lock()
	reqAfter := len(a.requests)
	a.mu.Unlock()
	if reqAfter != reqBefore {
		t.Fatalf("BackfillIn made %d requests on the request path", reqAfter-reqBefore)
	}
	if got2, err := h.svc.BackfillIn(h.ctx, srvA.ID, 1); err != nil || !got2.Viewers[0].InBackfill.Running {
		t.Fatalf("second BackfillIn = %+v, %v", got2, err)
	}

	// Pass 1 processes 500 rows (5 pages × 100) and reports progress.
	h.svc.RunOnce(h.ctx)
	got, err = h.svc.Server(h.ctx, srvA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bf := got.Viewers[0].InBackfill; !bf.Running || bf.Processed != 500 || bf.Total != 523 || bf.DoneAt != 0 {
		t.Fatalf("after pass 1 InBackfill = %+v", bf)
	}
	// Pressing BackfillIn mid-run must not reset the 500-row progress.
	if got, err = h.svc.BackfillIn(h.ctx, srvA.ID, 1); err != nil || got.Viewers[0].InBackfill.Processed != 500 {
		t.Fatalf("mid-run BackfillIn reset progress: %+v, %v", got, err)
	}

	// Pass 2 runs after pmsCatchUp (1m, not the 60m interval) and finishes.
	h.clock.Add(pmsCatchUp)
	h.svc.RunOnce(h.ctx)
	got, err = h.svc.Server(h.ctx, srvA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bf := got.Viewers[0].InBackfill; bf.Running || bf.Processed != 523 || bf.Total != 523 || bf.DoneAt == 0 {
		t.Fatalf("after pass 2 InBackfill = %+v", bf)
	}
	if !h.localWatched(movieA) || !h.localWatched(episodeE) {
		t.Fatal("full read did not import older matched history")
	}
	if h.localWatched(movieB) {
		t.Fatal("older PMS view overwrote newer Ether unwatch")
	}
	un, err := h.svc.Unmatched(h.ctx, srvA.ID, pmsViewer, "")
	if err != nil || len(un) != 1 || un[0].Ref != "103" {
		t.Fatalf("unmatched after full read = %+v, %v", un, err)
	}

	// Repeating full read after completion does not increment view_count.
	var countBefore int
	if err := h.svc.db.QueryRow(`SELECT view_count FROM state_watch WHERE user_id=? AND rating_key=?`, pmsViewer, int64(movieA)).Scan(&countBefore); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.BackfillIn(h.ctx, srvA.ID, 1); err != nil {
		t.Fatal(err)
	}
	h.svc.RunOnce(h.ctx)
	h.clock.Add(pmsCatchUp)
	h.svc.RunOnce(h.ctx)
	var countAfter int
	if err := h.svc.db.QueryRow(`SELECT view_count FROM state_watch WHERE user_id=? AND rating_key=?`, pmsViewer, int64(movieA)).Scan(&countAfter); err != nil {
		t.Fatal(err)
	}
	if countAfter != countBefore {
		t.Fatalf("repeating full read bumped view_count from %d to %d", countBefore, countAfter)
	}

	// Server B: test full send of old watched and in-progress rows, preserving
	// newer PMS state and not duplicating on repeat.
	b, srvB := h.server("server-b", 500, 0)
	b.addItem(pmsMetadata{RatingKey: 504, Type: "movie", Year: 1999, Title: "Fight Club", GUID: "plex://movie/c"})
	b.addItem(pmsMetadata{RatingKey: 505, Type: "movie", Title: "Pulp Fiction", GUID: "plex://movie/d"})
	// On B, movieA was watched and then unscrobbled 1 hour ago (newer than
	// Ether's imported -30d watch mark), and movieD was finished 1 hour ago
	// (newer/higher than Ether's -10d 15m progress).
	b.view(1, 501, h.clock.Now().Add(-time.Hour))
	b.mu.Lock()
	b.stateLocked(1, 501).ViewCount = 0 // unscrobbled on B with LastViewedAt = now-1h
	b.mu.Unlock()
	b.view(1, 505, h.clock.Now().Add(-time.Hour))

	if _, err := h.svc.MapAccount(h.ctx, srvB.ID, 1, PMSMappingInput{UserID: pmsViewer, Direction: pmsSend, Interval: 60}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.BackfillIn(h.ctx, srvB.ID, 1); !errors.Is(err, ErrReceivingOff) {
		t.Fatalf("BackfillIn with receiving off = %v, want ErrReceivingOff", err)
	}
	// Regular pass sends nothing from before out_baseline.
	h.pass()
	if w := b.takeWrites(); len(w) != 0 {
		t.Fatalf("regular pass sent pre-baseline rows: %v", w)
	}

	prevB, err := h.svc.BackfillPreview(h.ctx, srvB.ID, 1)
	if err != nil || prevB.LocalWatched != 2 || prevB.LocalInProgress != 2 {
		t.Fatalf("server B preview = %+v, %v", prevB, err)
	}

	gotB, err := h.svc.BackfillOut(h.ctx, srvB.ID, 1)
	if err != nil || !gotB.Viewers[0].OutBackfill.Running {
		t.Fatalf("BackfillOut = %+v, %v", gotB, err)
	}
	if w := b.takeWrites(); len(w) != 0 {
		t.Fatalf("BackfillOut wrote on request path: %v", w)
	}

	h.svc.RunOnce(h.ctx)
	gotB, err = h.svc.Server(h.ctx, srvB.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bf := gotB.Viewers[0].OutBackfill; bf.Running || bf.Processed != 4 || bf.Total != 4 || bf.DoneAt == 0 {
		t.Fatalf("OutBackfill = %+v", bf)
	}
	// Expect episodeE (511) scrobbled and movieC (504) progress sent;
	// movieA (501, newer unwatched on B) and movieD (505, watched on B) untouched.
	writes := b.takeWrites()
	sort.Strings(writes)
	if len(writes) != 2 || writes[0] != "progress 1 504" || writes[1] != "scrobble 1 511" {
		t.Fatalf("BackfillOut writes = %v, want [progress 1 504 scrobble 1 511]", writes)
	}
	if b.watched(1, 501) {
		t.Fatal("older Ether watch mark overwrote newer PMS unwatch")
	}
	if !b.watched(1, 505) {
		t.Fatal("older Ether progress overwrote watched PMS item")
	}

	// Repeating full send does not duplicate any writes.
	if _, err := h.svc.BackfillOut(h.ctx, srvB.ID, 1); err != nil {
		t.Fatal(err)
	}
	h.svc.RunOnce(h.ctx)
	if w := b.takeWrites(); len(w) != 0 {
		t.Fatalf("repeated BackfillOut duplicated writes: %v", w)
	}
}

func TestPMSStepAsideSyncAndToggle(t *testing.T) {
	h := newPMSHarness(t)
	f, srv := h.server("step-aside", 100, 0)
	if srv.StepAside {
		t.Fatal("stepAside must default to false")
	}
	if !h.svc.Held().Empty() {
		t.Fatal("held snapshot must be empty when stepAside is off")
	}

	updated, err := h.svc.SetStepAside(h.ctx, srv.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if !updated.StepAside {
		t.Fatal("stepAside did not persist as true")
	}
	if f.metadataReads != 0 {
		t.Fatalf("section sync made %d per-item metadata reads, want 0", f.metadataReads)
	}
	snap := h.svc.Held()
	if !snap.HasMovie(movieA) || !snap.HasMovie(movieB) || snap.HasMovie(movieC) {
		t.Fatalf("unexpected held movies: %+v", snap.Movies)
	}
	if !snap.HasEpisode(episodeE) || !snap.HasShowEpisodes(showS) {
		t.Fatalf("expected show %v and episode %v held: %+v", showS, episodeE, snap.Shows)
	}
	if got := snap.Shows[showS].Seasons[1]; len(got) != 1 || got[0] != 2 {
		t.Fatalf("season episodes = %v, want [2]", got)
	}

	// Scheduled cadence picks up newly added episodes on the PMS.
	ep3 := core.EpisodeKey(1399, 1, 3)
	f.addItem(pmsMetadata{
		RatingKey:            112,
		Type:                 "episode",
		Title:                "Lord Snow",
		GUID:                 "plex://episode/e3",
		GrandparentRatingKey: 110,
		ParentIndex:          1,
		Index:                3,
	})
	h.clock.Add(12 * time.Minute)
	h.svc.RunOnce(h.ctx)
	snap = h.svc.Held()
	if !snap.HasEpisode(ep3) {
		t.Fatalf("scheduled pass did not add %v", ep3)
	}

	// Turning step-aside off immediately clears the in-memory and stored sets.
	updated, err = h.svc.SetStepAside(h.ctx, srv.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if updated.StepAside || !h.svc.Held().Empty() {
		t.Fatalf("stepAside not cleared: srv=%+v held=%+v", updated, h.svc.Held())
	}
}

func TestSendOnlyResumeFollowsReplacedPMSItem(t *testing.T) {
	h := newPMSHarness(t)
	pms, _ := h.server("replacement", 100, pmsSend)
	play := func(offset time.Duration) {
		t.Helper()
		h.clock.Add(time.Minute)
		if err := h.st.Progress(h.ctx, pmsViewer, movieA, offset, 90*time.Minute, "stopped"); err != nil {
			t.Fatal(err)
		}
		h.pass()
	}
	play(10 * time.Minute)
	pms.takeWrites()
	pms.mu.Lock()
	replacement := pms.items[101]
	delete(pms.items, 101)
	replacement.RatingKey = 901
	pms.items[901] = replacement
	pms.mu.Unlock()

	play(20 * time.Minute)
	pms.mu.Lock()
	got := pms.stateLocked(1, 901).ViewOffset
	pms.mu.Unlock()
	if int64(got) != (20 * time.Minute).Milliseconds() {
		t.Fatalf("replacement has resume %d ms, want 1200000 ms", got)
	}
}

func TestPMSBackfillInclusiveViewedAtDoesNotStall(t *testing.T) {
	h := newPMSHarness(t)
	pms, srv := h.server("inclusive", 100, 0)
	pms.mu.Lock()
	pms.inclusiveAt = true
	pms.mu.Unlock()

	// Reproduce a bulk-watched show (>100 rows at one second, followed by rows at
	// the next second) on a PMS that treats viewedAt>= inclusively.
	base := h.clock.Now().Add(-30 * 24 * time.Hour).Truncate(time.Second)
	for i := 0; i < 135; i++ {
		pms.view(1, 102, base)
	}
	for i := 0; i < 78; i++ {
		pms.view(1, 102, base.Add(time.Second))
	}
	pms.view(1, 101, base.Add(2*time.Second))

	if _, err := h.svc.MapAccount(h.ctx, srv.ID, 1, PMSMappingInput{UserID: pmsViewer, Direction: pmsReceive, Interval: 60}); err != nil {
		t.Fatal(err)
	}
	// Seed the exact stuck cursor state: in_cursor = base+1s, in_skip = 13.
	if _, err := h.svc.db.ExecContext(h.ctx, `UPDATE plexwatch_pms_viewer SET in_cursor=?, in_skip=13, in_backfill=1, in_backfill_read=148, in_backfill_total=214, next_run=0 WHERE server_id=? AND account_id=1`,
		base.Add(time.Second).Unix(), srv.ID); err != nil {
		t.Fatal(err)
	}

	h.svc.RunOnce(h.ctx)
	got, err := h.svc.Server(h.ctx, srv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bf := got.Viewers[0].InBackfill; bf.Running || bf.DoneAt == 0 {
		t.Fatalf("backfill stalled on inclusive viewedAt>=: %+v", bf)
	}
	if !h.localWatched(movieA) {
		t.Fatal("movieA after bulk-watched second was not imported")
	}
}

func TestPMSBackfillInclusiveViewedAtKeepsSavedBoundary(t *testing.T) {
	h := newPMSHarness(t)
	pms, srv := h.server("inclusive-boundary", 100, pmsReceive)
	base := h.clock.Now().Add(-30 * 24 * time.Hour).Truncate(time.Second)
	cursor := base.Add(time.Second)
	pms.mu.Lock()
	pms.inclusiveAt = true
	for range 135 {
		pms.viewLocked(1, 102, base)
	}
	for range 13 {
		pms.viewLocked(1, 102, cursor)
	}
	boundary := "key:/status/sessions/history/" + strconv.FormatInt(pms.nextHist, 10)
	for range 120 {
		pms.viewLocked(1, 101, cursor)
	}
	pms.viewLocked(1, 111, cursor.Add(time.Second))
	pms.mu.Unlock()

	if _, err := h.svc.db.ExecContext(h.ctx, `UPDATE plexwatch_pms_viewer
		SET in_cursor=?, in_skip=13, in_boundary=?, in_backfill=1, in_backfill_read=148, next_run=0
		WHERE server_id=? AND account_id=1`, cursor.Unix(), boundary, srv.ID); err != nil {
		t.Fatal(err)
	}
	h.svc.RunOnce(h.ctx)
	got, err := h.svc.Server(h.ctx, srv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bf := got.Viewers[0].InBackfill; bf.Running || bf.DoneAt == 0 || bf.Processed != 269 {
		t.Fatalf("backfill did not complete across the saved boundary: %+v", bf)
	}
	if h.localWatched(movieB) || !h.localWatched(movieA) || !h.localWatched(episodeE) {
		t.Fatal("backfill replayed acknowledged views or skipped new views across the boundary")
	}
}
