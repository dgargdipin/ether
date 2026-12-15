package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// fakeTorBoxAccount answers createtorrent with torrent 77 in every case:
// Ether cannot tell a new item from one already on the account.
type fakeTorBoxAccount struct {
	mu        sync.Mutex
	ready     bool
	rows      string // the account listing's data array
	listFails bool
	deletes   int
	date      string // the create answer's Date header; "none" sends none
	createdAt string // the item's created_at; "" leaves it out
}

func (f *fakeTorBoxAccount) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		ok := func(data string) { fmt.Fprintf(w, `{"success":true,"error":null,"detail":"ok","data":%s}`, data) }
		switch {
		case r.URL.Path == "/torrents/createtorrent":
			switch f.date {
			case "":
			case "none":
				w.Header()["Date"] = nil
			default:
				w.Header().Set("Date", f.date)
			}
			ok(`{"torrent_id":77,"hash":"` + testHash + `","auth_id":"y"}`)
		case r.URL.Path == "/torrents/mylist" && r.URL.Query().Get("id") == "":
			if f.listFails {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"success":false,"error":"DATABASE_ERROR","detail":"down","data":null}`)
				return
			}
			ok(f.rows)
		case r.URL.Path == "/torrents/mylist":
			created := ""
			if f.createdAt != "" {
				created = fmt.Sprintf(`"created_at":%q,`, f.createdAt)
			}
			ok(fmt.Sprintf(`{"id":77,"hash":"%s",%s"download_present":%t,"download_finished":%t,"files":[{"id":0,"name":"Movie.2024.mkv","size":1500000000}]}`, testHash, created, f.ready, f.ready))
		case r.URL.Path == "/torrents/controltorrent":
			f.deletes++
			ok(`null`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	})
}

func torBoxRows(n int, extra string) string {
	rows := make([]string, 0, n+1)
	for i := range n {
		rows = append(rows, fmt.Sprintf(`{"id":%d,"hash":"%040x","download_present":true,"download_finished":true}`, 1000+i, i+1))
	}
	if extra != "" {
		rows = append(rows, extra)
	}
	return "[" + strings.Join(rows, ",") + "]"
}

// An add is removed as Ether's own only when the item's created_at shows the
// add made it. A listing never proves it (another app can add the hash
// after the listing), and a listing that held the hash vetoes it.
func TestTorBoxAddOfHeldItemIsNeverRemoved(t *testing.T) {
	answered := time.Date(2026, 12, 13, 19, 34, 25, 0, time.UTC)
	date := answered.Format(http.TimeFormat)
	fresh := answered.Add(-time.Second).Format(time.RFC3339)
	old := answered.Add(-time.Hour).Format(time.RFC3339)
	unfinished := fmt.Sprintf(`{"id":77,"hash":"%s","download_present":false,"download_finished":false}`, testHash)
	cases := []struct {
		name      string
		rows      string
		listFails bool
		listed    bool // a look-up ran before the add
		createdAt string
		removable bool
	}{
		{name: "no look-up, no created_at"},
		{name: "listing lacked it, no created_at", rows: torBoxRows(3, ""), listed: true},
		{name: "listing lacked it, old created_at", rows: torBoxRows(3, ""), listed: true, createdAt: old},
		{name: "listing held it, fresh created_at", rows: torBoxRows(3, unfinished), listed: true, createdAt: fresh},
		{name: "long listing held it, fresh created_at", rows: torBoxRows(1000, unfinished), listed: true, createdAt: fresh},
		{name: "listing failed, fresh created_at", listFails: true, listed: true, createdAt: fresh, removable: true},
		{name: "no look-up, fresh created_at", createdAt: fresh, removable: true},
		{name: "listing lacked it, fresh created_at", rows: torBoxRows(3, ""), listed: true, createdAt: fresh, removable: true},
	}
	for _, tc := range cases {
		for _, ready := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ready=%t", tc.name, ready), func(t *testing.T) {
				f := &fakeTorBoxAccount{ready: ready, rows: tc.rows, listFails: tc.listFails, date: date, createdAt: tc.createdAt}
				srv := httptest.NewServer(f.handler(t))
				defer srv.Close()
				p := newTorBox(testKey, fastOpts(srv.URL))
				if tc.listed {
					_, _ = p.Find(t.Context(), testHash)
				}
				acq, err := p.Acquire(context.Background(), acquireReq(true))
				f.mu.Lock()
				deletes := f.deletes
				f.mu.Unlock()
				switch {
				case ready:
					if err != nil || acq.TorrentID != "77" || !acq.Added || acq.maybeHeld == tc.removable {
						t.Fatalf("ready item: %+v %v", acq, err)
					}
				case tc.removable:
					if !errors.Is(err, core.ErrNotCached) || pendingTorrent(err) != "" {
						t.Fatalf("own uncached add: %v, want removed", err)
					}
				default:
					if !errors.Is(err, core.ErrNotCached) || pendingTorrent(err) != "77" {
						t.Fatalf("possibly held item: %v, want pending 77", err)
					}
				}
				want := 0
				if tc.removable && !ready {
					want = 1
				}
				if deletes != want {
					t.Fatalf("delete requests = %d, want %d", deletes, want)
				}
			})
		}
	}
}

func TestTorBoxQueuedCleanupAsksTheLeaseCheck(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		t.Run(fmt.Sprintf("allowed=%t", allowed), func(t *testing.T) {
			f := &fakeTorBoxQueuedServer{activeSlots: 3, createReturnsActiveCnt: true}
			srv := httptest.NewServer(f.handler(t))
			defer srv.Close()
			p := newTorBox(testKey, fastOpts(srv.URL))
			req := acquireReq(true)
			var asked []string
			req.MayRemove = func(_ context.Context, id string) bool {
				asked = append(asked, id)
				return allowed
			}
			if _, err := p.Acquire(t.Context(), req); !errors.Is(err, core.ErrNotCached) {
				t.Fatalf("cached-only queued reply err = %v", err)
			}
			want := 0
			if allowed {
				want = 1
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(asked) != 1 || asked[0] != "456" || len(f.controlQueuedDeletes) != want {
				t.Fatalf("lease check asked %v, queued deletes %v", asked, f.controlQueuedDeletes)
			}
		})
	}
}

// With no listing behind the add, the item's created_at proves the add made
// it: TorBox keeps an item's first created_at when the same hash is added
// again. Both times are TorBox's own (created_at and the answer's Date).
func TestTorBoxCreatedAtProvesTheAddMadeTheItem(t *testing.T) {
	answered := time.Date(2026, 12, 13, 19, 34, 25, 0, time.UTC)
	date := answered.Format(http.TimeFormat)
	at := func(d time.Duration) string { return answered.Add(d).Format(time.RFC3339) }
	cases := []struct {
		name, date, createdAt string
		uncached              bool // added without add_only_if_cached
		removable             bool
	}{
		{name: "uncached add, new item", date: date, createdAt: at(-time.Second), uncached: true, removable: true},
		{name: "uncached add, pre-existing item", date: date, createdAt: at(-time.Hour), uncached: true},
		{name: "new item", date: date, createdAt: at(-time.Second), removable: true},
		{name: "same second as the answer", date: date, createdAt: at(0), removable: true},
		{name: "outside the margin", date: date, createdAt: at(-2 * time.Second)},
		{name: "after the answer", date: date, createdAt: at(time.Second)},
		{name: "pre-existing item", date: date, createdAt: at(-time.Hour)},
		{name: "missing created_at", date: date},
		{name: "unreadable created_at", date: date, createdAt: "yesterday"},
		{name: "no Date header", date: "none", createdAt: at(-time.Second)},
	}
	for _, tc := range cases {
		for _, ready := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ready=%t", tc.name, ready), func(t *testing.T) {
				f := &fakeTorBoxAccount{ready: ready, date: tc.date, createdAt: tc.createdAt}
				srv := httptest.NewServer(f.handler(t))
				defer srv.Close()
				p := newTorBox(testKey, fastOpts(srv.URL))
				acq, err := p.Acquire(context.Background(), acquireReq(!tc.uncached))
				f.mu.Lock()
				deletes := f.deletes
				f.mu.Unlock()
				want := 0
				switch {
				case ready:
					if err != nil || acq.TorrentID != "77" || acq.maybeHeld == tc.removable {
						t.Fatalf("ready item: %+v %v", acq, err)
					}
				case tc.removable && !tc.uncached: // an uncached add keeps downloading
					want = 1
					if !errors.Is(err, core.ErrNotCached) || pendingTorrent(err) != "" {
						t.Fatalf("own uncached add: %v, want removed", err)
					}
				default:
					if !errors.Is(err, core.ErrNotCached) || pendingTorrent(err) != "77" {
						t.Fatalf("possibly held item: %v, want pending 77", err)
					}
				}
				if deletes != want {
					t.Fatalf("delete requests = %d, want %d", deletes, want)
				}
			})
		}
	}
}

// The queue follow-up's account read counts as a listing too: a hash it saw
// is never removed as a later add's own, whatever its created_at.
func TestTorBoxQueueFollowUpListingVetoesLaterAdd(t *testing.T) {
	answered := time.Date(2026, 12, 13, 19, 34, 25, 0, time.UTC)
	unfinished := fmt.Sprintf(`{"id":77,"hash":"%s","download_present":false,"download_finished":false}`, testHash)
	for _, ready := range []bool{false, true} {
		t.Run(fmt.Sprintf("ready=%t", ready), func(t *testing.T) {
			f := &fakeTorBoxAccount{ready: ready, rows: torBoxRows(3, unfinished), date: answered.Format(http.TimeFormat),
				createdAt: answered.Add(-time.Second).Format(time.RFC3339)}
			srv := httptest.NewServer(f.handler(t))
			defer srv.Close()
			p := newTorBox(testKey, fastOpts(srv.URL))
			if st, err := p.followQueuedTorrent(t.Context(), testHash, "", "q1"); err != nil || st.TorrentID != "77" {
				t.Fatalf("queue follow-up: %+v %v", st, err)
			}
			acq, err := p.Acquire(context.Background(), acquireReq(true))
			f.mu.Lock()
			deletes := f.deletes
			f.mu.Unlock()
			if ready && (err != nil || !acq.maybeHeld) || !ready && pendingTorrent(err) != "77" || deletes != 0 {
				t.Fatalf("held item: %+v %v, %d deletes", acq, err, deletes)
			}
		})
	}
}
