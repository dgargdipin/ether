package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// rdLookupRow is one torrent on a fake Real-Debrid account.
type rdLookupRow struct{ id, hash, status string }

// rdLookupAccount is a fake Real-Debrid account of rows, newest first. It answers
// the recent page (limit=100, no offset), paged reads with X-Total-Count,
// adds, info, file selection, deletes and unrestrict, and logs each request.
type rdLookupAccount struct {
	t        *testing.T
	mu       sync.Mutex
	rows     []rdLookupRow
	log      []string
	selected map[string]bool
	// hold, when set, runs before a list reply is written ("recent" or
	// "<offset>/<limit>"), outside the lock.
	hold func(kind string)
	// total, when set, overrides X-Total-Count for paged reads by call
	// number among them.
	total func(call, real int) int
	paged int
	// noTotal leaves X-Total-Count off the recent page; recentTotal, when
	// set, replaces it there.
	noTotal     bool
	recentTotal int
	// failDelete answers deletes of these ids with 503.
	failDelete map[string]bool
	// pack marks downloaded ids that hold episodes 1 and 2 with only
	// episode 1 selected.
	pack map[string]bool
	// status answers list requests of these kinds with an HTTP status.
	status map[string]int
}

// rdRowHash is the info hash of row i (from 0) of a fake account.
func rdRowHash(i int) string { return fmt.Sprintf("%040x", i+1) }

func newRDAccount(t *testing.T, n int) *rdLookupAccount {
	a := &rdLookupAccount{t: t, selected: map[string]bool{}}
	for i := range n {
		a.rows = append(a.rows, rdLookupRow{id: fmt.Sprintf("R%d", i), hash: rdRowHash(i), status: "downloaded"})
	}
	return a
}

func (a *rdLookupAccount) start() *realDebrid { return a.startAt(nil) }

func (a *rdLookupAccount) startAt(now func() time.Time) *realDebrid {
	srv := httptest.NewServer(http.HandlerFunc(a.serve))
	a.t.Cleanup(srv.Close)
	opts := fastOpts(srv.URL)
	opts.Now = now
	return newRealDebrid(testKey, opts)
}

func (a *rdLookupAccount) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/torrents":
		a.list(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/torrents/addMagnet":
		_ = r.ParseForm()
		m := r.PostForm.Get("magnet")
		hash := strings.ToLower(m[strings.Index(m, "btih:")+5:][:40])
		a.mu.Lock()
		a.log = append(a.log, "add")
		a.rows = append([]rdLookupRow{{id: "NEW", hash: hash, status: "waiting_files_selection"}}, a.rows...)
		a.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":"NEW","uri":"x"}`)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/torrents/info/"):
		id := strings.TrimPrefix(r.URL.Path, "/torrents/info/")
		a.mu.Lock()
		a.log = append(a.log, "info "+id)
		var row rdLookupRow
		for _, it := range a.rows {
			if it.id == id {
				row = it
			}
		}
		if a.selected[id] {
			row.status = "downloaded"
		}
		a.mu.Unlock()
		if row.id == "" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"unknown_ressource","error_code":7}`)
			return
		}
		if a.pack[id] {
			fmt.Fprintf(w, `{"id":%q,"hash":%q,"status":"downloaded","files":[{"id":1,"path":"/Show.S01/Show.S01E01.1080p.mkv","bytes":2000000000,"selected":1},{"id":2,"path":"/Show.S01/Show.S01E02.1080p.mkv","bytes":2000000000,"selected":0}],"links":["https://rd.example/d/%s"]}`, id, row.hash, id)
			return
		}
		sel := 1
		links := fmt.Sprintf(`["https://rd.example/d/%s"]`, id)
		if row.status == "waiting_files_selection" {
			sel, links = 0, `[]`
		}
		fmt.Fprintf(w, `{"id":%q,"hash":%q,"status":%q,"files":[{"id":1,"path":"/Movie.2024.1080p.mkv","bytes":4000000000,"selected":%d}],"links":%s}`, id, row.hash, row.status, sel, links)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/torrents/selectFiles/"):
		a.mu.Lock()
		a.selected[strings.TrimPrefix(r.URL.Path, "/torrents/selectFiles/")] = true
		a.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/torrents/delete/"):
		id := strings.TrimPrefix(r.URL.Path, "/torrents/delete/")
		a.mu.Lock()
		a.log = append(a.log, "delete "+id)
		if a.failDelete[id] {
			a.mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		for i, it := range a.rows {
			if it.id == id {
				a.rows = append(a.rows[:i:i], a.rows[i+1:]...)
				break
			}
		}
		a.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && r.URL.Path == "/unrestrict/link":
		fmt.Fprint(w, `{"download":"https://cdn.example/Movie.mkv","filesize":4000000000}`)
	default:
		a.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	}
}

func (a *rdLookupAccount) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	kind := fmt.Sprintf("%d/%d", offset, limit)
	if !q.Has("offset") && limit == 100 {
		kind = "recent"
	}
	a.mu.Lock()
	a.log = append(a.log, kind)
	total := len(a.rows)
	if kind != "recent" {
		if a.total != nil {
			total = a.total(a.paged, total)
		}
		a.paged++
	}
	from, to := min(offset, len(a.rows)), min(len(a.rows), offset+limit)
	rows := make([]map[string]string, 0, to-from)
	for _, it := range a.rows[from:to] {
		rows = append(rows, map[string]string{"id": it.id, "hash": strings.ToUpper(it.hash), "status": it.status})
	}
	if kind == "recent" && a.recentTotal != 0 {
		total = a.recentTotal
	}
	hold, noTotal := a.hold, a.noTotal && kind == "recent"
	a.mu.Unlock()
	if hold != nil {
		hold(kind)
	}
	if st := a.status[kind]; st != 0 {
		w.WriteHeader(st)
		return
	}
	if !noTotal {
		w.Header().Set("X-Total-Count", strconv.Itoa(total))
	}
	_ = json.NewEncoder(w).Encode(rows)
}

func (a *rdLookupAccount) requests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.log...)
}

func (a *rdLookupAccount) reset() {
	a.mu.Lock()
	a.log = nil
	a.mu.Unlock()
}

func (a *rdLookupAccount) count(kind string) int {
	n := 0
	for _, k := range a.requests() {
		if k == kind {
			n++
		}
	}
	return n
}

func wantRequests(t *testing.T, a *rdLookupAccount, want ...string) {
	t.Helper()
	if got := a.requests(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("requests %v, want %v", got, want)
	}
}

// A Play of a torrent the account already holds beyond its 100 most recent
// rows uses that torrent and sends no add: at row 101 (one full page) and
// at row 6,000 (two pages and the first row read again).
func TestRealDebridFindBeyondRecentPageSendsNoAdd(t *testing.T) {
	for _, tc := range []struct {
		row, rows int
		want      []string
	}{
		{row: 100, rows: 150, want: []string{"recent", "0/5000"}},
		{row: 5999, rows: 7000, want: []string{"recent", "0/5000", "4999/5000", "0/1"}},
	} {
		t.Run(strconv.Itoa(tc.row+1), func(t *testing.T) {
			now := time.Unix(1_800_000_000, 0)
			a := newRDAccount(t, tc.rows)
			rd := a.start()
			svc := refusalService(t, rd, nil, true, &now)
			hash := rdRowHash(tc.row)
			rel := core.Release{ID: "r1", Name: "Movie.2024.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: hash}
			b, err := svc.Acquire(t.Context(), rel)
			if err != nil {
				t.Fatal(err)
			}
			if a.count("add") != 0 {
				t.Fatalf("held torrent added again: %v", a.requests())
			}
			if p, _ := DecodePayload(b); p.TorrentID != fmt.Sprintf("R%d", tc.row) {
				t.Fatalf("payload torrent %q, want R%d", p.TorrentID, tc.row)
			}
			var lists []string
			for _, k := range a.requests() {
				if k == "recent" || strings.Contains(k, "/") {
					lists = append(lists, k)
				}
			}
			if strings.Join(lists, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("list requests %v, want %v", lists, tc.want)
			}
		})
	}
}

// An account the recent page shows in full is not read again: a miss costs
// the one request it costs today.
func TestRealDebridFindSmallAccountMakesNoFullRead(t *testing.T) {
	a := newRDAccount(t, 99)
	rd := a.start()
	if id, err := rd.Find(t.Context(), rdRowHash(500)); err != nil || id != "" {
		t.Fatalf("find %q %v", id, err)
	}
	if id, err := rd.Find(t.Context(), rdRowHash(98)); err != nil || id != "R98" {
		t.Fatalf("find %q %v", id, err)
	}
	wantRequests(t, a, "recent")
}

// A pending copy on the recent page still lets the whole list find a
// downloaded copy.
func TestRealDebridFindFullListPrefersDownloaded(t *testing.T) {
	a := newRDAccount(t, 300)
	hash := rdRowHash(250)
	a.rows[20] = rdLookupRow{id: "PENDING", hash: hash, status: "downloading"}
	rd := a.start()
	if id, err := rd.Find(t.Context(), hash); err != nil || id != "R250" {
		t.Fatalf("find %q %v, want the downloaded row", id, err)
	}
}

// Concurrent misses on one account share one full read.
func TestRealDebridFindConcurrentCallersShareOneFullRead(t *testing.T) {
	a := newRDAccount(t, 300)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	a.hold = func(kind string) {
		if kind == "0/5000" {
			once.Do(func() { close(started) })
			<-release
		}
	}
	rd := a.start() // its server closes after release
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	const callers = 8
	type result struct {
		id  string
		err error
	}
	results := make(chan result, callers)
	find := func(row int) {
		id, err := rd.Find(t.Context(), rdRowHash(row))
		results <- result{id, err}
	}
	go find(100)
	select {
	case <-started:
	case r := <-results:
		t.Fatalf("first caller ended without a full read: %q %v, requests %v", r.id, r.err, a.requests())
	}
	for i := 1; i < callers; i++ {
		go find(100 + i)
	}
	close(release)
	got := map[string]bool{}
	for range callers {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		got[r.id] = true
	}
	for i := range callers {
		if !got[fmt.Sprintf("R%d", 100+i)] {
			t.Fatalf("results %v miss R%d", got, 100+i)
		}
	}
	if n := a.count("0/5000"); n != 1 || a.count("recent") != 1 {
		t.Fatalf("requests %v: want one recent page and one full read", a.requests())
	}
}

// The caller that started the full read giving up does not end the read
// for the others.
func TestRealDebridFindCancelledFirstCallerDoesNotFailOthers(t *testing.T) {
	a := newRDAccount(t, 300)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	a.hold = func(kind string) {
		if kind == "0/5000" {
			once.Do(func() { close(started) })
			<-release
		}
	}
	rd := a.start() // its server closes after release
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	first, cancel := context.WithCancel(t.Context())
	firstErr := make(chan error, 1)
	go func() {
		_, err := rd.Find(first, rdRowHash(100))
		firstErr <- err
	}()
	select {
	case <-started:
	case err := <-firstErr:
		t.Fatalf("first caller ended without a full read: %v, requests %v", err, a.requests())
	}
	second := make(chan string, 1)
	go func() {
		id, err := rd.Find(t.Context(), rdRowHash(200))
		if err != nil {
			t.Error(err)
		}
		second <- id
	}()
	cancel()
	if err := <-firstErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller: %v", err)
	}
	close(release)
	if id := <-second; id != "R200" {
		t.Fatalf("second caller %q", id)
	}
	if a.count("0/5000") != 1 {
		t.Fatalf("requests %v", a.requests())
	}
}

// A full read that does not add up fails the lookup like a listing error:
// nothing is added, the account's error is reported, and another account
// can still serve the release.
func TestRealDebridFindIncompleteFullReadIsNotAbsence(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	shift := func(call, real int) int {
		if call == 1 {
			return real + 1 // a torrent added between the pages
		}
		return real
	}
	a := newRDAccount(t, 7000)
	a.total = shift
	rd := a.start()
	hash := rdRowHash(9000) // on no page: the full read decides
	if id, err := rd.Find(t.Context(), hash); !errors.Is(err, ErrListIncomplete) || id != "" {
		t.Fatalf("find %q %v, want an incomplete list", id, err)
	}

	a = newRDAccount(t, 7000)
	a.total = shift
	rd = a.start()
	svc := refusalService(t, rd, nil, true, &now)
	rel := core.Release{ID: "r1", Name: "Movie.2024.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: hash}
	_, err := svc.Acquire(t.Context(), rel)
	if !errors.Is(err, ErrListIncomplete) || errors.Is(err, core.ErrNotCached) {
		t.Fatalf("acquire: %v", err)
	}
	if a.count("add") != 0 {
		t.Fatalf("added after an incomplete read: %v", a.requests())
	}

	a = newRDAccount(t, 7000)
	a.total = shift
	rd = a.start()
	tb := newFakeProvider("torbox", newMediaServer(t, 1<<10), movieFiles(1<<30))
	tb.cached[hash] = true
	svc = refusalService(t, rd, tb, true, &now)
	b, err := svc.Acquire(t.Context(), rel)
	if err != nil {
		t.Fatalf("next account: %v", err)
	}
	if p, _ := DecodePayload(b); p.Provider != "tb" || a.count("add") != 0 {
		t.Fatalf("served by %q, requests %v", p.Provider, a.requests())
	}
}

// A background check never starts a full read. It uses a fresh one that a
// Play already made, and is undecided when the lists at hand cannot show
// the hash is absent.
func TestRealDebridFindBackgroundMakesNoFullRead(t *testing.T) {
	a := newRDAccount(t, 7000)
	rd := a.start()
	bg := core.WithBackgroundBudget(t.Context(), func(context.Context, string, string, int64) error { return nil })
	if id, err := rd.Find(bg, rdRowHash(5)); !errors.Is(err, core.ErrForegroundOnly) || id != "" {
		t.Fatalf("background find with nothing read %q %v", id, err)
	}
	spec, done := core.WithSpeculative(t.Context())
	defer done()
	if id, err := rd.Find(spec, rdRowHash(5)); !errors.Is(err, core.ErrForegroundOnly) || id != "" {
		t.Fatalf("speculative find with nothing read %q %v", id, err)
	}
	wantRequests(t, a)
	if id, err := rd.Find(t.Context(), rdRowHash(5)); err != nil || id != "R5" {
		t.Fatalf("find %q %v", id, err)
	}
	if id, err := rd.Find(bg, rdRowHash(5)); err != nil || id != "R5" {
		t.Fatalf("background find on the recent page %q %v", id, err)
	}
	if id, err := rd.Find(bg, rdRowHash(100)); !errors.Is(err, core.ErrForegroundOnly) || id != "" {
		t.Fatalf("background find beyond the recent page %q %v", id, err)
	}
	wantRequests(t, a, "recent")

	if id, err := rd.Find(t.Context(), rdRowHash(100)); err != nil || id != "R100" {
		t.Fatalf("find %q %v", id, err)
	}
	a.reset()
	if id, err := rd.Find(bg, rdRowHash(5999)); err != nil || id != "R5999" {
		t.Fatalf("background find after a full read %q %v", id, err)
	}
	if id, err := rd.Find(bg, rdRowHash(9000)); err != nil || id != "" {
		t.Fatalf("background find of an absent hash after a full read %q %v", id, err)
	}
	wantRequests(t, a)
}

// On an account the recent page shows in full, a background lookup of an
// absent hash answers "not there" as before.
func TestRealDebridFindBackgroundSmallAccountUnchanged(t *testing.T) {
	a := newRDAccount(t, 50)
	rd := a.start()
	bg := core.WithBackgroundBudget(t.Context(), func(context.Context, string, string, int64) error { return nil })
	if _, err := rd.Find(t.Context(), rdRowHash(5)); err != nil {
		t.Fatal(err)
	}
	if id, err := rd.Find(bg, rdRowHash(9000)); err != nil || id != "" {
		t.Fatalf("background find %q %v", id, err)
	}
	wantRequests(t, a, "recent")
}

// nextEpisodeAcquire runs next-episode preparation for hash while the
// previous episode plays, on Real-Debrid alone.
func nextEpisodeAcquire(t *testing.T, rd *realDebrid, hash string) (Payload, error) {
	now := time.Unix(1_800_000_000, 0)
	svc := refusalService(t, rd, nil, true, &now)
	ctx := core.WithNextEpisodePreparation(t.Context(), core.EpisodeKey(1, 1, 1), func() bool { return true })
	rel := core.Release{ID: "r1", Name: "Show.S01E02.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: hash}
	b, err := svc.Acquire(ctx, rel)
	if err != nil {
		return Payload{}, err
	}
	return DecodePayload(b)
}

// lists returns the list requests made.
func (a *rdLookupAccount) lists() []string {
	var out []string
	for _, k := range a.requests() {
		if k == "recent" || strings.Contains(k, "/") {
			out = append(out, k)
		}
	}
	return out
}

// Next-episode preparation on a cold small account reads the recent page
// once at background priority and then adds the torrent as before.
func TestRealDebridNextEpisodeSmallAccountReadsThenAdds(t *testing.T) {
	a := newRDAccount(t, 50)
	rd := a.start()
	fresh := strings.Repeat("cd", 20)
	p, err := nextEpisodeAcquire(t, rd, fresh)
	if err != nil {
		t.Fatal(err)
	}
	if p.TorrentID != "NEW" || a.count("add") != 1 || strings.Join(a.lists(), ",") != "recent" {
		t.Fatalf("payload %q, requests %v", p.TorrentID, a.requests())
	}
}

// Next-episode preparation on a cold large account reads the lists, finds
// the torrent at row 101 and sends no add.
func TestRealDebridNextEpisodeLargeAccountFindsHeldTorrent(t *testing.T) {
	a := newRDAccount(t, 300)
	rd := a.start()
	p, err := nextEpisodeAcquire(t, rd, rdRowHash(100))
	if err != nil {
		t.Fatal(err)
	}
	if p.TorrentID != "R100" || a.count("add") != 0 || strings.Join(a.lists(), ",") != "recent,0/5000" {
		t.Fatalf("payload %q, requests %v", p.TorrentID, a.requests())
	}
}

// Next-episode preparation stays undecided and adds nothing when the
// background budget refuses the read or the whole list moved while read.
func TestRealDebridNextEpisodeUndecidedWithoutAnAnswer(t *testing.T) {
	a := newRDAccount(t, 300)
	rd := a.start()
	rd.pace.mu.Lock()
	for range 40 { // the background third of the minute's 120 calls
		rd.pace.other = append(rd.pace.other, time.Now())
	}
	rd.pace.mu.Unlock()
	if _, err := nextEpisodeAcquire(t, rd, rdRowHash(100)); !errors.Is(err, core.ErrForegroundOnly) {
		t.Fatalf("budget refused: %v", err)
	}
	wantRequests(t, a)

	a = newRDAccount(t, 7000)
	a.total = func(call, real int) int {
		if call == 1 {
			return real + 1
		}
		return real
	}
	rd = a.start()
	if _, err := nextEpisodeAcquire(t, rd, rdRowHash(9000)); !errors.Is(err, core.ErrForegroundOnly) {
		t.Fatalf("unsettled: %v", err)
	}
	wantRequests(t, a, "recent", "0/5000", "4999/5000")
}

// A lookup whose whole-list read is dropped for a delete each time reads
// it again at most twice, then fails as a list that could not be read.
func TestRealDebridFindRereadsBounded(t *testing.T) {
	a := newRDAccount(t, 300)
	rd := a.start()
	var mu sync.Mutex
	next := 200
	a.hold = func(kind string) {
		if kind != "0/5000" {
			return
		}
		mu.Lock()
		id := fmt.Sprintf("R%d", next)
		next++
		mu.Unlock()
		if err := rd.Remove(context.Background(), id); err != nil {
			t.Error(err)
		}
	}
	if _, err := rd.Find(t.Context(), rdRowHash(150)); !errors.Is(err, ErrListIncomplete) || !errors.Is(err, errListNotCounted) {
		t.Fatalf("find: %v", err)
	}
	if n := a.count("0/5000"); n != 1+rdRereads {
		t.Fatalf("requests %v", a.requests())
	}
}

// A private torrent held beyond the 100 most recent rows is reused.
func TestRealDebridPrivateReuseBeyondRecentPage(t *testing.T) {
	a := newRDAccount(t, 300)
	rd := a.start()
	hash := rdRowHash(150)
	req := AcquireRequest{InfoHash: hash, Magnet: "magnet:?xt=urn:btih:" + hash + "&tr=http://tracker.example/announce", Private: true,
		Choose: func(fs []File) (File, error) { return ChooseFile(fs, nil) }, CachedOnly: true}
	acq, err := rd.Acquire(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if acq.TorrentID != "R150" || acq.Added || a.count("add") != 0 {
		t.Fatalf("acquired %+v, requests %v", acq, a.requests())
	}
}

// After this server adds a torrent the recent page knows it, and the full
// list stays usable for older rows without another read. Deleting a
// torrent the full list names drops that list, so the next miss reads it
// again.
func TestRealDebridFindFullListAfterAddAndRemove(t *testing.T) {
	a := newRDAccount(t, 300)
	rd := a.start()
	fresh := strings.Repeat("cd", 20)
	if id, err := rd.Find(t.Context(), fresh); err != nil || id != "" {
		t.Fatalf("find %q %v", id, err)
	}
	wantRequests(t, a, "recent", "0/5000")
	a.reset()
	req := AcquireRequest{InfoHash: fresh, Magnet: "magnet:?xt=urn:btih:" + fresh,
		Choose: func(fs []File) (File, error) { return ChooseFile(fs, nil) }, CachedOnly: true}
	acq, err := rd.Acquire(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if acq.TorrentID != "NEW" || a.count("add") != 1 {
		t.Fatalf("acquired %+v, requests %v", acq, a.requests())
	}
	a.reset()
	if id, err := rd.Find(t.Context(), fresh); err != nil || id != "NEW" {
		t.Fatalf("added torrent %q %v", id, err)
	}
	if id, err := rd.Find(t.Context(), rdRowHash(250)); err != nil || id != "R250" {
		t.Fatalf("older torrent %q %v", id, err)
	}
	if err := rd.Remove(t.Context(), "R250"); err != nil {
		t.Fatal(err)
	}
	if id, err := rd.Find(t.Context(), rdRowHash(250)); err != nil || id != "" {
		t.Fatalf("deleted torrent %q %v", id, err)
	}
	wantRequests(t, a, "delete R250", "0/5000")
}

// Every page of the full read goes through the account's pacer.
func TestRealDebridFindFullReadIsPaced(t *testing.T) {
	a := newRDAccount(t, 12000)
	rd := a.start()
	if id, err := rd.Find(t.Context(), rdRowHash(11000)); err != nil || id != "R11000" {
		t.Fatalf("find %q %v", id, err)
	}
	wantRequests(t, a, "recent", "0/5000", "4999/5000", "9998/5000", "0/1")
	rd.pace.mu.Lock()
	paced := len(rd.pace.other)
	rd.pace.mu.Unlock()
	if paced != 5 {
		t.Fatalf("%d paced calls for 5 requests", paced)
	}
}

// A recent page of exactly 100 rows whose total says 100 is the whole
// account; without a total, a full page means there may be more.
func TestRealDebridFindExactlyOneFullPage(t *testing.T) {
	a := newRDAccount(t, 100)
	rd := a.start()
	if id, err := rd.Find(t.Context(), rdRowHash(500)); err != nil || id != "" {
		t.Fatalf("find %q %v", id, err)
	}
	wantRequests(t, a, "recent")

	a = newRDAccount(t, 100)
	a.noTotal = true
	rd = a.start()
	if id, err := rd.Find(t.Context(), rdRowHash(500)); err != nil || id != "" {
		t.Fatalf("find %q %v", id, err)
	}
	wantRequests(t, a, "recent", "0/5000")
}

// waitForWaiters returns once n callers wait for the whole-list read.
func waitForWaiters(rd *realDebrid, n int) {
	for {
		rd.list.mu.Lock()
		f := rd.list.full.flight
		ok := f != nil && f.waiting >= n
		rd.list.mu.Unlock()
		if ok {
			return
		}
		runtime.Gosched()
	}
}

// Three Plays waiting on one whole-list read that fails count against the
// account once at most: not at all when the list moved while it was read,
// once when the account failed. The recent page still serves.
func TestRealDebridFindSharedFailureCountsOnce(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fail     func(a *rdLookupAccount)
		failures int64
	}{
		{"unsettled", func(a *rdLookupAccount) {
			a.total = func(call, real int) int {
				if call == 1 {
					return real + 1
				}
				return real
			}
		}, 0},
		{"502", func(a *rdLookupAccount) { a.status = map[string]int{"4999/5000": http.StatusBadGateway} }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1_800_000_000, 0)
			a := newRDAccount(t, 7000)
			tc.fail(a)
			release := make(chan struct{})
			a.hold = func(kind string) {
				if kind == "4999/5000" {
					<-release
				}
			}
			rd := a.start()
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
			})
			svc := refusalService(t, rd, nil, true, &now)
			errs := make(chan error, 3)
			for i := range 3 {
				rel := core.Release{ID: fmt.Sprint("r", i), Name: "Movie.2024.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: rdRowHash(9000 + i)}
				go func() {
					_, err := svc.Acquire(t.Context(), rel)
					errs <- err
				}()
			}
			waitForWaiters(rd, 3)
			close(release)
			for range 3 {
				if err := <-errs; !errors.Is(err, ErrListIncomplete) {
					t.Fatalf("acquire: %v", err)
				}
			}
			if a.count("4999/5000") != 1 || a.count("add") != 0 {
				t.Fatalf("requests %v", a.requests())
			}
			if st := svc.Stats()[0]; st.State != "ok" || st.Failures != tc.failures {
				t.Fatalf("Real-Debrid stats after the failed read %+v", st)
			}
			rel := core.Release{ID: "r5", Name: "Movie.2024.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: rdRowHash(5)}
			if _, err := svc.Acquire(t.Context(), rel); err != nil {
				t.Fatalf("recent-page torrent after the failed read: %v", err)
			}
		})
	}
}

// A whole list that did not add up answers misses for five seconds after
// the read without another read; recent-page hits are unaffected.
func TestRealDebridFindUnsettledHeldFiveSeconds(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	var mu sync.Mutex
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}
	a := newRDAccount(t, 7000)
	a.total = func(call, real int) int {
		if call == 1 {
			return real + 1
		}
		return real
	}
	rd := a.startAt(now)
	if _, err := rd.Find(t.Context(), rdRowHash(9000)); !errors.Is(err, ErrListIncomplete) {
		t.Fatalf("first miss: %v", err)
	}
	a.reset()
	mu.Lock()
	clock = clock.Add(rdUnsettledHold - time.Millisecond)
	mu.Unlock()
	if _, err := rd.Find(t.Context(), rdRowHash(9001)); !errors.Is(err, ErrListIncomplete) {
		t.Fatalf("miss inside the hold: %v", err)
	}
	if id, err := rd.Find(t.Context(), rdRowHash(5)); err != nil || id != "R5" {
		t.Fatalf("recent hit inside the hold %q %v", id, err)
	}
	wantRequests(t, a)
	mu.Lock()
	clock = clock.Add(2 * time.Millisecond)
	mu.Unlock()
	if id, err := rd.Find(t.Context(), rdRowHash(6000)); err != nil || id != "R6000" {
		t.Fatalf("miss after the hold %q %v", id, err)
	}
	wantRequests(t, a, "0/5000", "4999/5000", "0/1")
}

// A delete that fails leaves the torrent findable.
func TestRealDebridFailedDeleteStaysFindable(t *testing.T) {
	a := newRDAccount(t, 300)
	a.failDelete = map[string]bool{"R150": true}
	rd := a.start()
	if id, err := rd.Find(t.Context(), rdRowHash(150)); err != nil || id != "R150" {
		t.Fatalf("find %q %v", id, err)
	}
	if err := rd.Remove(t.Context(), "R150"); err == nil {
		t.Fatal("failed delete reported done")
	}
	a.reset()
	if id, err := rd.Find(t.Context(), rdRowHash(150)); err != nil || id != "R150" {
		t.Fatalf("after a failed delete %q %v", id, err)
	}
	wantRequests(t, a)
}

// A whole-list read that was in flight when a torrent it lists was deleted
// is not kept: the deleted torrent does not come back.
func TestRealDebridReadInFlightDoesNotKeepDeleted(t *testing.T) {
	a := newRDAccount(t, 300)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	a.hold = func(kind string) {
		if kind == "0/5000" {
			once.Do(func() {
				close(started)
				<-release
			})
		}
	}
	rd := a.start()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	found := make(chan string, 1)
	go func() {
		id, err := rd.Find(t.Context(), rdRowHash(200))
		if err != nil {
			t.Error(err)
		}
		found <- id
	}()
	select {
	case <-started:
	case id := <-found:
		t.Fatalf("find ended without a full read: %q, requests %v", id, a.requests())
	}
	if err := rd.Remove(t.Context(), "R250"); err != nil {
		t.Fatal(err)
	}
	close(release)
	if id := <-found; id != "R200" {
		t.Fatalf("find %q", id)
	}
	if id, err := rd.Find(t.Context(), rdRowHash(250)); err != nil || id != "" {
		t.Fatalf("deleted torrent %q %v", id, err)
	}
	if n := a.count("0/5000"); n != 2 {
		t.Fatalf("requests %v: want the read made again", a.requests())
	}
}

// A recent-page read that was in flight when this server added a torrent
// keeps the added torrent.
func TestRealDebridReadInFlightKeepsAdd(t *testing.T) {
	a := newRDAccount(t, 300)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	a.hold = func(kind string) {
		if kind == "recent" {
			once.Do(func() {
				close(started)
				<-release
			})
		}
	}
	rd := a.start()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	found := make(chan string, 1)
	go func() {
		id, err := rd.Find(t.Context(), rdRowHash(5))
		if err != nil {
			t.Error(err)
		}
		found <- id
	}()
	select {
	case <-started:
	case id := <-found:
		t.Fatalf("find ended without a recent read: %q, requests %v", id, a.requests())
	}
	fresh := strings.Repeat("cd", 20)
	req := AcquireRequest{InfoHash: fresh, Magnet: "magnet:?xt=urn:btih:" + fresh,
		Choose: func(fs []File) (File, error) { return ChooseFile(fs, nil) }, CachedOnly: true}
	if acq, err := rd.Acquire(t.Context(), req); err != nil || acq.TorrentID != "NEW" {
		t.Fatalf("acquire %+v %v", acq, err)
	}
	close(release)
	if id := <-found; id != "R5" {
		t.Fatalf("find %q", id)
	}
	a.reset()
	if id, err := rd.Find(t.Context(), fresh); err != nil || id != "NEW" {
		t.Fatalf("added torrent %q %v", id, err)
	}
	wantRequests(t, a)
}

// Deleting the listed copy of a hash the account holds twice does not make
// the hash absent: the list is read again and the other copy is found.
func TestRealDebridRemoveListedCopyFindsTheOther(t *testing.T) {
	a := newRDAccount(t, 300)
	hash := rdRowHash(120)
	a.rows[250].hash = hash
	rd := a.start()
	if id, err := rd.Find(t.Context(), hash); err != nil || id != "R120" {
		t.Fatalf("find %q %v", id, err)
	}
	if err := rd.Remove(t.Context(), "R120"); err != nil {
		t.Fatal(err)
	}
	if id, err := rd.Find(t.Context(), hash); err != nil || id != "R250" {
		t.Fatalf("after deleting one copy %q %v", id, err)
	}
}

// A downloaded pack whose selected files lack the wanted episode ends the
// same way whether it is among the 100 most recent rows or further down:
// not cached on this account, and nothing is added.
func TestRealDebridPackWithoutEpisodeSameAtAnyRow(t *testing.T) {
	for _, row := range []int{5, 150} {
		t.Run(strconv.Itoa(row+1), func(t *testing.T) {
			now := time.Unix(1_800_000_000, 0)
			a := newRDAccount(t, 300)
			a.pack = map[string]bool{fmt.Sprintf("R%d", row): true}
			rd := a.start()
			svc := refusalService(t, rd, nil, true, &now)
			rel := core.Release{ID: "r1", Name: "Show.S01.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: rdRowHash(row), Target: &core.ReleaseTarget{Season: 1, Episode: 2}}
			if _, err := svc.Acquire(t.Context(), rel); !errors.Is(err, core.ErrNotCached) {
				t.Fatalf("acquire: %v", err)
			}
			if a.count("add") != 0 {
				t.Fatalf("requests %v", a.requests())
			}
		})
	}
}

// A recent-page total smaller than the rows it returned is not trusted: a
// full page then means the account may hold more.
func TestRealDebridFindTotalBelowRowsIsIgnored(t *testing.T) {
	a := newRDAccount(t, 150)
	a.recentTotal = 99
	rd := a.start()
	if id, err := rd.Find(t.Context(), rdRowHash(100)); err != nil || id != "R100" {
		t.Fatalf("find %q %v, requests %v", id, err, a.requests())
	}
	wantRequests(t, a, "recent", "0/5000")
}

// A recent page that the whole-list read would not accept, or whose total
// is present but wrong, does not show the whole account: a miss there reads
// the whole list, which fails, and is never an absence.
func TestRealDebridFindMalformedRecentPageIsNotAbsence(t *testing.T) {
	hash := rdRowHash(2)
	for _, tc := range []struct {
		name   string
		totals []string
		body   string
	}{
		{"conflicting totals", []string{"2", "3"}, `[{"id":"R0","hash":"a","status":"downloaded"},{"id":"R1","hash":"b","status":"downloaded"}]`},
		{"a null body", []string{"0"}, `null`},
		{"a repeated id", []string{"3"}, `[{"id":"R0","hash":"a","status":"downloaded"},{"id":"R0","hash":"a","status":"downloaded"},{"id":"R1","hash":"b","status":"downloaded"}]`},
		{"a blank id", []string{"2"}, `[{"id":"R0","hash":"a","status":"downloaded"},{"id":" ","hash":"` + hash + `","status":"downloaded"}]`},
		{"one unrelated row with a total of 0", []string{"0"}, `[{"id":"R0","hash":"a","status":"downloaded"}]`},
		{"two rows with a total of 1", []string{"1"}, `[{"id":"R0","hash":"a","status":"downloaded"},{"id":"R1","hash":"b","status":"downloaded"}]`},
		{"a total that is not a number", []string{"many"}, `[{"id":"R0","hash":"a","status":"downloaded"}]`},
		{"a negative total", []string{"-1"}, `[]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var log []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/torrents" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusTeapot)
					return
				}
				mu.Lock()
				log = append(log, r.URL.Query().Get("limit"))
				mu.Unlock()
				for _, v := range tc.totals {
					w.Header().Add("X-Total-Count", v)
				}
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(srv.Close)
			rd := newRealDebrid(testKey, fastOpts(srv.URL))
			if id, err := rd.Find(t.Context(), hash); !errors.Is(err, ErrListIncomplete) || id != "" {
				t.Fatalf("find %q %v, want an incomplete list", id, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if strings.Join(log, ",") != "100,5000" {
				t.Fatalf("requests %v, want the recent page and the whole list", log)
			}
		})
	}
}

// A list dropped after it was kept, before the waiting lookup looks at it,
// also counts against the bound on reading again.
func TestRealDebridFindRereadsBoundedAfterPublication(t *testing.T) {
	a := newRDAccount(t, 300)
	rd := a.start()
	rd.list.published = func() { rd.list.forget("R200") }
	if _, err := rd.Find(t.Context(), rdRowHash(150)); !errors.Is(err, ErrListIncomplete) || !errors.Is(err, errListNotCounted) {
		t.Fatalf("find: %v", err)
	}
	if n := a.count("0/5000"); n != 1+rdRereads {
		t.Fatalf("requests %v", a.requests())
	}
}

func TestRealDebridPlayOverRowBudget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		totals []string
		probe  bool
	}{
		{name: "clean pages"},
		{name: "repeated count fields", totals: []string{"36007", "36007"}},
		{name: "combined counts", totals: []string{"36007, 36007"}},
		{name: "count only on smaller requests", totals: []string{}, probe: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
			a := newRDAccount(t, 36007)
			rd, svc := a.startWith(clk, func(w http.ResponseWriter, r *http.Request) bool {
				if tc.totals == nil || r.URL.Path != "/torrents" || r.URL.Query().Get("limit") != "5000" {
					return false
				}
				a.list(&totalsWriter{ResponseWriter: w, totals: tc.totals}, r)
				return true
			})
			if _, err := rd.listAll(t.Context()); !errors.Is(err, errRDListBudget) {
				t.Fatalf("full list: %v", err)
			}
			row := 6500
			wantLists := "recent,0/5000,4999/5000,9998/5000"
			if tc.probe {
				wantRequests(t, a, "0/5000", "0/1")
				row = 4500
				wantLists = "recent,0/5000,0/1"
			} else {
				wantRequests(t, a, "0/5000")
			}
			a.reset()

			if p, err := rdPlay(t, svc, rdRowHash(row)); err != nil || p.TorrentID != fmt.Sprintf("R%d", row) || a.count("add") != 0 {
				t.Fatalf("held release = %q, %v, requests %v", p.TorrentID, err, a.requests())
			}
			cfg := svc.Config()
			cfg.CachedOnly = false
			svc.UpdateConfig(cfg)
			b, err := svc.QueueDownload(t.Context(), core.Release{
				ID: "uncached", Name: "Movie.2024.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: strings.Repeat("ab", 20),
			})
			if err != nil || a.count("add") != 1 {
				t.Fatalf("uncached release: %v, requests %v", err, a.requests())
			}
			if p, err := DecodePayload(b); err != nil || p.TorrentID != "NEW" {
				t.Fatalf("uncached payload = %q, %v", p.TorrentID, err)
			}
			if got := strings.Join(a.lists(), ","); got != wantLists {
				t.Fatalf("list requests = %s", got)
			}
		})
	}
}

func TestRealDebridFindStopsAtAggregateByteBudget(t *testing.T) {
	a := newRDAccount(t, 13000)
	for i := range a.rows {
		// Each full page is below the per-page cap, while all three
		// combined exceed the aggregate response budget.
		a.rows[i].status = strings.Repeat("s", 600)
	}
	rd := a.start()
	if id, err := rd.Find(t.Context(), rdRowHash(12500)); id != "" || err != nil {
		t.Fatalf("over-budget lookup = %q, %v", id, err)
	}
	wantRequests(t, a, "recent", "0/5000", "4999/5000", "9998/5000")
}

func TestPinnedTorrentUsesLowerPriorityRealDebridAccount(t *testing.T) {
	first := newRDAccount(t, 0)
	second := newRDAccount(t, 150)
	providers := map[string]Provider{"first": first.start(), "second": second.start()}
	cfg := config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{
		{ID: "first", Kind: config.DebridRealDebrid, APIKey: "first", Enabled: true},
		{ID: "second", Kind: config.DebridRealDebrid, APIKey: "second", Enabled: true, Priority: 1},
	}}
	svc := NewService(cfg, Options{NewProvider: func(c config.DebridProvider, _ ProviderOptions) (Provider, error) {
		return providers[c.ID], nil
	}})
	t.Cleanup(svc.Close)

	for _, row := range []int{100, 101} {
		rel := torrentRelease(fmt.Sprintf("pin-%d", row))
		rel.InfoHash = rdRowHash(row)
		raw, err := svc.Acquire(t.Context(), rel)
		if err != nil {
			t.Fatal(err)
		}
		p, err := DecodePayload(raw)
		if err != nil || p.Provider != "second" || p.TorrentID != fmt.Sprintf("R%d", row) {
			t.Fatalf("payload provider=%q torrent=%q: %v", p.Provider, p.TorrentID, err)
		}
	}
	wantRequests(t, first, "recent")
	if second.count("add") != 0 || strings.Join(second.lists(), ",") != "recent,0/5000" {
		t.Fatalf("expected the second account's shared list and no adds, got %v", second.requests())
	}
}
