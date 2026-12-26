package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestAllDebridRemovalUsesFreshBaselineAfterPacing(t *testing.T) {
	full := `{"magnets":[]}`
	failed := fmt.Sprintf(`{"magnets":[{"id":777,"hash":%q,"statusCode":7}]}`, testHash)
	uncached := fmt.Sprintf(`{"magnets":[{"id":555,"hash":%q,"ready":false}]}`, testHash)
	otherHash := "ffffffffffffffffffffffffffffffffffffffff"
	for _, tc := range []struct {
		name         string
		list         string
		reply        string
		status       int
		readDelays   []time.Duration
		writeDelay   time.Duration
		uploadStatus int
		pace         bool
		wantLists    int32
		wantSends    int32
		wantDelete   bool
		wantErr      error
		wantErrText  string
	}{
		{name: "after upload pacing", list: full, reply: uncached, pace: true, wantLists: 1, wantSends: 1, wantDelete: true},
		{name: "refresh stale read once", list: full, reply: uncached, readDelays: []time.Duration{3 * time.Second}, wantLists: 2, wantSends: 1, wantDelete: true},
		{name: "both reads stale", list: full, reply: uncached, readDelays: []time.Duration{3 * time.Second, 3 * time.Second}, wantLists: 2, wantSends: 1},
		{name: "baseline expires at transport", list: full, reply: uncached, writeDelay: 3 * time.Second, wantLists: 1, wantSends: 1},
		{name: "missing list", list: `{}`, reply: uncached, wantLists: 1, wantSends: 1},
		{name: "partial list", list: full, reply: uncached, status: http.StatusPartialContent, wantLists: 1, wantErr: ErrListIncomplete},
		{name: "upload only accepted", list: full, reply: uncached, uploadStatus: http.StatusAccepted, wantLists: 1, wantSends: 1},
		{name: "throttled upload not repeated", list: full, uploadStatus: http.StatusTooManyRequests, wantLists: 1, wantSends: 1, wantErr: ErrRateLimited},
		{name: "hash already present as failed", list: failed, reply: uncached, wantLists: 1, wantSends: 1},
		{name: "receipt ID already listed under another hash", list: fmt.Sprintf(`{"magnets":[{"id":555,"hash":%q,"statusCode":1}]}`, otherHash), reply: uncached, wantLists: 1, wantSends: 1},
		{name: "malformed baseline row", list: fmt.Sprintf(`{"magnets":[{"id":777,"hash":%q,"statusCode":"1"}]}`, otherHash), reply: uncached, wantLists: 1, wantErr: errADList},
		{name: "uncached status absent", list: full, reply: fmt.Sprintf(`{"magnets":[{"id":555,"hash":%q}]}`, testHash), wantLists: 1, wantSends: 1},
		{name: "malformed upload row", list: full, reply: fmt.Sprintf(`{"magnets":[{"id":555,"hash":%q,"ready":false,"statusCode":"1"}]}`, testHash), wantLists: 1, wantSends: 1, wantErrText: "alldebrid: upload returned no magnet"},
		{name: "wrong hash in receipt", list: full, reply: `{"magnets":[{"id":555,"hash":"ffffffffffffffffffffffffffffffffffffffff","ready":false}]}`, wantLists: 1, wantSends: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			var elapsed atomic.Int64
			now := func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
			var lists, uploads, deletes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ok := func(data string) { fmt.Fprintf(w, `{"status":"success","data":%s}`, data) }
				switch r.Method + " " + r.URL.Path {
				case "GET /v4.1/magnet/status":
					if r.URL.Query().Get("id") != "" {
						ok(fmt.Sprintf(`{"magnets":{"id":555,"hash":%q,"statusCode":1}}`, testHash))
						return
					}
					i := int(lists.Add(1)) - 1
					if tc.pace && now().Sub(start) < 3*time.Second {
						t.Error("inventory read began before the upload slot opened")
					}
					if i < len(tc.readDelays) {
						elapsed.Add(int64(tc.readDelays[i]))
					}
					if tc.status != 0 {
						w.WriteHeader(tc.status)
					}
					ok(tc.list)
				case "POST /v4/magnet/upload":
					uploads.Add(1)
					if tc.uploadStatus != 0 {
						w.WriteHeader(tc.uploadStatus)
					}
					ok(tc.reply)
				case "POST /v4/magnet/delete":
					if err := r.ParseForm(); err != nil || r.PostForm.Get("id") != "555" {
						t.Errorf("delete did not name uploaded item: %v", err)
					}
					deletes.Add(1)
					ok(`{"message":"Magnet was successfully deleted"}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			opts := fastOpts(srv.URL)
			opts.Now = now
			if tc.writeDelay != 0 {
				opts.HTTPClient = srv.Client()
				transport := opts.HTTPClient.Transport
				opts.HTTPClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/v4/magnet/upload" {
						elapsed.Add(int64(tc.writeDelay))
					}
					return transport.RoundTrip(r)
				})
			}
			p := newAllDebrid(testKey, opts)
			if tc.pace {
				for range 12 {
					p.pace.adds = append(p.pace.adds, start.Add(-57*time.Second))
				}
				p.pace.wait = func(_ context.Context, d time.Duration) error {
					elapsed.Add(int64(d))
					return nil
				}
			}
			db := store.OpenTest(t)
			scope := claimTestScope(db, config.DebridAllDebrid, true)
			req := acquireReq(true)
			req.claims = scope
			acq, err := p.Acquire(core.WithExplicitPlay(t.Context()), req)
			scope.settle(acq, err)
			settleRemovals(t, scope)
			wantErr := tc.wantErr
			if wantErr == nil {
				wantErr = core.ErrNotCached
			}
			errMatches := errors.Is(err, wantErr)
			if tc.wantErrText != "" {
				errMatches = err != nil && err.Error() == tc.wantErrText
			}
			if !errMatches || lists.Load() != tc.wantLists || uploads.Load() != tc.wantSends || deletes.Load() != int32(boolInt(tc.wantDelete)) {
				t.Fatalf("lists=%d uploads=%d deletes=%d err=%v", lists.Load(), uploads.Load(), deletes.Load(), err)
			}
			rows := readClaims(t, db)
			if len(rows) != int(tc.wantSends) {
				t.Fatalf("unexpected claims %+v", rows)
			}
			if len(rows) == 1 && ((rows[0].proof == proofADFresh) != tc.wantDelete) {
				t.Fatalf("proof %q, want fresh=%t", rows[0].proof, tc.wantDelete)
			}
			if got := p.pace.adds; len(got) != int(tc.wantSends) {
				t.Fatalf("used %d upload admission slots, want %d", len(got), tc.wantSends)
			}
		})
	}
}

func TestAllDebridRemovalRechecksStatusAfterPacing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		magnets  string
		takeUp   bool
		wantSend bool
	}{
		{name: "downloading", status: http.StatusOK, magnets: `{"id":555,"hash":%q,"statusCode":3}`, wantSend: true},
		{name: "became ready during pace wait", status: http.StatusOK, magnets: `{"id":555,"hash":%q,"statusCode":4}`},
		{name: "failed", status: http.StatusOK, magnets: `{"id":555,"hash":%q,"statusCode":5}`},
		{name: "partially decoded status", status: http.StatusOK, magnets: `[{"id":555,"hash":%q,"statusCode":"1"}]`},
		{name: "partial response", status: http.StatusPartialContent, magnets: `{"id":555,"hash":%q,"statusCode":1}`},
		{name: "missing status code", status: http.StatusOK, magnets: `{"id":555,"hash":%q}`},
		{name: "multiple rows", status: http.StatusOK, magnets: `[{"id":555,"hash":%[1]q,"statusCode":1},{"id":777,"hash":%[1]q,"statusCode":1}]`},
		{name: "wrong ID", status: http.StatusOK, magnets: `{"id":777,"hash":%q,"statusCode":1}`},
		{name: "taken up during the final status read", status: http.StatusOK, magnets: `{"id":555,"hash":%q,"statusCode":1}`, takeUp: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "555"
			db := store.OpenTest(t)
			scope := claimTestScope(db, config.DebridAllDebrid, true)
			scope.svc = &Service{cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
			att := takeupAttempt(t, scope, id)
			var reads, deletes atomic.Int32
			var advanced atomic.Int64
			start := time.Now()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /v4.1/magnet/status":
					reads.Add(1)
					if r.URL.Query().Get("id") != id || time.Duration(advanced.Load()) < 800*time.Millisecond {
						t.Error("status was not requested by exact ID after removal pacing")
					}
					if tc.takeUp && !scope.svc.reusePlayTrial(core.WithExplicitPlay(r.Context()), Payload{Provider: scope.providerID, TorrentID: id}, false) {
						t.Error("Play refused the item")
					}
					w.WriteHeader(tc.status)
					fmt.Fprintf(w, `{"status":"success","data":{"magnets":%s}}`, fmt.Sprintf(tc.magnets, testHash))
				case "POST /v4/magnet/delete":
					deletes.Add(1)
					fmt.Fprint(w, `{"status":"success","data":{"message":"Magnet was successfully deleted"}}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			opts := fastOpts(srv.URL)
			opts.Now = func() time.Time { return start.Add(time.Duration(advanced.Load())) }
			p := newAllDebrid(testKey, opts)
			waited, resume := make(chan struct{}, 1), make(chan struct{})
			for range 120 {
				p.pace.other = append(p.pace.other, start.Add(-time.Minute+800*time.Millisecond))
			}
			p.pace.wait = func(ctx context.Context, d time.Duration) error {
				select {
				case waited <- struct{}{}:
				default:
				}
				select {
				case <-resume:
					advanced.Add(int64(d))
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			req := AcquireRequest{claims: scope, RemoveUncached: true}
			returned := make(chan bool, 1)
			ctx, cancel := context.WithTimeout(core.WithExplicitPlay(t.Context()), 5*time.Second)
			defer cancel()
			go func() { returned <- req.removeTrial(ctx, att, reasonUncachedTrial, id, nil, p.Remove) }()
			select {
			case ok := <-returned:
				if !ok || !att.offCaller() {
					t.Fatal("Play did not defer removal")
				}
			case <-ctx.Done():
				t.Fatal("Play waited for removal pacing")
			}
			select {
			case <-waited:
			case <-ctx.Done():
				t.Fatal("deferred removal did not enter pacing")
			}
			if reads.Load() != 0 {
				t.Error("status was read before deferred removal pacing completed")
			}
			close(resume)
			settleRemovals(t, scope)
			state, _, confirmed := claimRemoveState(t, db, att.id)
			wantState := removeKept
			if tc.wantSend {
				wantState = "removed"
			}
			if reads.Load() != 1 || deletes.Load() != int32(boolInt(tc.wantSend)) || state != wantState || confirmed != boolInt(tc.wantSend) {
				t.Fatalf("status reads=%d deletes=%d claim=%q confirmed=%d, want 1 status read and claim %q", reads.Load(), deletes.Load(), state, confirmed, wantState)
			}
		})
	}
}
