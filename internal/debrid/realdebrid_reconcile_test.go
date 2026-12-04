package debrid

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// rdClock is a test clock shared by the service and the account.
type rdClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *rdClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *rdClock) add(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

// startWith serves the fake account on clk, with pre answering first the
// requests it handles.
func (a *rdLookupAccount) startWith(clk *rdClock, pre func(http.ResponseWriter, *http.Request) bool) (*realDebrid, *Service) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pre == nil || !pre(w, r) {
			a.serve(w, r)
		}
	}))
	a.t.Cleanup(srv.Close)
	opts := fastOpts(srv.URL)
	opts.Now = clk.now
	rd := newRealDebrid(testKey, opts)
	cfg := config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{
		{ID: "rd", Name: "Real-Debrid", Kind: "realdebrid", APIKey: testKey, Enabled: true}}}
	svc := NewService(cfg, Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: clk.now,
		NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return rd, nil }})
	return rd, svc
}

// addTimesOut accepts an add as row `row` of the account and answers it
// with a gateway timeout, as when the reply is lost after Real-Debrid
// stored the torrent.
func (a *rdLookupAccount) addTimesOut(row int) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || r.URL.Path != "/torrents/addMagnet" {
			return false
		}
		_ = r.ParseForm()
		m := r.PostForm.Get("magnet")
		hash := strings.ToLower(m[strings.Index(m, "btih:")+5:][:40])
		a.mu.Lock()
		a.log = append(a.log, "add")
		row := min(row, len(a.rows))
		a.rows = append(a.rows[:row:row], append([]rdLookupRow{{id: "NEW", hash: hash, status: "waiting_files_selection"}}, a.rows[row:]...)...)
		a.mu.Unlock()
		w.WriteHeader(http.StatusGatewayTimeout)
		return true
	}
}

// deletedBeforeInfo deletes torrent id from the account outside Ether just
// before its first info request, and moves the clock on.
func (a *rdLookupAccount) deletedBeforeInfo(clk *rdClock, id string) func(http.ResponseWriter, *http.Request) bool {
	var once sync.Once
	return func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/torrents/info/"+id {
			once.Do(func() {
				a.mu.Lock()
				for i, it := range a.rows {
					if it.id == id {
						a.rows = append(a.rows[:i:i], a.rows[i+1:]...)
						break
					}
				}
				a.mu.Unlock()
				clk.add(time.Millisecond)
			})
		}
		return false
	}
}

func rdPlay(t *testing.T, svc *Service, hash string) (Payload, error) {
	t.Helper()
	b, err := svc.Acquire(t.Context(), core.Release{ID: "r1", Name: "Movie.2024.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: hash})
	if err != nil {
		return Payload{}, err
	}
	return DecodePayload(b)
}

// An add whose reply is lost after Real-Debrid stored the torrent at row
// 151 is not sent again: the Play waits for the later pass, which looks
// in the whole list and continues with that torrent.
func TestRealDebridTimedOutAddReconciledBeyondRecentPage(t *testing.T) {
	clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
	a := newRDAccount(t, 300)
	_, svc := a.startWith(clk, a.addTimesOut(150))
	hash := strings.Repeat("ab", 20)
	if _, err := rdPlay(t, svc, hash); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("first play: %v", err)
	}
	if got := strings.Join(a.lists(), ","); got != "recent,0/5000,recent" {
		t.Fatalf("first play lists %s", got)
	}
	clk.add(listTTL + time.Second)
	p, err := rdPlay(t, svc, hash)
	if err != nil {
		t.Fatalf("later play: %v, requests %v", err, a.requests())
	}
	if p.TorrentID != "NEW" || a.count("add") != 1 || strings.Join(a.lists(), ",") != "recent,0/5000,recent,recent,0/5000" {
		t.Fatalf("payload %q, requests %v", p.TorrentID, a.requests())
	}
}

// When the whole list does not add up during the later pass, the add stays
// unconfirmed and is not sent again; a pass after the list holds still
// finds the torrent.
func TestRealDebridTimedOutAddUnsettledListStaysUnconfirmed(t *testing.T) {
	clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
	a := newRDAccount(t, 300)
	rd, svc := a.startWith(clk, a.addTimesOut(150))
	hash := strings.Repeat("ab", 20)
	if _, err := rdPlay(t, svc, hash); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("first play: %v", err)
	}
	a.mu.Lock()
	a.total = func(_, real int) int { return real + 1 }
	a.mu.Unlock()
	clk.add(listTTL + time.Second)
	if _, err := rdPlay(t, svc, hash); err == nil || a.count("add") != 1 {
		t.Fatalf("play with an unsettled list: %v, requests %v", err, a.requests())
	}
	if v := rd.pace.answer(t.Context(), answerKey{hash: hash}, clk.now()).verdict; v != answerReconcileWait {
		t.Fatalf("answer %q after an unsettled list", v)
	}
	a.mu.Lock()
	a.total = nil
	a.mu.Unlock()
	clk.add(listTTL + time.Second)
	if p, err := rdPlay(t, svc, hash); err != nil || p.TorrentID != "NEW" || a.count("add") != 1 {
		t.Fatalf("payload %q %v, requests %v", p.TorrentID, err, a.requests())
	}
}

// A small account answers the reconciliation from the recent page alone,
// with the same requests as before.
func TestRealDebridTimedOutAddSmallAccountSameRequests(t *testing.T) {
	clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
	a := newRDAccount(t, 50)
	_, svc := a.startWith(clk, a.addTimesOut(0))
	p, err := rdPlay(t, svc, strings.Repeat("ab", 20))
	if err != nil || p.TorrentID != "NEW" {
		t.Fatalf("payload %q %v", p.TorrentID, err)
	}
	wantRequests(t, a, "recent", "add", "recent", "info NEW", "info NEW")
}

// The copy a Play found is deleted before it is used: the retry finds the
// other copy on the account and adds nothing.
func TestRealDebridGoneRetryUsesOtherCopy(t *testing.T) {
	clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
	a := newRDAccount(t, 300)
	hash := rdRowHash(120)
	a.rows[250].hash = hash
	_, svc := a.startWith(clk, a.deletedBeforeInfo(clk, "R120"))
	p, err := rdPlay(t, svc, hash)
	if err != nil {
		t.Fatal(err)
	}
	if p.TorrentID != "R250" || a.count("add") != 0 {
		t.Fatalf("payload %q, requests %v", p.TorrentID, a.requests())
	}
}

// The only copy is deleted before it is used: the lists, read again, show
// the hash absent and the retry adds it once.
func TestRealDebridGoneRetryAddsWhenAbsent(t *testing.T) {
	clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
	a := newRDAccount(t, 300)
	hash := rdRowHash(120)
	_, svc := a.startWith(clk, a.deletedBeforeInfo(clk, "R120"))
	p, err := rdPlay(t, svc, hash)
	if err != nil {
		t.Fatal(err)
	}
	if p.TorrentID != "NEW" || a.count("add") != 1 || strings.Join(a.lists(), ",") != "recent,0/5000,recent,0/5000" {
		t.Fatalf("payload %q, requests %v", p.TorrentID, a.requests())
	}
}

// A retry whose lookup cannot read the whole list adds nothing.
func TestRealDebridGoneRetryUnsettledListAddsNothing(t *testing.T) {
	clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
	a := newRDAccount(t, 300)
	hash := rdRowHash(120)
	a.total = func(call, real int) int {
		if call > 0 {
			return real + 1
		}
		return real
	}
	_, svc := a.startWith(clk, a.deletedBeforeInfo(clk, "R120"))
	if _, err := rdPlay(t, svc, hash); !errors.Is(err, ErrListIncomplete) || a.count("add") != 0 {
		t.Fatalf("play: %v, requests %v", err, a.requests())
	}
}

// totalsWriter replaces a reply's X-Total-Count values.
type totalsWriter struct {
	http.ResponseWriter
	totals []string
	done   bool
}

func (w *totalsWriter) Write(b []byte) (int, error) {
	if !w.done {
		w.done = true
		w.Header().Del("X-Total-Count")
		for _, v := range w.totals {
			w.Header().Add("X-Total-Count", v)
		}
	}
	return w.ResponseWriter.Write(b)
}

// A retry whose recent page carries a total that is present but wrong
// cannot take that page for the whole account: on a small account it reads
// the whole list, which does not add up, and adds nothing.
func TestRealDebridGoneRetryRecentPageBadTotalAddsNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		totals []string
	}{
		{"two totals", []string{"49", "1000"}},
		{"a total below the rows", []string{"10"}},
		{"a total that is not a number", []string{"many"}},
		{"a negative total", []string{"-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
			a := newRDAccount(t, 50)
			hash := rdRowHash(20)
			deleted := a.deletedBeforeInfo(clk, "R20")
			var gone atomic.Bool
			_, svc := a.startWith(clk, func(w http.ResponseWriter, r *http.Request) bool {
				deleted(w, r)
				if r.URL.Path == "/torrents/info/R20" {
					gone.Store(true)
				}
				if r.Method == http.MethodGet && r.URL.Path == "/torrents" && gone.Load() {
					a.list(&totalsWriter{ResponseWriter: w, totals: tc.totals}, r)
					return true
				}
				return false
			})
			if _, err := rdPlay(t, svc, hash); !errors.Is(err, ErrListIncomplete) || a.count("add") != 0 {
				t.Fatalf("play: %v, requests %v", err, a.requests())
			}
			if got := strings.Join(a.lists(), ","); got != "recent,recent,0/5000" {
				t.Fatalf("lists %s", got)
			}
		})
	}
}

// The time an add was left unconfirmed is stored to the second. A whole
// list whose read began earlier in that second, before the add, is not
// used by the later pass: it reads the list again and plays the torrent.
func TestRealDebridTimedOutAddSameSecondListNotUsed(t *testing.T) {
	clk := &rdClock{at: time.Unix(1_800_000_000, 100_000_000)}
	a := newRDAccount(t, 300)
	rd, svc := a.startWith(clk, a.addTimesOut(150))
	rd.pace.answers = &answerStore{db: store.OpenTest(t)}
	if _, err := rd.Find(t.Context(), rdRowHash(9000)); err != nil {
		t.Fatal(err)
	}
	clk.add(800 * time.Millisecond)
	hash := strings.Repeat("ab", 20)
	if _, err := rdPlay(t, svc, hash); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("first play: %v", err)
	}
	clk.add(listTTL - 850*time.Millisecond) // the list read at .1 is still fresh
	p, err := rdPlay(t, svc, hash)
	if err != nil || p.TorrentID != "NEW" || a.count("add") != 1 || strings.Join(a.lists(), ",") != "recent,0/5000,recent,recent,0/5000" {
		t.Fatalf("payload %q %v, requests %v", p.TorrentID, err, a.requests())
	}
}

// goneOnce answers path once as Real-Debrid does for a torrent that no
// longer exists, moves the clock on, and runs then before that.
func goneOnce(a *rdLookupAccount, clk *rdClock, path string, then func()) func(http.ResponseWriter, *http.Request) bool {
	var fired atomic.Bool
	return func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != path || fired.Swap(true) {
			return false
		}
		a.mu.Lock()
		a.log = append(a.log, "gone "+strings.ReplaceAll(strings.TrimPrefix(path, "/torrents/"), "/", " "))
		a.mu.Unlock()
		if then != nil {
			then()
		}
		clk.add(time.Millisecond)
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":"unknown_ressource","error_code":7}`)
		return true
	}
}

func (a *rdLookupAccount) drop(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, it := range a.rows {
		if it.id == id {
			a.rows = append(a.rows[:i:i], a.rows[i+1:]...)
			return
		}
	}
}

// Real-Debrid reports the copy a Play found gone when its files are
// selected. The retry reads the lists again and uses the other copy beyond
// the recent page, whether or not the lists still name the gone one, and
// adds nothing.
func TestRealDebridGoneRetryAfterFileSelectionUsesOtherCopy(t *testing.T) {
	for _, deleted := range []bool{true, false} {
		t.Run(fmt.Sprint("deleted=", deleted), func(t *testing.T) {
			clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
			a := newRDAccount(t, 300)
			hash := rdRowHash(120)
			a.rows[120].status = "waiting_files_selection"
			a.rows[250].hash, a.rows[250].status = hash, "waiting_files_selection"
			_, svc := a.startWith(clk, goneOnce(a, clk, "/torrents/selectFiles/R120", func() {
				if deleted {
					a.drop("R120")
				}
			}))
			p, err := rdPlay(t, svc, hash)
			if err != nil || p.TorrentID != "R250" || a.count("add") != 0 || strings.Join(a.lists(), ",") != "recent,0/5000,recent,0/5000" {
				t.Fatalf("payload %q %v, requests %v", p.TorrentID, err, a.requests())
			}
		})
	}
}

// Real-Debrid reports the only copy gone, but lists read again still name
// it for the hash: it may still be there, so nothing is added.
func TestRealDebridGoneRetryStillListedAddsNothing(t *testing.T) {
	clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
	a := newRDAccount(t, 300)
	hash := rdRowHash(120)
	_, svc := a.startWith(clk, goneOnce(a, clk, "/torrents/info/R120", nil))
	if _, err := rdPlay(t, svc, hash); !errors.Is(err, ErrGone) || a.count("add") != 0 || strings.Join(a.lists(), ",") != "recent,0/5000,recent,0/5000" {
		t.Fatalf("play: %v, requests %v", err, a.requests())
	}
}

// Next-episode preparation whose retry after a gone torrent cannot read the
// lists adds nothing. An account failure counts against the account, as
// the add the retry made before did; a read the background budget refuses
// leaves the preparation undecided and does not count. The lookup before
// an add is unchanged: a failed read there is undecided and not counted.
func TestRealDebridGoneRetryListFailureAccounting(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fail     func(*rdLookupAccount, *realDebrid)
		want     error
		state    string
		failures int64
	}{
		{"auth", func(a *rdLookupAccount, _ *realDebrid) {
			a.mu.Lock()
			a.status = map[string]int{"recent": http.StatusUnauthorized, "0/5000": http.StatusUnauthorized}
			a.mu.Unlock()
		}, ErrAuth, "auth_failed", 1},
		{"budget", func(_ *rdLookupAccount, rd *realDebrid) {
			rd.pace.mu.Lock()
			for range 40 { // the background third of the minute's 120 calls
				rd.pace.other = append(rd.pace.other, time.Now())
			}
			rd.pace.mu.Unlock()
		}, core.ErrForegroundOnly, "ok", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
			a := newRDAccount(t, 300)
			hash := rdRowHash(120)
			var held atomic.Pointer[realDebrid]
			rd, svc := a.startWith(clk, goneOnce(a, clk, "/torrents/info/R120", func() {
				a.drop("R120")
				tc.fail(a, held.Load())
			}))
			held.Store(rd)
			ctx := core.WithNextEpisodePreparation(t.Context(), core.EpisodeKey(1, 1, 1), func() bool { return true })
			_, err := svc.Acquire(ctx, core.Release{ID: "r1", Name: "Show.S01E02.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: hash})
			if !errors.Is(err, tc.want) || a.count("add") != 0 {
				t.Fatalf("acquire: %v, requests %v", err, a.requests())
			}
			if st := svc.Stats()[0]; st.State != tc.state || st.Failures != tc.failures {
				t.Fatalf("Real-Debrid stats %+v", st)
			}
		})
	}
	t.Run("timeout", func(t *testing.T) {
		clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
		a := newRDAccount(t, 300)
		hash := rdRowHash(120)
		var gone atomic.Bool
		info := goneOnce(a, clk, "/torrents/info/R120", func() {
			a.drop("R120")
			gone.Store(true)
		})
		rd, svc := a.startWith(clk, func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/torrents" && gone.Load() {
				<-r.Context().Done() // until the client gives up
				return true
			}
			return info(w, r)
		})
		rd.opts.HTTPClient = &http.Client{Timeout: 250 * time.Millisecond}
		ctx := core.WithNextEpisodePreparation(t.Context(), core.EpisodeKey(1, 1, 1), func() bool { return true })
		_, err := svc.Acquire(ctx, core.Release{ID: "r1", Name: "Show.S01E02.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: hash})
		if err == nil || errors.Is(err, core.ErrForegroundOnly) || a.count("add") != 0 {
			t.Fatalf("acquire: %v, requests %v", err, a.requests())
		}
		if st := svc.Stats()[0]; st.Failures != 1 {
			t.Fatalf("Real-Debrid stats %+v", st)
		}
	})
	t.Run("before an add", func(t *testing.T) {
		clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
		a := newRDAccount(t, 300)
		a.status = map[string]int{"0/5000": http.StatusUnauthorized}
		_, svc := a.startWith(clk, nil)
		ctx := core.WithNextEpisodePreparation(t.Context(), core.EpisodeKey(1, 1, 1), func() bool { return true })
		_, err := svc.Acquire(ctx, core.Release{ID: "r1", Name: "Show.S01E02.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: rdRowHash(9000)})
		if !errors.Is(err, core.ErrForegroundOnly) || !errors.Is(err, ErrAuth) || a.count("add") != 0 {
			t.Fatalf("acquire: %v, requests %v", err, a.requests())
		}
		if st := svc.Stats()[0]; st.State != "ok" || st.Failures != 0 {
			t.Fatalf("Real-Debrid stats %+v", st)
		}
	})
}

// The copy a Play found now holds another hash, while the lists read again
// still name it for the old one: it is not the torrent wanted, so the
// retry adds it once, as before.
func TestRealDebridGoneRetryHashChangedAdds(t *testing.T) {
	clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
	a := newRDAccount(t, 300)
	hash := rdRowHash(120)
	var fired atomic.Bool
	_, svc := a.startWith(clk, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/torrents/info/R120" || fired.Swap(true) {
			return false
		}
		clk.add(time.Millisecond)
		fmt.Fprintf(w, `{"id":"R120","hash":%q,"status":"downloaded","files":[{"id":1,"path":"/Other.mkv","bytes":1000,"selected":1}],"links":["https://rd.example/d/R120"]}`, rdRowHash(9000))
		return true
	})
	p, err := rdPlay(t, svc, hash)
	if err != nil || p.TorrentID != "NEW" || a.count("add") != 1 || strings.Join(a.lists(), ",") != "recent,0/5000,recent,0/5000" {
		t.Fatalf("payload %q %v, requests %v", p.TorrentID, err, a.requests())
	}
}

// Real-Debrid reports the only copy gone while the lists read again still
// show it in a failed state: it is still there, so nothing is added.
func TestRealDebridGoneRetryStillListedFailedAddsNothing(t *testing.T) {
	clk := &rdClock{at: time.Unix(1_800_000_000, 0)}
	a := newRDAccount(t, 300)
	hash := rdRowHash(120)
	_, svc := a.startWith(clk, goneOnce(a, clk, "/torrents/info/R120", func() {
		a.mu.Lock()
		a.rows[120].status = "dead"
		a.mu.Unlock()
	}))
	if _, err := rdPlay(t, svc, hash); !errors.Is(err, ErrGone) || a.count("add") != 0 || strings.Join(a.lists(), ",") != "recent,0/5000,recent,0/5000" {
		t.Fatalf("play: %v, requests %v", err, a.requests())
	}
}

func TestRealDebridInconclusiveReconciliationKeepsOriginalDeadline(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	clk := &rdClock{at: start}
	a := newRDAccount(t, 300)
	var adds atomic.Int32
	rd, svc := a.startWith(clk, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || r.URL.Path != "/torrents/addMagnet" {
			return false
		}
		if adds.Add(1) == 1 {
			w.WriteHeader(http.StatusGatewayTimeout)
			return true
		}
		return false
	})
	rd.pace.answers = &answerStore{db: store.OpenTest(t)}
	hash := strings.Repeat("ab", 20)

	for _, offset := range []time.Duration{0, 2 * time.Hour, 4 * time.Hour, answerHoldTTL - listTTL/2} {
		clk.add(start.Add(offset).Sub(clk.now()))
		if _, err := rdPlay(t, svc, hash); !errors.Is(err, core.ErrSourceUnavailable) {
			t.Fatalf("play at %s: %v", offset, err)
		}
		answer := rd.pace.answer(t.Context(), answerKey{hash: hash}, clk.now())
		if !answer.expires.Equal(start.Add(answerHoldTTL)) {
			t.Fatalf("play at %s moved the original expiry to %s", offset, answer.expires)
		}
		requests := len(a.requests())
		if _, err := rdPlay(t, svc, hash); !errors.Is(err, core.ErrSourceUnavailable) || len(a.requests()) != requests {
			t.Fatalf("cooldown did not suppress another lookup at %s: %v", offset, a.requests())
		}
	}
	// The last retry's cooldown would still be active, but it must not
	// keep an inconclusive original add alive past its own deadline.
	clk.add(listTTL/2 + time.Second)
	if p, err := rdPlay(t, svc, hash); err != nil || p.TorrentID != "NEW" || adds.Load() != 2 {
		t.Fatalf("play after expiry = %q, %v, requests %v", p.TorrentID, err, a.requests())
	}
}
