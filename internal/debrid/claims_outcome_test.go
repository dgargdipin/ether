package debrid

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// A paced add whose pacing slot is refused never left: it records nothing.
// The row is queued in call(), right before the request, so its sent_at
// is not stretched by the pacing wait.
func TestRefusedPacingSlotRecordsNothing(t *testing.T) {
	db := store.OpenTest(t)
	f := &fakeRD{cached: true}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	p := newRealDebrid(testKey, fastOpts(srv.URL))
	p.pace.mu.Lock()
	p.pace.until = time.Now().Add(time.Hour) // the account is throttled: reserve refuses
	p.pace.mu.Unlock()
	scope := claimTestScope(db, config.DebridRealDebrid, true)
	req := acquireReq(true)
	req.claims = scope
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // a hang guard only
	defer cancel()
	if _, err := p.Acquire(ctx, req); err == nil {
		t.Fatal("the add got a slot while the account was throttled")
	}
	if f.adds != 0 {
		t.Fatalf("adds %d", f.adds)
	}
	flushClaims(t, scope.w)
	if rows := readClaims(t, db); len(rows) != 0 {
		t.Fatalf("claims %+v, want none: nothing was sent", rows)
	}
}

// statusRewrite answers Real-Debrid's info reads with status to instead of
// from.
func statusRewrite(base http.Handler, from, to string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/torrents/info/") {
			base.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		base.ServeHTTP(rec, r)
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(bytes.ReplaceAll(rec.Body.Bytes(), []byte(`"status":"`+from+`"`), []byte(`"status":"`+to+`"`)))
	})
}

// The trial's outcome is recorded from what the provider said, whether or
// not today's cleanup removed the item: a later rule relies on it.
func TestTrialOutcomeIndependentOfCleanup(t *testing.T) {
	rdDead := func(t *testing.T) http.Handler {
		return statusRewrite((&fakeRD{cached: false}).handler(t), "downloading", "dead")
	}
	rdUncached := func(t *testing.T) http.Handler { return (&fakeRD{cached: false}).handler(t) }
	rd := func(b string) Provider { return newRealDebrid(testKey, fastOpts(b)) }
	type cleanup struct {
		name string
		edit func(*AcquireRequest)
	}
	cleanups := []cleanup{
		{"removed", func(*AcquireRequest) {}},
		{"removal off", func(r *AcquireRequest) { r.RemoveUncached = false }},
		{"in use", func(r *AcquireRequest) { r.MayRemove = func(context.Context, string) bool { return false } }},
	}
	for _, tc := range []struct {
		name     string
		handler  func(t *testing.T) http.Handler
		provider func(string) Provider
		req      func() AcquireRequest
		want     string
	}{
		{"realdebrid uncached", rdUncached, rd, func() AcquireRequest { return acquireReq(true) }, "not-cached"},
		{"realdebrid dead", rdDead, rd, func() AcquireRequest { return acquireReq(true) }, "failed"},
		{"realdebrid download", rdUncached, rd, func() AcquireRequest { return acquireReq(false) }, "pending"},
		{"alldebrid not ready", func(t *testing.T) http.Handler { return (&fakeAD{ready: false}).handler(t) },
			func(b string) Provider { return newAllDebrid(testKey, fastOpts(b)) }, func() AcquireRequest { return acquireReq(true) }, "not-cached"},
		{"offcloud not ready", func(t *testing.T) http.Handler { return (&fakeOC{cached: true, state: "downloading"}).handler(t) },
			func(b string) Provider { return newOffcloud(testKey, fastOpts(b)) }, func() AcquireRequest { return episodeReq(true) }, "not-cached"},
		{"debridlink uncached", func(t *testing.T) http.Handler { return (&fakeDL{cached: false}).handler(t) },
			func(b string) Provider { return newDebridLink(testKey, fastOpts(b)) }, func() AcquireRequest { return episodeReq(true) }, "not-cached"},
		{"torbox queued", func(*testing.T) http.Handler { return tbQueuedHandler() },
			func(b string) Provider { return newTorBox(testKey, fastOpts(b)) }, func() AcquireRequest { return acquireReq(true) }, "not-cached"},
		{"torbox ready", func(t *testing.T) http.Handler { return (&fakeTorBox{cached: true}).handler(t) },
			func(b string) Provider { return newTorBox(testKey, fastOpts(b)) }, func() AcquireRequest { return episodeReq(true) }, "ready"},
	} {
		for _, c := range cleanups {
			t.Run(tc.name+"/"+c.name, func(t *testing.T) {
				db := store.OpenTest(t)
				scope := claimTestScope(db, strings.Fields(tc.name)[0], true)
				srv := httptest.NewServer(tc.handler(t))
				defer srv.Close()
				req := tc.req()
				req.claims = scope
				c.edit(&req)
				acq, err := tc.provider(srv.URL).Acquire(context.Background(), req)
				scope.settle(acq, err)
				flushClaims(t, scope.w)
				rows := readClaims(t, db)
				if len(rows) != 1 || rows[0].outcome != tc.want {
					t.Fatalf("%v: claims %+v, want outcome %q", err, rows, tc.want)
				}
			})
		}
	}
}

// A removal made outside the provider's Acquire (a blocked file, a losing
// Play trial) lands on a plugin provider's claim too.
func TestPluginRemovalRecorded(t *testing.T) {
	db := store.OpenTest(t)
	svc := NewService(config.Debrid{}, Options{DB: db, Now: func() time.Time { return claimTestNow }, InstallID: claimTestInstall})
	defer svc.Close()
	e := &entry{}
	e.cfg.Store(&config.DebridProvider{ID: "pl", Kind: "plugin:demo", APIKey: testKey})
	req := AcquireRequest{claims: svc.claimScope(e, testHash, false, true)}
	c := req.ClaimAdd(context.Background())
	c.Answered("P1", true, nil)
	svc.claimRemoval(e, "P1", snapshotRemoval(t.Context(), nil, reasonReadyLoser, "P1"), true)
	flushClaims(t, svc.claims)
	if rows := readClaims(t, db); len(rows) != 1 || rows[0].itemKind != itemPlugin || rows[0].removedBy != string(reasonReadyLoser) {
		t.Fatalf("claims %+v", rows)
	}
}
