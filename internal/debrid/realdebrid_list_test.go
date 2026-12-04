package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// rdListReply answers one GET /torrents: its status, X-Total-Count ("" for
// none) and the ids of its rows.
type rdListReply struct {
	status     int
	total      string
	retryAfter string
	ids        []string
	null       bool              // a body of null instead of an array
	hashes     map[string]string // a row's hash by id, instead of hash-<id>
	statuses   map[string]string // a row's status by id, instead of downloaded
	moreTotals []string          // further X-Total-Count values
}

// rdListServer is a fake Real-Debrid that answers GET /torrents from page
// (the call number from 0, the requested offset and limit) and fails
// anything else.
type rdListServer struct {
	t     *testing.T
	page  func(call, offset, limit int) rdListReply
	mu    sync.Mutex
	asked []string // "<offset>/<limit>"
}

func (f *rdListServer) start() *realDebrid {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/torrents" {
			f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit != rdListPage && (limit != 1 || offset != 0) {
			f.t.Errorf("offset %d limit %d: want pages of 5000 or the first row alone", offset, limit)
		}
		f.mu.Lock()
		call := len(f.asked)
		f.asked = append(f.asked, fmt.Sprintf("%d/%d", offset, limit))
		f.mu.Unlock()
		pg := f.page(call, offset, limit)
		if pg.total != "" {
			w.Header().Set("X-Total-Count", pg.total)
		}
		for _, v := range pg.moreTotals {
			w.Header().Add("X-Total-Count", v)
		}
		if pg.status == 0 {
			pg.status = http.StatusOK
		}
		if pg.retryAfter != "" {
			w.Header().Set("Retry-After", pg.retryAfter)
		}
		if pg.status != http.StatusOK {
			w.WriteHeader(pg.status)
			return
		}
		if pg.null {
			_, _ = w.Write([]byte("null"))
			return
		}
		rows := make([]map[string]string, len(pg.ids))
		for i, id := range pg.ids {
			hash, ok := pg.hashes[id]
			if !ok {
				hash = "hash-" + id
			}
			status := pg.statuses[id]
			if status == "" {
				status = "downloaded"
			}
			rows[i] = map[string]string{"id": id, "hash": hash, "status": status, "filename": "x"}
		}
		_ = json.NewEncoder(w).Encode(rows)
	}))
	f.t.Cleanup(srv.Close)
	return newRealDebrid(testKey, fastOpts(srv.URL))
}

func (f *rdListServer) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.asked...)
}

// rdIDs returns the ids T<from> .. T<to-1>.
func rdIDs(from, to int) []string {
	out := make([]string, 0, max(0, to-from))
	for i := from; i < to; i++ {
		out = append(out, fmt.Sprintf("T%d", i))
	}
	return out
}

// rdServe answers a request from a list, newest first.
func rdServe(list []string, offset, limit int) rdListReply {
	from, to := min(offset, len(list)), min(len(list), offset+limit)
	return rdListReply{total: strconv.Itoa(len(list)), ids: append([]string(nil), list[from:to]...)}
}

// rdPaged serves a stable list of n torrents.
func rdPaged(n int) func(int, int, int) rdListReply {
	list := rdIDs(0, n)
	return func(_, offset, limit int) rdListReply { return rdServe(list, offset, limit) }
}

func listedIDs(items []rdListItem) map[string]bool {
	out := map[string]bool{}
	for _, it := range items {
		out[it.ID] = true
	}
	return out
}

func TestRealDebridListAllReadsEveryPage(t *testing.T) {
	f := &rdListServer{t: t, page: rdPaged(10003)}
	items, err := f.start().listAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := listedIDs(items); len(items) != 10003 || len(got) != 10003 || !got["T0"] || !got["T10002"] {
		t.Fatalf("read %d rows (%d distinct), want 10003", len(items), len(got))
	}
	// Each page after the first starts on the last row already read, and
	// the first row is read again at the end.
	if got, want := f.calls(), []string{"0/5000", "4999/5000", "9998/5000", "0/1"}; !slices.Equal(got, want) {
		t.Fatalf("requests = %v, want %v", got, want)
	}
}

func TestRealDebridListAllStopsAtTheCount(t *testing.T) {
	f := &rdListServer{t: t, page: rdPaged(5000)}
	items, err := f.start().listAll(context.Background())
	if err != nil || len(items) != 5000 {
		t.Fatalf("items=%d err=%v", len(items), err)
	}
	if got := f.calls(); !slices.Equal(got, []string{"0/5000"}) {
		t.Fatalf("requests = %v, want one request for a full single page", got)
	}
}

func TestRealDebridListAllNoContentFirstPage(t *testing.T) {
	for _, tc := range []struct {
		total string
		empty bool
	}{{"0", true}, {"", false}, {"2", false}} {
		t.Run("count "+tc.total, func(t *testing.T) {
			f := &rdListServer{t: t, page: func(int, int, int) rdListReply {
				return rdListReply{status: http.StatusNoContent, total: tc.total}
			}}
			items, err := f.start().listAll(context.Background())
			if tc.empty && (err != nil || len(items) != 0) {
				t.Fatalf("items=%d err=%v, want a verified empty list", len(items), err)
			}
			if !tc.empty && (!errors.Is(err, ErrListIncomplete) || items != nil) {
				t.Fatalf("items=%d err=%v, want could not be read", len(items), err)
			}
			if got := f.calls(); len(got) != 1 {
				t.Fatalf("requests = %v, want 1", got)
			}
		})
	}
}

func TestRealDebridListAllNoContentAfterRowsIsShort(t *testing.T) {
	f := &rdListServer{t: t, page: func(_, offset, limit int) rdListReply {
		if offset > 0 {
			return rdListReply{status: http.StatusNoContent, total: "5003"}
		}
		return rdServe(rdIDs(0, 5003), offset, limit)
	}}
	items, err := f.start().listAll(context.Background())
	if !errors.Is(err, ErrListIncomplete) || items != nil {
		t.Fatalf("items=%d err=%v, want could not be read", len(items), err)
	}
	if got := f.calls(); len(got) != 2 {
		t.Fatalf("requests = %v, want 2: no second read in the same run", got)
	}
}

// The list changes between page requests. Each case keeps or changes the
// count; every one must end as "could not be read" without a second read,
// never as a list that silently lacks a torrent.
func TestRealDebridListAllShiftingPages(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after int // the change happens after this call
		edit  func([]string) []string
		calls []string
	}{
		{"read row deleted and torrent added at the head", 0, func(l []string) []string {
			l = slices.Delete(l, 10, 11)
			return append([]string{"PIN"}, l...)
		}, []string{"0/5000", "4999/5000", "0/1"}},
		{"unread row deleted and torrent added at the head", 0, func(l []string) []string {
			l = slices.Delete(l, 5000, 5001)
			return append([]string{"PIN"}, l...)
		}, []string{"0/5000", "4999/5000"}},
		{"torrent added only", 0, func(l []string) []string {
			return append([]string{"PIN"}, l...)
		}, []string{"0/5000", "4999/5000"}},
		{"read row deleted only", 0, func(l []string) []string {
			return slices.Delete(l, 10, 11)
		}, []string{"0/5000", "4999/5000"}},
		{"head replaced after the last page", 1, func(l []string) []string {
			return append([]string{"PIN"}, l[:len(l)-1]...)
		}, []string{"0/5000", "4999/5000", "0/1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := rdIDs(0, 5001)
			f := &rdListServer{t: t}
			f.page = func(call, offset, limit int) rdListReply {
				r := rdServe(list, offset, limit)
				if call == tc.after {
					list = tc.edit(list)
				}
				return r
			}
			items, err := f.start().listAll(context.Background())
			if !errors.Is(err, ErrListIncomplete) || items != nil {
				t.Fatalf("items=%d err=%v, want could not be read", len(items), err)
			}
			if got := f.calls(); !slices.Equal(got, tc.calls) {
				t.Fatalf("requests = %v, want %v", got, tc.calls)
			}
		})
	}
}

func TestRealDebridListAllRejectsADuplicateAcrossPages(t *testing.T) {
	// The second page starts on the expected row but repeats one the first
	// page already listed: one torrent is never seen.
	f := &rdListServer{t: t}
	f.page = func(call, offset, limit int) rdListReply {
		if call == 1 {
			return rdListReply{total: "5003", ids: []string{"T4999", "T10", "T5000", "T5001"}}
		}
		return rdServe(rdIDs(0, 5003), offset, limit)
	}
	items, err := f.start().listAll(context.Background())
	if !errors.Is(err, ErrListIncomplete) || items != nil {
		t.Fatalf("items=%d err=%v, want could not be read", len(items), err)
	}
	if got := f.calls(); len(got) != 3 {
		t.Fatalf("requests = %v, want the two pages and the head check, once", got)
	}
}

// The row two pages share, and the first row read again at the end, must be
// the same torrent: the same id with the same hash.
func TestRealDebridListAllBoundaryRowsMustMatch(t *testing.T) {
	list := rdIDs(0, 5001)
	for _, tc := range []struct {
		name   string
		call   int
		hashes map[string]string
	}{
		{"the overlap row has another hash", 1, map[string]string{"T4999": "hash-other"}},
		{"the first row read again has no hash", 2, map[string]string{"T0": ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &rdListServer{t: t, page: func(call, offset, limit int) rdListReply {
				pg := rdServe(list, offset, limit)
				if call == tc.call {
					pg.hashes = tc.hashes
				}
				return pg
			}}
			items, err := f.start().listAll(context.Background())
			if !errors.Is(err, ErrListIncomplete) || items != nil {
				t.Fatalf("items=%d err=%v, want could not be read", len(items), err)
			}
		})
	}
}

func TestRealDebridListAllRejectsStatusChangeAtOverlap(t *testing.T) {
	list := rdIDs(0, 5001)
	f := &rdListServer{t: t, page: func(call, offset, limit int) rdListReply {
		pg := rdServe(list, offset, limit)
		if call == 0 {
			pg.statuses = map[string]string{"T4999": "error"}
		}
		return pg
	}}
	items, err := f.start().listAll(t.Context())
	if !errors.Is(err, ErrListIncomplete) || items != nil {
		t.Fatalf("items=%d err=%v, want incomplete after the overlap row changed status", len(items), err)
	}
}

func TestRealDebridListAllCountProblems(t *testing.T) {
	for _, tc := range []struct {
		name  string
		page  func(call, offset, limit int) rdListReply
		calls int
	}{
		{"missing count", func(_, offset, _ int) rdListReply {
			return rdListReply{ids: rdIDs(offset, offset+10)}
		}, 1},
		{"malformed count", func(_, offset, _ int) rdListReply {
			return rdListReply{total: "ten", ids: rdIDs(offset, offset+10)}
		}, 1},
		{"negative count", func(_, offset, _ int) rdListReply {
			return rdListReply{total: "-1", ids: rdIDs(offset, offset+10)}
		}, 1},
		{"count changes between pages", func(_, offset, limit int) rdListReply {
			if offset == 0 {
				return rdServe(rdIDs(0, 5003), offset, limit)
			}
			return rdServe(rdIDs(0, 5004), offset, limit)
		}, 2},
		{"fewer rows than the count", func(int, int, int) rdListReply {
			return rdListReply{total: "12", ids: rdIDs(0, 10)}
		}, 1},
		{"more rows than the count", func(int, int, int) rdListReply {
			return rdListReply{total: "8", ids: rdIDs(0, 10)}
		}, 1},
		{"count without rows", func(int, int, int) rdListReply {
			return rdListReply{total: "3", status: http.StatusNoContent}
		}, 1},
		{"more rows than the request limit", func(int, int, int) rdListReply {
			return rdListReply{total: "5001", ids: rdIDs(0, 5001)}
		}, 1},
		{"a repeated row beside the counted one", func(int, int, int) rdListReply {
			return rdListReply{total: "1", ids: []string{"T0", "T0"}}
		}, 1},
		{"a row without an id beside the counted one", func(int, int, int) rdListReply {
			return rdListReply{total: "1", ids: []string{"T0", ""}}
		}, 1},
		{"a counted row whose id is only spaces", func(int, int, int) rdListReply {
			return rdListReply{total: "2", ids: []string{"T0", "  "}}
		}, 1},
		{"a null body with a count of 0", func(int, int, int) rdListReply {
			return rdListReply{total: "0", null: true}
		}, 1},
		{"two counts in one reply", func(int, int, int) rdListReply {
			return rdListReply{total: "3", moreTotals: []string{"3"}, ids: rdIDs(0, 3)}
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &rdListServer{t: t, page: tc.page}
			items, err := f.start().listAll(context.Background())
			if !errors.Is(err, ErrListIncomplete) || items != nil {
				t.Fatalf("items=%d err=%v, want could not be read", len(items), err)
			}
			if got := f.calls(); len(got) != tc.calls {
				t.Fatalf("requests = %v, want %d: no second read in the same run", got, tc.calls)
			}
		})
	}
}

func TestRealDebridListAllDoesNotRereadAfterAnError(t *testing.T) {
	f := &rdListServer{t: t, page: func(int, int, int) rdListReply { return rdListReply{status: http.StatusBadGateway} }}
	_, err := f.start().listAll(context.Background())
	if !errors.Is(err, ErrListIncomplete) || !errors.Is(err, ErrTransport) {
		t.Fatalf("err = %v", err)
	}
	if got := f.calls(); len(got) != 1 {
		t.Fatalf("requests = %d, want 1: a failed request is not a list to read again", len(got))
	}
}

func TestRealDebridListAllHonoursRetryAfterThroughThePacer(t *testing.T) {
	background := core.WithBackgroundBudget(context.Background(), func(context.Context, string, string, int64) error { return nil })
	for _, tc := range []struct {
		retryAfter string
		want       time.Duration
	}{
		{"120", 120 * time.Second},
		{"3600", maxBackoff}, // capped at five minutes
	} {
		t.Run(tc.retryAfter, func(t *testing.T) {
			f := &rdListServer{t: t, page: func(int, int, int) rdListReply {
				return rdListReply{status: http.StatusTooManyRequests, retryAfter: tc.retryAfter}
			}}
			p := f.start()
			start := time.Now()
			_, err := p.listAll(background)
			if !errors.Is(err, ErrListIncomplete) {
				t.Fatalf("err = %v", err)
			}
			until := p.pace.retryAt()
			if until.Before(start.Add(tc.want-time.Second)) || until.After(time.Now().Add(tc.want)) {
				t.Fatalf("account paused until %v, want about %v from now", until.Sub(start), tc.want)
			}
			// The pause holds: a second read makes no request.
			if _, err := p.listAll(background); !errors.Is(err, ErrListIncomplete) || !errors.Is(err, core.ErrBudgetExhausted) {
				t.Fatalf("second read err = %v", err)
			}
			if got := f.calls(); len(got) != 1 {
				t.Fatalf("requests = %d, want 1", len(got))
			}
		})
	}
}
