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

	"github.com/braedonsaunders/ether/internal/config"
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

// A recent timestamp cannot distinguish another app adding after the listing.
// Previously seen items also retain their held flag when they become ready.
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
		fresh     bool
	}{
		{name: "no look-up, no created_at"},
		{name: "listing lacked it, no created_at", rows: torBoxRows(3, ""), listed: true},
		{name: "listing lacked it, old created_at", rows: torBoxRows(3, ""), listed: true, createdAt: old},
		{name: "listing held it, fresh created_at", rows: torBoxRows(3, unfinished), listed: true, createdAt: fresh},
		{name: "long listing held it, fresh created_at", rows: torBoxRows(1000, unfinished), listed: true, createdAt: fresh},
		{name: "listing failed, fresh created_at", listFails: true, listed: true, createdAt: fresh, fresh: true},
		{name: "no look-up, fresh created_at", createdAt: fresh, fresh: true},
		{name: "another app adds after the listing", rows: torBoxRows(3, ""), listed: true, createdAt: fresh, fresh: true},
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
				req, settle := withClaims(t, acquireReq(true), config.DebridTorBox)
				acq, err := p.Acquire(context.Background(), req)
				settle(acq, err)
				f.mu.Lock()
				deletes := f.deletes
				f.mu.Unlock()
				switch {
				case ready:
					if err != nil || acq.TorrentID != "77" || !acq.Added || acq.maybeHeld == tc.fresh {
						t.Fatalf("ready item: %+v %v", acq, err)
					}
				default:
					if !errors.Is(err, core.ErrNotCached) || pendingTorrent(err) != "77" {
						t.Fatalf("possibly held item: %v, want pending 77", err)
					}
				}
				if deletes != 0 {
					t.Fatalf("delete requests = %d, want zero", deletes)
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
			// The lease check is still asked in its place; a queued entry is
			// then kept by the removal rule (nothing proves the add made it).
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(asked) != 1 || asked[0] != "456" || len(f.controlQueuedDeletes) != 0 {
				t.Fatalf("lease check asked %v, queued deletes %v", asked, f.controlQueuedDeletes)
			}
		})
	}
}

func TestTorBoxCreateGuardAndAmbiguousAnswers(t *testing.T) {
	for _, tc := range []struct {
		name             string
		file, cachedOnly bool
		status           int
		body             string
		want             error
		wantQueued       bool
	}{
		{"cached-only magnet miss", false, true, 404, `{"success":false,"error":"DOWNLOAD_NOT_CACHED","data":null}`, core.ErrNotCached, false},
		{"cached-only file miss", true, true, 404, `{"success":false,"error":"DOWNLOAD_NOT_CACHED","data":null}`, core.ErrNotCached, false},
		{"unexpected cached-only queue", false, true, 200, `{"success":true,"data":{"queued_id":456}}`, core.ErrNotCached, false},
		{"explicit download queue", false, false, 200, `{"success":true,"data":{"queued_id":456}}`, core.ErrNotCached, true},
		{"both IDs", false, true, 200, `{"success":true,"data":{"torrent_id":77,"queued_id":456}}`, ErrTransport, false},
		{"neither ID", false, true, 200, `{"success":true,"data":{}}`, ErrTransport, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/torrents/createtorrent" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					t.Errorf("multipart create: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				wantCached := ""
				if tc.cachedOnly {
					wantCached = "true"
				}
				_, asQueued := r.MultipartForm.Value["as_queued"]
				if r.FormValue("add_only_if_cached") != wantCached || asQueued ||
					(len(r.MultipartForm.File["file"]) == 1) != tc.file || (r.FormValue("magnet") != "") == tc.file {
					t.Errorf("wrong create flags or input: cached-only=%t, file=%t", tc.cachedOnly, tc.file)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			req := acquireReq(tc.cachedOnly)
			if tc.file {
				req.torrentData = []byte("offline torrent fixture")
			}
			_, err := newTorBox(testKey, fastOpts(srv.URL)).Acquire(t.Context(), req)
			q, queued := pendingQueue(err)
			if !errors.Is(err, tc.want) || queued != tc.wantQueued || queued && q.queuedID != "456" {
				t.Fatalf("create returned %v, queue %+v, want %v, queued=%t", err, q, tc.want, tc.wantQueued)
			}
		})
	}
}

// TorBox's timestamps distinguish old from recently created items, but
// cannot identify the creator of a recent item.
func TestTorBoxCreatedAtDoesNotProveOwnership(t *testing.T) {
	answered := time.Date(2026, 12, 13, 19, 34, 25, 0, time.UTC)
	date := answered.Format(http.TimeFormat)
	at := func(d time.Duration) string { return answered.Add(d).Format(time.RFC3339) }
	cases := []struct {
		name, date, createdAt string
		uncached              bool // added without add_only_if_cached
		fresh                 bool
	}{
		{name: "uncached add, new item", date: date, createdAt: at(-time.Second), uncached: true, fresh: true},
		{name: "uncached add, pre-existing item", date: date, createdAt: at(-time.Hour), uncached: true},
		{name: "new item", date: date, createdAt: at(-time.Second), fresh: true},
		{name: "same second as the answer", date: date, createdAt: at(0), fresh: true},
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
				req, settle := withClaims(t, acquireReq(!tc.uncached), config.DebridTorBox)
				acq, err := p.Acquire(context.Background(), req)
				settle(acq, err)
				f.mu.Lock()
				deletes := f.deletes
				f.mu.Unlock()
				switch {
				case ready:
					if err != nil || acq.TorrentID != "77" || acq.maybeHeld == tc.fresh {
						t.Fatalf("ready item: %+v %v", acq, err)
					}
				default:
					if !errors.Is(err, core.ErrNotCached) || pendingTorrent(err) != "77" {
						t.Fatalf("possibly held item: %v, want pending 77", err)
					}
				}
				if deletes != 0 {
					t.Fatalf("delete requests = %d, want zero", deletes)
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
