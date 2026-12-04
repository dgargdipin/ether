package debrid

import (
	"context"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
)

// rdRow is one torrent on a fake Real-Debrid account.
type rdRow struct{ id, hash, status string }

// rdAccounts is a fake Real-Debrid serving one torrent list per API key in
// a single page. Any request other than GET /torrents fails the test.
type rdAccounts struct {
	t        *testing.T
	mu       sync.Mutex
	lists    map[string][]rdRow
	noCount  map[string]bool // keys whose list carries no X-Total-Count
	requests map[string]int
	onList   func(key string)
}

func (f *rdAccounts) start() string {
	f.requests = map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.Method != http.MethodGet || r.URL.Path != "/torrents" {
			f.t.Errorf("unexpected request %s %s for %s", r.Method, r.URL.Path, key)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		f.mu.Lock()
		f.requests[key]++
		rows, noCount, onList := f.lists[key], f.noCount[key], f.onList
		f.mu.Unlock()
		if onList != nil {
			onList(key)
		}
		if !noCount {
			w.Header().Set("X-Total-Count", strconv.Itoa(len(rows)))
		}
		out := make([]map[string]string, len(rows))
		for i, row := range rows {
			out[i] = map[string]string{"id": row.id, "hash": row.hash, "status": row.status}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	f.t.Cleanup(srv.Close)
	return srv.URL
}

func (f *rdAccounts) setOnList(fn func(string)) {
	f.mu.Lock()
	f.onList = fn
	f.mu.Unlock()
}

func (f *rdAccounts) count(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[key]
}

func rdAccount(id, key string) config.DebridProvider {
	return config.DebridProvider{ID: id, Name: id, Kind: config.DebridRealDebrid, APIKey: key, Enabled: true}
}

func heldService(t *testing.T, base string, accounts ...config.DebridProvider) (*Service, *events.Recorder) {
	t.Helper()
	bus, rec := events.NewTestBus(t)
	svc := NewService(config.Debrid{Providers: accounts}, Options{Events: bus, ProviderOptions: ProviderOptions{BaseURL: base}})
	return svc, rec
}

// hx is the 40-character hex info hash numbered i.
func hx(i int) string { return fmt.Sprintf("%040x", i) }

var heldHashes = []string{hx(1), hx(2), hx(3), hx(4), hx(5), hx(6), hx(7), hx(8), hx(9)}

func heldLists() map[string][]rdRow {
	return map[string][]rdRow{
		"key-a": {
			{"a1", strings.ToUpper(hx(1)), "downloaded"}, // case does not matter
			{"a2", hx(2), "dead"},
			{"a3", hx(3), "downloading"},
			{"a4", hx(4), "error"}, {"a5", hx(4), "virus"}, // two failed rows
			{"a6", hx(5), "magnet_error"},
			{"a8", hx(8), "dead"}, {"a9", hx(8), "downloaded"},
			{"a10", hx(9), "dead"}, {"a11", hx(9), "queued"},
		},
		"key-b": {
			{"b5", hx(5), "downloaded"},
			{"b6", hx(6), "dead"},
		},
	}
}

func TestHeldTorrentsAcrossTwoRealDebridAccounts(t *testing.T) {
	f := &rdAccounts{t: t, lists: heldLists()}
	svc, rec := heldService(t, f.start(), rdAccount("rd-a", "key-a"), rdAccount("rd-b", "key-b"))
	got, err := svc.HeldTorrents(context.Background(), heldHashes)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		hx(1): HeldReady,
		hx(2): HeldMissing, // its only row failed
		hx(3): HeldUnknown, // still downloading
		hx(4): HeldUnknown, // more than one failed row
		hx(5): HeldReady,   // failed on one account, ready on the other
		hx(6): HeldMissing, // only row (on the second account) failed
		hx(7): HeldMissing, // on neither account
		hx(8): HeldReady,   // a failed and a ready row
		hx(9): HeldUnknown, // a failed and a pending row
	}
	for h, w := range want {
		if got[h] != w {
			t.Errorf("%s = %q, want %q", h, got[h], w)
		}
	}
	if f.count("key-a") != 1 || f.count("key-b") != 1 {
		t.Fatalf("list requests a=%d b=%d, want one each", f.count("key-a"), f.count("key-b"))
	}
	if evs := rec.Events(); len(evs) != 0 {
		t.Fatalf("events published: %+v", evs)
	}
}

func TestHeldTorrentsUnreadableAccountLeavesUnknown(t *testing.T) {
	f := &rdAccounts{t: t, lists: heldLists(), noCount: map[string]bool{"key-b": true}}
	svc, _ := heldService(t, f.start(), rdAccount("rd-a", "key-a"), rdAccount("rd-b", "key-b"))
	got, err := svc.HeldTorrents(context.Background(), heldHashes)
	if err != nil {
		t.Fatal(err)
	}
	for h, w := range map[string]string{hx(1): HeldReady, hx(2): HeldUnknown, hx(6): HeldUnknown, hx(7): HeldUnknown, hx(5): HeldUnknown} {
		if got[h] != w {
			t.Errorf("%s = %q, want %q", h, got[h], w)
		}
	}
	if n := f.count("key-b"); n != 1 {
		t.Fatalf("uncountable list read %d times, want once", n)
	}
}

func TestHeldTorrentsOtherProviderMakesMissingUnknown(t *testing.T) {
	f := &rdAccounts{t: t, lists: heldLists()}
	other := config.DebridProvider{ID: "ad", Name: "ad", Kind: config.DebridAllDebrid, APIKey: "key-ad", Enabled: true}
	svc, _ := heldService(t, f.start(), rdAccount("rd-a", "key-a"), other)
	got, err := svc.HeldTorrents(context.Background(), heldHashes)
	if err != nil {
		t.Fatal(err)
	}
	for h, w := range map[string]string{hx(1): HeldReady, hx(2): HeldUnknown, hx(7): HeldUnknown} {
		if got[h] != w {
			t.Errorf("%s = %q, want %q", h, got[h], w)
		}
	}
	if n := f.count("key-ad"); n != 0 {
		t.Fatalf("other provider got %d requests", n)
	}
}

func TestHeldTorrentsWithoutAccountsIsUnknown(t *testing.T) {
	svc, _ := heldService(t, "http://127.0.0.1:1")
	got, err := svc.HeldTorrents(context.Background(), []string{hx(7)})
	if err != nil || got[hx(7)] != HeldUnknown {
		t.Fatalf("got %v err %v", got, err)
	}
}

func TestHeldTorrentsDiscardsAReadAcrossASettingsChange(t *testing.T) {
	f := &rdAccounts{t: t, lists: heldLists()}
	base := f.start()
	svc, _ := heldService(t, base, rdAccount("rd-a", "key-a"), rdAccount("rd-b", "key-b"))
	var once sync.Once
	f.setOnList(func(string) {
		once.Do(func() {
			svc.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{rdAccount("rd-a", "key-a")}})
		})
	})
	if got, err := svc.HeldTorrents(context.Background(), heldHashes); !errors.Is(err, ErrAccountsChanged) || got != nil {
		t.Fatalf("got %v err %v", got, err)
	}
}

func TestHeldTorrentsStopsWhenItsBudgetRefuses(t *testing.T) {
	f := &rdAccounts{t: t, lists: heldLists()}
	svc, _ := heldService(t, f.start(), rdAccount("rd-a", "key-a"), rdAccount("rd-b", "key-b"))
	var stop atomic.Bool
	ctx := core.WithBackgroundBudget(context.Background(), func(context.Context, string, string, int64) error {
		if stop.Load() {
			return context.Canceled
		}
		return nil
	})
	f.setOnList(func(string) { stop.Store(true) }) // playback starts during the first page
	if got, err := svc.HeldTorrents(ctx, heldHashes); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("got %v err %v", got, err)
	}
	if a, b := f.count("key-a"), f.count("key-b"); a+b != 1 {
		t.Fatalf("requests a=%d b=%d, want only the first", a, b)
	}
}

// A base32 hash matches the account's hex row, and a listing row whose hash
// cannot be read leaves absence unknown on that account.
func TestHeldTorrentsCanonicalHashes(t *testing.T) {
	raw, _ := hex.DecodeString(hx(1))
	b32 := base32.StdEncoding.EncodeToString(raw)
	lists := map[string][]rdRow{"key-a": {{"a1", hx(1), "downloaded"}}}
	f := &rdAccounts{t: t, lists: lists}
	svc, _ := heldService(t, f.start(), rdAccount("rd-a", "key-a"))
	got, err := svc.HeldTorrents(context.Background(), []string{b32, hx(7), "not-a-hash"})
	if err != nil || got[hx(1)] != HeldReady || got[hx(7)] != HeldMissing || got["not-a-hash"] != HeldUnknown {
		t.Fatalf("got %v err %v", got, err)
	}
	lists["key-a"] = append(lists["key-a"], rdRow{"a2", "", "downloaded"}, rdRow{"a3", "xyz", "dead"})
	f2 := &rdAccounts{t: t, lists: lists}
	svc2, _ := heldService(t, f2.start(), rdAccount("rd-a", "key-a"))
	got, err = svc2.HeldTorrents(context.Background(), []string{b32, hx(7)})
	if err != nil || got[hx(1)] != HeldReady || got[hx(7)] != HeldUnknown {
		t.Fatalf("with unreadable rows: got %v err %v", got, err)
	}
}

// An enabled account that could not be built from its settings (here, no
// API key) still counts: another account's list cannot prove absence.
func TestHeldTorrentsBrokenAccountLeavesUnknown(t *testing.T) {
	f := &rdAccounts{t: t, lists: heldLists()}
	broken := rdAccount("rd-x", "")
	svc, _ := heldService(t, f.start(), rdAccount("rd-a", "key-a"), broken)
	got, err := svc.HeldTorrents(context.Background(), heldHashes)
	if err != nil {
		t.Fatal(err)
	}
	for h, w := range map[string]string{hx(1): HeldReady, hx(2): HeldUnknown, hx(7): HeldUnknown} {
		if got[h] != w {
			t.Errorf("%s = %q, want %q", h, got[h], w)
		}
	}
}
