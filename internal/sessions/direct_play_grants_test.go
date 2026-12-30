package sessions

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
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

type grantResolverPlayback struct {
	*fakePlayback
	mu      sync.Mutex
	resolve func(context.Context, core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error)
	calls   []core.DirectPlaySourceRequest
}

func (p *grantResolverPlayback) ResolveDirectPlaySource(ctx context.Context, req core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
	p.mu.Lock()
	p.calls = append(p.calls, req)
	p.mu.Unlock()
	if p.resolve == nil {
		return core.DirectPlaySourceResult{}, core.ErrDirectPlayDirectOriginalUnavailable
	}
	return p.resolve(ctx, req)
}

func (p *grantResolverPlayback) callSnapshot() []core.DirectPlaySourceRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]core.DirectPlaySourceRequest(nil), p.calls...)
}

type grantTestOrigin struct {
	server *httptest.Server
	client *http.Client
	valid  func(context.Context, string) error
}

func newGrantTestOrigin(t *testing.T, handler http.HandlerFunc) *grantTestOrigin {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	valid := func(_ context.Context, raw string) error {
		if strings.HasPrefix(raw, srv.URL+"/") {
			return nil
		}
		return errors.New("untrusted")
	}
	return &grantTestOrigin{server: srv, client: srv.Client(), valid: valid}
}

func serveGrantTail(w http.ResponseWriter, r *http.Request, body []byte, etag string) {
	total := int64(len(body))
	if r.Header.Get("Range") != "bytes=0-0" || r.Header.Get("Accept-Encoding") != "identity" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if ifMatch := r.Header.Get("If-Match"); ifMatch != "" && ifMatch != etag {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", total))
	w.Header().Set("ETag", etag)
	w.Header().Set("Content-Length", "1")
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(body[:1])
}

func standardGrantTailHandler(body []byte, etag string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { serveGrantTail(w, r, body, etag) }
}

type grantTestEnv struct {
	t        *testing.T
	broker   *Broker
	playback *grantResolverPlayback
	progress *fakeProgress
	viewer   *core.Viewer
	device   core.Device
	origin   *grantTestOrigin
	now      time.Time
	mu       sync.Mutex
	timeline int
	revoked  bool
}

func newGrantTestEnv(t *testing.T, origin *grantTestOrigin, resolve func(context.Context, core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error), configure func(*BrokerDeps)) *grantTestEnv {
	t.Helper()
	env := &grantTestEnv{t: t, now: time.Date(2026, 12, 15, 20, 0, 0, 0, time.UTC), viewer: &core.Viewer{ID: 1, IsOwner: true, Username: "owner"}, device: core.Device{ID: "tv", Client: "Silo TV"}, origin: origin}
	env.playback = &grantResolverPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}, resolve: resolve}
	env.progress = &fakeProgress{}
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		env.mu.Lock()
		defer env.mu.Unlock()
		if env.revoked || id != env.viewer.ID {
			return nil, core.ErrUnauthorized
		}
		v := *env.viewer
		return &v, nil
	}
	bus := NewEventBus(nil, active)
	t.Cleanup(bus.Close)
	deps := BrokerDeps{
		SurfacePolicy: testSessionPolicy,
		Events:        bus,
		Playback:      env.playback,
		Progress:      env.progress,
		ActiveViewer:  active,
		CanPlay:       func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit:  func(*core.Viewer) int { return 0 },
		OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {
			env.mu.Lock()
			env.timeline++
			env.mu.Unlock()
		},
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key, Type: core.TypeMovie, Title: "Film"}, nil
		},
		MediaLookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key, Type: core.TypeMovie, Title: "Film"}, nil
		},
		DirectPlayKey:        []byte("0123456789abcdef0123456789abcdef"),
		Now:                  func() time.Time { env.mu.Lock(); defer env.mu.Unlock(); return env.now },
		DirectPlayGrantTTL:   15 * time.Minute,
		DirectPlayRenewalTTL: 24 * time.Hour,
	}
	if origin != nil {
		deps.DirectPlayHTTPClient = origin.client
		deps.DirectPlayOriginValidator = origin.valid
	}
	if configure != nil {
		configure(&deps)
	}
	b, err := NewBroker(deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close(context.Background()) })
	env.broker = b
	return env
}

func (e *grantTestEnv) issueAuto() frontend.DirectPlayGrant {
	e.t.Helper()
	g, err := e.broker.IssueDirectPlayGrant(context.Background(), frontend.DirectPlayGrantRequest{
		Viewer: e.viewer, Device: e.device, Protocol: "silo", Selection: frontend.DirectPlayGrantSelectionAuto,
		Item: core.MovieKey(42), ItemID: "12345",
	})
	if err != nil {
		e.t.Fatalf("issue auto: %v", err)
	}
	return g
}

func (e *grantTestEnv) renew(g frontend.DirectPlayGrant) (frontend.DirectPlayGrant, error) {
	return e.broker.RenewDirectPlayGrant(context.Background(), frontend.DirectPlayRenewRequest{
		Viewer: e.viewer, Device: e.device, Protocol: "silo", Item: core.MovieKey(42),
		GrantID: g.GrantID, RenewalHandle: g.RenewalHandle,
		Pin: frontend.DirectPlayPin{
			ItemID: g.ItemID, EditionID: g.EditionID, RepresentationID: g.RepresentationID,
			ByteLength: g.ByteLength, StrongETag: g.StrongETag, ContentEncoding: g.ContentEncoding,
		},
	})
}

func (e *grantTestEnv) assertNoManagedSideEffects() {
	e.t.Helper()
	if e.playback.prepares != 0 || e.playback.estimates != 0 {
		e.t.Fatalf("managed playback prepare/estimate side effects: prepares=%d estimates=%d", e.playback.prepares, e.playback.estimates)
	}
	if len(e.playback.sessions) != 0 {
		e.t.Fatalf("managed playback sessions created: %d", len(e.playback.sessions))
	}
	if e.progress.calls != 0 {
		e.t.Fatalf("progress writes: %d", e.progress.calls)
	}
	e.mu.Lock()
	timeline := e.timeline
	e.mu.Unlock()
	if timeline != 0 {
		e.t.Fatalf("timeline/playback-start writes: %d", timeline)
	}
	e.broker.mu.Lock()
	sessions, plans := len(e.broker.sessions), len(e.broker.plans)
	e.broker.mu.Unlock()
	if sessions != 0 || plans != 0 {
		e.t.Fatalf("managed broker state: sessions=%d plans=%d", sessions, plans)
	}
}

func TestDirectPlayGrantIssueRenewAndReplayNoManagedSideEffects(t *testing.T) {
	body := []byte("0123456789")
	origin := newGrantTestOrigin(t, standardGrantTailHandler(body, `"etag-a"`))
	var resolverMode sync.Mutex
	autoCalls, exactCalls := 0, 0
	var requestedRelease string
	resolve := func(_ context.Context, req core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
		resolverMode.Lock()
		defer resolverMode.Unlock()
		if req.Auto {
			autoCalls++
		} else {
			exactCalls++
			requestedRelease = req.ReleaseID
			if req.ReleaseID != "rel-a" {
				return core.DirectPlaySourceResult{}, core.ErrDirectPlayEditionUnavailable
			}
		}
		return core.DirectPlaySourceResult{
			ReleaseID: "rel-a", EditionRecord: "edition-record-a", RepresentationRecord: "rep-record-a",
			ByteLength: int64(len(body)), ContentEncoding: "identity",
			MediaURL: origin.server.URL + "/media?token=secret", MediaExpiresAt: time.Now().Add(time.Hour),
		}, nil
	}
	env := newGrantTestEnv(t, origin, resolve, nil)
	// Give the provider link a fixed expiry relative to the test clock.
	env.mu.Lock()
	env.now = time.Date(2026, 12, 15, 20, 0, 0, 0, time.UTC)
	env.mu.Unlock()
	resolve2 := resolve
	env.playback.resolve = func(ctx context.Context, req core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
		res, err := resolve2(ctx, req)
		if err == nil {
			env.mu.Lock()
			now := env.now
			env.mu.Unlock()
			res.MediaExpiresAt = now.Add(time.Hour)
		}
		return res, err
	}
	grant := env.issueAuto()
	if grant.Revision != 1 || grant.Kind != "direct_original" || grant.Selection != "auto" || grant.ItemID != "12345" {
		t.Fatalf("grant shape: %+v", grant)
	}
	if grant.ByteLength != int64(len(body)) || grant.StrongETag != `"etag-a"` || grant.ContentEncoding != "identity" {
		t.Fatalf("grant binding: %+v", grant)
	}
	if !strings.HasPrefix(grant.EditionID, "ed_") || !strings.HasPrefix(grant.RepresentationID, "rep_") || !strings.HasPrefix(grant.GrantID, "g_") || !strings.HasPrefix(grant.RenewalHandle, "rh_") {
		t.Fatalf("opaque ids: %+v", grant)
	}
	env.mu.Lock()
	issuedNow := env.now
	env.mu.Unlock()
	if !grant.ExpiresAt.After(grant.ServerTime) || !grant.ExpiresAt.After(issuedNow) {
		t.Fatalf("expiry: expires=%v server=%v now=%v", grant.ExpiresAt, grant.ServerTime, issuedNow)
	}
	if autoCalls != 1 || exactCalls != 0 {
		t.Fatalf("issue resolution calls auto=%d exact=%d", autoCalls, exactCalls)
	}
	env.assertNoManagedSideEffects()

	// Renewal shortly after media URL expiry is allowed while the renewal
	// credential lifetime remains valid.
	env.mu.Lock()
	env.now = env.now.Add(16 * time.Minute)
	env.mu.Unlock()
	renewed, err := env.renew(grant)
	if err != nil {
		t.Fatalf("renew after media expiry: %v", err)
	}
	if renewed.GrantID == grant.GrantID || renewed.RenewalHandle == grant.RenewalHandle || !renewed.ServerTime.After(grant.ServerTime) {
		t.Fatalf("renewal did not rotate grant: old=%+v new=%+v", grant, renewed)
	}
	if renewed.Selection != "auto" || renewed.EditionID != grant.EditionID || renewed.RepresentationID != grant.RepresentationID || renewed.ByteLength != grant.ByteLength || renewed.StrongETag != grant.StrongETag {
		t.Fatalf("renewal changed binding: old=%+v new=%+v", grant, renewed)
	}
	if requestedRelease != "rel-a" || exactCalls != 1 || autoCalls != 1 {
		t.Fatalf("renewal reselected: autoCalls=%d exactCalls=%d release=%q", autoCalls, exactCalls, requestedRelease)
	}
	env.assertNoManagedSideEffects()

	// Repeated identical renewal against the superseded generation returns the
	// same successor without re-resolving.
	replayed, err := env.renew(grant)
	if err != nil {
		t.Fatalf("renew replay: %v", err)
	}
	if replayed.GrantID != renewed.GrantID || replayed.RenewalHandle != renewed.RenewalHandle || replayed.MediaURL != renewed.MediaURL || !replayed.ServerTime.Equal(renewed.ServerTime) {
		t.Fatalf("replay returned different successor: first=%+v replay=%+v", renewed, replayed)
	}
	if exactCalls != 1 || autoCalls != 1 {
		t.Fatalf("replay resolved again: auto=%d exact=%d", autoCalls, exactCalls)
	}
}

func TestDirectPlayGrantExplicitPinnedBindingExactness(t *testing.T) {
	body := []byte("abcdefghij")
	origin := newGrantTestOrigin(t, standardGrantTailHandler(body, `"etag-b"`))
	var mu sync.Mutex
	available := map[string]bool{"rel-a": true, "rel-b": true, "rel-c": false}
	resolve := func(_ context.Context, req core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
		mu.Lock()
		defer mu.Unlock()
		release := req.ReleaseID
		if req.Auto {
			release = "rel-a"
		}
		if !available[release] {
			return core.DirectPlaySourceResult{}, core.ErrDirectPlayEditionUnavailable
		}
		return core.DirectPlaySourceResult{
			ReleaseID: release, EditionRecord: "edition-" + release, RepresentationRecord: "rep-" + release,
			ByteLength: int64(len(body)), ContentEncoding: "identity",
			MediaURL: origin.server.URL + "/media/" + release,
		}, nil
	}
	env := newGrantTestEnv(t, origin, resolve, nil)

	autoGrant := env.issueAuto()
	if _, err := env.broker.IssueDirectPlayGrant(context.Background(), frontend.DirectPlayGrantRequest{
		Viewer: env.viewer, Device: env.device, Protocol: "silo", Selection: frontend.DirectPlayGrantSelectionExpl,
		Item: core.MovieKey(42), ItemID: "12345", ListedRelease: core.KindAutoVersionID,
	}); directPlayReason(err) != frontend.DirectPlayReasonInvalidSelection {
		t.Fatalf("auto selector as explicit: %v", err)
	}
	if _, err := env.broker.IssueDirectPlayGrant(context.Background(), frontend.DirectPlayGrantRequest{
		Viewer: env.viewer, Device: env.device, Protocol: "silo", Selection: frontend.DirectPlayGrantSelectionExpl,
		Item: core.MovieKey(42), ItemID: "12345", ListedRelease: "rel-b", AutoSelector: true,
	}); directPlayReason(err) != frontend.DirectPlayReasonInvalidSelection {
		t.Fatalf("logical auto offer as explicit: %v", err)
	}
	if _, err := env.broker.IssueDirectPlayGrant(context.Background(), frontend.DirectPlayGrantRequest{
		Viewer: env.viewer, Device: env.device, Protocol: "silo", Selection: frontend.DirectPlayGrantSelectionExpl,
		Item: core.MovieKey(42), ItemID: "12345", ListedRelease: "rel-b",
	}); err != nil {
		t.Fatalf("explicit rel-b: %v", err)
	}
	calls := env.playback.callSnapshot()
	last := calls[len(calls)-1]
	if last.Auto || last.ReleaseID != "rel-b" {
		t.Fatalf("explicit resolution not exact: %+v", last)
	}

	// Exact Retry/Resume pinned request resolves only the named binding.
	pinned, err := env.broker.IssueDirectPlayGrant(context.Background(), frontend.DirectPlayGrantRequest{
		Viewer: env.viewer, Device: env.device, Protocol: "silo", Selection: frontend.DirectPlayGrantSelectionExpl,
		Item: core.MovieKey(42), ItemID: "12345",
		Pinned: &frontend.DirectPlayPin{
			ItemID: "12345", EditionID: autoGrant.EditionID, RepresentationID: autoGrant.RepresentationID,
			ByteLength: autoGrant.ByteLength, StrongETag: autoGrant.StrongETag, ContentEncoding: "identity",
		},
	})
	if err != nil {
		t.Fatalf("pinned resume: %v", err)
	}
	if pinned.EditionID != autoGrant.EditionID || pinned.RepresentationID != autoGrant.RepresentationID || pinned.Selection != "explicit" {
		t.Fatalf("pinned resume result: %+v", pinned)
	}
	calls = env.playback.callSnapshot()
	last = calls[len(calls)-1]
	if last.Auto || last.ReleaseID != "rel-a" {
		t.Fatalf("pinned resolution not exact: %+v", last)
	}

	// Unknown edition / changed representation / changed validator / length.
	if _, err := env.broker.IssueDirectPlayGrant(context.Background(), frontend.DirectPlayGrantRequest{
		Viewer: env.viewer, Device: env.device, Protocol: "silo", Selection: frontend.DirectPlayGrantSelectionExpl,
		Item: core.MovieKey(42), ItemID: "12345",
		Pinned: &frontend.DirectPlayPin{ItemID: "12345", EditionID: "ed_unknown", RepresentationID: "rep_unknown", ByteLength: int64(len(body)), StrongETag: `"etag-b"`, ContentEncoding: "identity"},
	}); directPlayReason(err) != frontend.DirectPlayReasonEditionUnavailable {
		t.Fatalf("unknown edition: %v", err)
	}
	if _, err := env.broker.IssueDirectPlayGrant(context.Background(), frontend.DirectPlayGrantRequest{
		Viewer: env.viewer, Device: env.device, Protocol: "silo", Selection: frontend.DirectPlayGrantSelectionExpl,
		Item: core.MovieKey(42), ItemID: "12345",
		Pinned: &frontend.DirectPlayPin{ItemID: "12345", EditionID: autoGrant.EditionID, RepresentationID: "rep_wrong", ByteLength: int64(len(body)), StrongETag: `"etag-b"`, ContentEncoding: "identity"},
	}); directPlayReason(err) != frontend.DirectPlayReasonRepresentationChanged {
		t.Fatalf("changed representation: %v", err)
	}
	if _, err := env.broker.IssueDirectPlayGrant(context.Background(), frontend.DirectPlayGrantRequest{
		Viewer: env.viewer, Device: env.device, Protocol: "silo", Selection: frontend.DirectPlayGrantSelectionExpl,
		Item: core.MovieKey(42), ItemID: "12345",
		Pinned: &frontend.DirectPlayPin{ItemID: "12345", EditionID: autoGrant.EditionID, RepresentationID: autoGrant.RepresentationID, ByteLength: int64(len(body)) + 1, StrongETag: autoGrant.StrongETag, ContentEncoding: "identity"},
	}); directPlayReason(err) != frontend.DirectPlayReasonLengthChanged {
		t.Fatalf("changed length: %v", err)
	}
	if _, err := env.broker.IssueDirectPlayGrant(context.Background(), frontend.DirectPlayGrantRequest{
		Viewer: env.viewer, Device: env.device, Protocol: "silo", Selection: frontend.DirectPlayGrantSelectionExpl,
		Item: core.MovieKey(42), ItemID: "12345",
		Pinned: &frontend.DirectPlayPin{ItemID: "12345", EditionID: autoGrant.EditionID, RepresentationID: autoGrant.RepresentationID, ByteLength: int64(len(body)), StrongETag: `"other"`, ContentEncoding: "identity"},
	}); directPlayReason(err) != frontend.DirectPlayReasonValidatorChanged {
		t.Fatalf("changed validator: %v", err)
	}
	env.assertNoManagedSideEffects()
}

func directPlayReason(err error) string {
	var dp *frontend.DirectPlayError
	if errors.As(err, &dp) {
		return dp.Reason
	}
	return ""
}

func TestDirectPlayGrantOriginAndSourceFailures(t *testing.T) {
	body := []byte("0123456789")
	baseResolve := func(mediaURL string) func(context.Context, core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
		return func(context.Context, core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
			return core.DirectPlaySourceResult{
				ReleaseID: "rel-a", EditionRecord: "edition-a", RepresentationRecord: "rep-a",
				ByteLength: int64(len(body)), ContentEncoding: "identity", MediaURL: mediaURL,
			}, nil
		}
	}
	cases := []struct {
		name     string
		handler  http.HandlerFunc
		resolve  func(context.Context, core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error)
		reason   string
		useOther bool
	}{
		{
			name: "missing etag",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Range", "bytes 0-0/10")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(body[:1])
			},
			reason: frontend.DirectPlayReasonStrongETagRequired,
		},
		{
			name: "weak etag",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Range", "bytes 0-0/10")
				w.Header().Set("ETag", `W/"weak"`)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(body[:1])
			},
			reason: frontend.DirectPlayReasonStrongETagRequired,
		},
		{
			name: "unquoted etag",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Range", "bytes 0-0/10")
				w.Header().Set("ETag", "unquoted")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(body[:1])
			},
			reason: frontend.DirectPlayReasonStrongETagRequired,
		},
		{
			name: "gzip encoding",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Range", "bytes 0-0/10")
				w.Header().Set("ETag", `"a"`)
				w.Header().Set("Content-Encoding", "gzip")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(body[:1])
			},
			reason: frontend.DirectPlayReasonIdentityEncodingRequired,
		},
		{
			name: "ignored range",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", `"a"`)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(body)
			},
			reason: frontend.DirectPlayReasonRangeUnsupported,
		},
		{
			name: "unknown total",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Range", "bytes 0-0/*")
				w.Header().Set("ETag", `"a"`)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(body[:1])
			},
			reason: frontend.DirectPlayReasonLengthRequired,
		},
		{
			name: "wrong total",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Range", "bytes 0-0/99")
				w.Header().Set("ETag", `"a"`)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(body[:1])
			},
			reason: frontend.DirectPlayReasonOriginInvalidResponse,
		},
		{
			name: "wrong content range interval",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Range", "bytes 0-1/10")
				w.Header().Set("ETag", `"a"`)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(body[:2])
			},
			reason: frontend.DirectPlayReasonOriginInvalidResponse,
		},
		{
			name: "short body",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Range", "bytes 0-0/10")
				w.Header().Set("ETag", `"a"`)
				w.WriteHeader(http.StatusPartialContent)
			},
			reason: frontend.DirectPlayReasonOriginInvalidResponse,
		},
		{
			name: "untrusted origin",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Range", "bytes 0-0/10")
				w.Header().Set("ETag", `"a"`)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(body[:1])
			},
			reason:   frontend.DirectPlayReasonUntrustedOrigin,
			useOther: true,
		},
		{
			name: "missing length metadata",
			resolve: func(context.Context, core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
				return core.DirectPlaySourceResult{EditionRecord: "edition-a", RepresentationRecord: "rep-a", MediaURL: "https://media.example/file"}, nil
			},
			reason: frontend.DirectPlayReasonLengthRequired,
		},
		{
			name: "missing immutable binding",
			resolve: func(context.Context, core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
				return core.DirectPlaySourceResult{EditionRecord: "edition-a", ByteLength: 10, ContentEncoding: "identity", MediaURL: "https://media.example/file"}, nil
			},
			reason: frontend.DirectPlayReasonImmutableBinding,
		},
		{
			name: "source encoding",
			resolve: func(context.Context, core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
				return core.DirectPlaySourceResult{ReleaseID: "rel-a", EditionRecord: "edition-a", RepresentationRecord: "rep-a", ByteLength: 10, ContentEncoding: "gzip", MediaURL: "https://media.example/file"}, nil
			},
			reason: frontend.DirectPlayReasonIdentityEncodingRequired,
		},
		{
			name: "provider unavailable",
			resolve: func(context.Context, core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
				return core.DirectPlaySourceResult{}, core.ErrDirectPlayProviderUnavailable
			},
			reason: frontend.DirectPlayReasonProviderUnavailable,
		},
		{
			name: "resolution timeout",
			resolve: func(context.Context, core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
				return core.DirectPlaySourceResult{}, context.DeadlineExceeded
			},
			reason: frontend.DirectPlayReasonResolutionTimeout,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := tc.handler
			if handler == nil {
				handler = standardGrantTailHandler(body, `"etag-a"`)
			}
			origin := newGrantTestOrigin(t, handler)
			resolve := tc.resolve
			if resolve == nil {
				resolve = baseResolve(origin.server.URL + "/media")
			}
			env := newGrantTestEnv(t, origin, resolve, nil)
			if tc.useOther {
				env.broker.deps.DirectPlayOriginValidator = func(context.Context, string) error { return errors.New("untrusted") }
			}
			_, err := env.broker.IssueDirectPlayGrant(context.Background(), frontend.DirectPlayGrantRequest{
				Viewer: env.viewer, Device: env.device, Protocol: "silo", Selection: frontend.DirectPlayGrantSelectionAuto,
				Item: core.MovieKey(42), ItemID: "12345",
			})
			if got := directPlayReason(err); got != tc.reason {
				t.Fatalf("reason = %q, want %q (err=%v)", got, tc.reason, err)
			}
			env.assertNoManagedSideEffects()
		})
	}
}

func TestDirectPlayGrantRenewalRefusalsAndNoAutoFallback(t *testing.T) {
	baseBody := []byte("0123456789")
	var originMu sync.Mutex
	originBody := append([]byte(nil), baseBody...)
	originETag := `"etag-a"`
	setOrigin := func(body []byte, etag string) {
		originMu.Lock()
		defer originMu.Unlock()
		originBody = append([]byte(nil), body...)
		originETag = etag
	}
	origin := newGrantTestOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		originMu.Lock()
		body, etag := append([]byte(nil), originBody...), originETag
		originMu.Unlock()
		serveGrantTail(w, r, body, etag)
	})
	var mu sync.Mutex
	available := map[string]bool{"rel-a": true, "rel-b": true}
	resolve := func(_ context.Context, req core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
		mu.Lock()
		defer mu.Unlock()
		release := req.ReleaseID
		if req.Auto {
			release = "rel-a"
		}
		if !available[release] {
			return core.DirectPlaySourceResult{}, core.ErrDirectPlayEditionUnavailable
		}
		edition := "edition-" + release
		rep := "rep-" + release
		return core.DirectPlaySourceResult{
			ReleaseID: release, EditionRecord: edition, RepresentationRecord: rep,
			ByteLength: int64(len(baseBody)), ContentEncoding: "identity",
			MediaURL: "https://media.example/" + release,
		}, nil
	}
	resolveWithOrigin := func(ctx context.Context, req core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
		res, err := resolve(ctx, req)
		if err == nil {
			res.MediaURL = origin.server.URL + "/media/" + res.ReleaseID
		}
		return res, err
	}
	env := newGrantTestEnv(t, origin, resolveWithOrigin, func(deps *BrokerDeps) {
		deps.DirectPlayGrantTTL = time.Minute
		deps.DirectPlayRenewalTTL = 10 * time.Minute
	})
	grant := env.issueAuto()

	// Pin mismatches reject before resolving or touching origin.
	bad := grant
	bad.EditionID = "ed_other"
	if _, err := env.renew(bad); directPlayReason(err) != frontend.DirectPlayReasonEditionChanged {
		t.Fatalf("changed edition: %v", err)
	}
	bad = grant
	bad.RepresentationID = "rep_other"
	if _, err := env.renew(bad); directPlayReason(err) != frontend.DirectPlayReasonRepresentationChanged {
		t.Fatalf("changed representation: %v", err)
	}
	bad = grant
	bad.ByteLength++
	if _, err := env.renew(bad); directPlayReason(err) != frontend.DirectPlayReasonLengthChanged {
		t.Fatalf("changed length: %v", err)
	}
	bad = grant
	bad.StrongETag = `"other"`
	if _, err := env.renew(bad); directPlayReason(err) != frontend.DirectPlayReasonValidatorChanged {
		t.Fatalf("changed validator pin: %v", err)
	}
	bad = grant
	bad.ContentEncoding = "gzip"
	if _, err := env.renew(bad); directPlayReason(err) != frontend.DirectPlayReasonIdentityEncodingRequired {
		t.Fatalf("changed encoding pin: %v", err)
	}

	// Auto removal -> typed refusal, never B.
	mu.Lock()
	available["rel-a"] = false
	mu.Unlock()
	callsBefore := len(env.playback.callSnapshot())
	if _, err := env.renew(grant); directPlayReason(err) != frontend.DirectPlayReasonEditionUnavailable {
		t.Fatalf("auto removed renewal: %v", err)
	}
	calls := env.playback.callSnapshot()
	if len(calls) != callsBefore+1 || calls[len(calls)-1].Auto || calls[len(calls)-1].ReleaseID != "rel-a" {
		t.Fatalf("auto removal fell back or re-ranked: %+v", calls)
	}
	mu.Lock()
	available["rel-a"] = true
	mu.Unlock()

	// Origin validator change -> VALIDATOR_CHANGED / LENGTH_CHANGED.
	setOrigin(baseBody, `"etag-b"`)
	if _, err := env.renew(grant); directPlayReason(err) != frontend.DirectPlayReasonValidatorChanged {
		t.Fatalf("origin validator changed: %v", err)
	}
	setOrigin(append(append([]byte(nil), baseBody...), 'x'), `"etag-a"`)
	if _, err := env.renew(grant); directPlayReason(err) != frontend.DirectPlayReasonLengthChanged {
		t.Fatalf("origin length changed: %v", err)
	}
	setOrigin(baseBody, `"etag-a"`)

	// Successful renewal then old handle replay window and superseded refusal.
	renewed, err := env.renew(grant)
	if err != nil {
		t.Fatalf("renew before expiry: %v", err)
	}
	if replay, err := env.renew(grant); err != nil || replay.GrantID != renewed.GrantID {
		t.Fatalf("renew replay: %+v %v", replay, err)
	}
	env.mu.Lock()
	env.now = env.now.Add(directPlayReplayWindow + time.Second)
	env.mu.Unlock()
	if _, err := env.renew(grant); directPlayReason(err) != frontend.DirectPlayReasonGrantSuperseded {
		t.Fatalf("stale handle after replay window: %v", err)
	}

	// Revoked handle.
	if !env.broker.RevokeDirectPlayGrant(renewed.GrantID) {
		t.Fatal("revoke failed")
	}
	if _, err := env.renew(renewed); directPlayReason(err) != frontend.DirectPlayReasonGrantRevoked {
		t.Fatalf("revoked: %v", err)
	}
	env.assertNoManagedSideEffects()

	// Expiry boundary: fresh grant, renewal exactly at RENEWAL_EXPIRED.
	grant2 := env.issueAuto()
	env.mu.Lock()
	env.now = grant2.ServerTime.Add(10 * time.Minute)
	env.mu.Unlock()
	if _, err := env.renew(grant2); directPlayReason(err) != frontend.DirectPlayReasonRenewalExpired {
		t.Fatalf("renewal at expiry boundary: %v", err)
	}
}

func TestDirectPlayGrantOwnerAndScopeEnforcement(t *testing.T) {
	body := []byte("0123456789")
	origin := newGrantTestOrigin(t, standardGrantTailHandler(body, `"etag-a"`))
	resolve := func(context.Context, core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
		return core.DirectPlaySourceResult{
			ReleaseID: "rel-a", EditionRecord: "edition-a", RepresentationRecord: "rep-a",
			ByteLength: int64(len(body)), ContentEncoding: "identity", MediaURL: origin.server.URL + "/media",
		}, nil
	}
	env := newGrantTestEnv(t, origin, resolve, nil)
	env.viewer.IsOwner = false
	if _, err := env.broker.IssueDirectPlayGrant(context.Background(), frontend.DirectPlayGrantRequest{
		Viewer: env.viewer, Device: env.device, Protocol: "silo", Selection: frontend.DirectPlayGrantSelectionAuto,
		Item: core.MovieKey(42), ItemID: "12345",
	}); directPlayReason(err) != frontend.DirectPlayReasonForbidden {
		t.Fatalf("non-owner issue: %v", err)
	}
	env.viewer.IsOwner = true
	grant := env.issueAuto()
	if _, err := env.broker.RenewDirectPlayGrant(context.Background(), frontend.DirectPlayRenewRequest{
		Viewer: env.viewer, Device: core.Device{ID: "other"}, Protocol: "silo", Item: core.MovieKey(42),
		GrantID: grant.GrantID, RenewalHandle: grant.RenewalHandle,
		Pin: frontend.DirectPlayPin{ItemID: grant.ItemID, EditionID: grant.EditionID, RepresentationID: grant.RepresentationID, ByteLength: grant.ByteLength, StrongETag: grant.StrongETag, ContentEncoding: grant.ContentEncoding},
	}); directPlayReason(err) != frontend.DirectPlayReasonScopeMismatch {
		t.Fatalf("cross-device renewal: %v", err)
	}
	env.mu.Lock()
	env.revoked = true
	env.mu.Unlock()
	if _, err := env.renew(grant); directPlayReason(err) != frontend.DirectPlayReasonAuthRevoked {
		t.Fatalf("revoked viewer renewal: %v", err)
	}
}

func TestDirectPlayGrantExplicitStatelessVersionHandle(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	body := []byte("0123456789")
	origin := newGrantTestOrigin(t, standardGrantTailHandler(body, `"etag-live"`))
	const liveReleaseID = "1ac5f0cb3f6211e6616034bb82a664ee878cb2e2"
	item := core.MovieKey(19995)

	var gotReq core.DirectPlaySourceRequest
	resolve := func(_ context.Context, req core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
		gotReq = req
		if req.ReleaseID != liveReleaseID {
			return core.DirectPlaySourceResult{}, core.ErrDirectPlayEditionUnavailable
		}
		return core.DirectPlaySourceResult{
			ReleaseID:            liveReleaseID,
			EditionRecord:        "edition-live",
			RepresentationRecord: "rep-live",
			ByteLength:           int64(len(body)),
			ContentEncoding:      "identity",
			MediaURL:             origin.server.URL + "/live.mkv",
			MediaExpiresAt:       time.Date(2026, 12, 15, 21, 0, 0, 0, time.UTC),
		}, nil
	}
	env := newGrantTestEnv(t, origin, resolve, func(deps *BrokerDeps) {
		deps.DB = db
		deps.VersionIDKey = testVersionKey
		deps.Variants = func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
			return nil, nil
		}
		deps.LookupVersionRelease = func(k core.RatingKey, id string) (core.Release, bool) {
			if k == item && id == liveReleaseID {
				return core.Release{ID: liveReleaseID, Name: "Avatar.2009.REMUX-FraMeSToR", Protocol: core.ProtocolTorrent}, true
			}
			return core.Release{}, false
		}
	})

	vh, err := NewVersionHandles(db, env.broker, "silo", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	offers, err := NewSourceOffers(db, env.broker, "silo")
	if err != nil {
		t.Fatal(err)
	}
	scope := frontend.VersionScope{Viewer: env.viewer, Device: env.device, Protocol: "silo"}
	handles, err := vh.(frontend.AvailableVersionHandleBatch).IssueAvailable(frontend.WithQuietIdentity(ctx), scope, item, []string{liveReleaseID})
	if err != nil {
		t.Fatalf("IssueAvailable: %v", err)
	}
	handle := handles[liveReleaseID]
	if !strings.HasPrefix(handle, versionTokenPrefix) {
		t.Fatalf("expected stateless v3 handle, got %q", handle)
	}
	issued, err := offers.IssueBatch(frontend.WithLegacySourceOffers(ctx), scope, []frontend.SourceOfferTarget{{
		Item:           item,
		VersionHandle:  handle,
		EstimatedAudio: "en",
	}})
	if err != nil || len(issued) != 1 {
		t.Fatalf("IssueBatch legacy offer: %+v %v", issued, err)
	}
	resolved, err := offers.Resolve(ctx, scope, issued[0].ID)
	if err != nil {
		t.Fatalf("SourceOffers.Resolve(%q): %v", issued[0].ID, err)
	}
	grant, err := env.broker.IssueDirectPlayGrant(ctx, frontend.DirectPlayGrantRequest{
		Viewer:        env.viewer,
		Device:        env.device,
		Protocol:      "silo",
		Selection:     frontend.DirectPlayGrantSelectionExpl,
		Item:          item,
		ItemID:        "000000000000000100038d7ea4c6ce1b",
		FileID:        issued[0].ID,
		VersionHandle: resolved.Target.VersionHandle,
		ListedRelease: resolved.Target.ListedRelease,
	})
	if err != nil {
		t.Fatalf("IssueDirectPlayGrant explicit stateless handle: %v", err)
	}
	if grant.Selection != frontend.DirectPlayGrantSelectionExpl || gotReq.ReleaseID != liveReleaseID || gotReq.Release == nil {
		t.Fatalf("grant=%+v req=%+v", grant, gotReq)
	}
}

func TestDirectPlayGrantAlternateEdgeRecoversMissingETag(t *testing.T) {
	body := []byte("0123456789abcdef")
	const etag = `"6ae8f5f7-80ad093d2"`
	// Primary edge returns 206 with no ETag (mirrors Cloudflare tb-cdn.earth).
	primary := newGrantTestOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", len(body)))
		w.Header().Set("Content-Length", "1")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body[:1])
	})
	// Alternate edge serves the same file with a real strong ETag.
	alt := newGrantTestOrigin(t, standardGrantTailHandler(body, etag))
	client := &http.Client{Transport: http.RoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.String(), alt.server.URL+"/") {
			return alt.client.Do(req)
		}
		return primary.client.Do(req)
	}))}
	validator := func(_ context.Context, raw string) error {
		if strings.HasPrefix(raw, primary.server.URL+"/") || strings.HasPrefix(raw, alt.server.URL+"/") {
			return nil
		}
		return errors.New("untrusted")
	}
	env := newGrantTestEnv(t, primary, func(_ context.Context, _ core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
		return core.DirectPlaySourceResult{
			ReleaseID:            "rel-rocky",
			EditionRecord:        "ed-rocky",
			RepresentationRecord: "rep-rocky",
			ByteLength:           int64(len(body)),
			ContentEncoding:      "identity",
			MediaURL:             primary.server.URL + "/dld/rocky.mkv",
			AlternateURLs:        []string{alt.server.URL + "/dld/rocky.mkv"},
		}, nil
	}, func(deps *BrokerDeps) {
		deps.DirectPlayHTTPClient = client
		deps.DirectPlayOriginValidator = validator
	})
	grant, err := env.broker.IssueDirectPlayGrant(context.Background(), frontend.DirectPlayGrantRequest{
		Viewer:    env.viewer,
		Device:    env.device,
		Protocol:  "silo",
		Selection: frontend.DirectPlayGrantSelectionAuto,
		Item:      core.RatingKey(1000000000001366),
		ItemID:    "1000000000001366",
	})
	if err != nil {
		t.Fatalf("IssueDirectPlayGrant should recover via alternate edge: %v", err)
	}
	if grant.StrongETag != etag || grant.MediaURL != alt.server.URL+"/dld/rocky.mkv" {
		t.Fatalf("unexpected grant: etag=%q url=%q", grant.StrongETag, grant.MediaURL)
	}
}

func TestDirectPlayBindingPreservesNulSeparatorsAcrossDBReload(t *testing.T) {
	body := []byte(strings.Repeat("mentalist-bytes-", 256))
	const etag = `"686c4960-b4436939"`
	const rawRep = "torrent-member-v1\x00provider=torbox\x00kind=torbox\x00infohash=71b213fa35d250d298e1851d98cf4adc5095263f\x00fileid=5\x00path=The.Mentalist.S03E20.mkv\x00size=4096"
	origin := newGrantTestOrigin(t, standardGrantTailHandler(body, etag))
	env := newGrantTestEnv(t, origin, func(_ context.Context, _ core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
		return core.DirectPlaySourceResult{
			ReleaseID:            "rel-mentalist",
			EditionRecord:        `{"item":1,"release":"rel-mentalist"}`,
			RepresentationRecord: rawRep,
			ByteLength:           int64(len(body)),
			ContentEncoding:      "identity",
			MediaURL:             origin.server.URL + "/dld/mentalist.mkv",
		}, nil
	}, nil)

	// 1. Round-trip encoding/decoding preserves NUL separators cleanly.
	enc := encodeDirectPlayRecordForDB(rawRep)
	if strings.IndexByte(enc, 0) >= 0 {
		t.Fatalf("encoded DB record must not contain NUL bytes: %q", enc)
	}
	if dec := decodeDirectPlayRecordFromDB(enc); dec != rawRep {
		t.Fatalf("decoded DB record mismatch: got %q want %q", dec, rawRep)
	}

	// 2. Issue a grant, then simulate a legacy NUL-stripped DB row in memory/DB
	// and verify renewal succeeds instead of failing with REPRESENTATION_CHANGED.
	grant, err := env.broker.IssueDirectPlayGrant(context.Background(), frontend.DirectPlayGrantRequest{
		Viewer:    env.viewer,
		Device:    env.device,
		Protocol:  "silo",
		Selection: frontend.DirectPlayGrantSelectionAuto,
		Item:      core.RatingKey(4000059200030020),
		ItemID:    "0000000000000001000e36085bb2c544",
	})
	if err != nil {
		t.Fatalf("IssueDirectPlayGrant: %v", err)
	}
	env.broker.directPlayMu.Lock()
	if rec := env.broker.directPlayGrants[grant.GrantID]; rec != nil && rec.Binding != nil {
		rec.Binding.RepresentationRecord = strings.ReplaceAll(rawRep, "\x00", "")
	}
	env.broker.directPlayMu.Unlock()

	renewed, err := env.broker.RenewDirectPlayGrant(context.Background(), frontend.DirectPlayRenewRequest{
		Viewer:        env.viewer,
		Device:        env.device,
		Protocol:      "silo",
		Item:          core.RatingKey(4000059200030020),
		GrantID:       grant.GrantID,
		RenewalHandle: grant.RenewalHandle,
		Pin: frontend.DirectPlayPin{
			ItemID:           grant.ItemID,
			EditionID:        grant.EditionID,
			RepresentationID: grant.RepresentationID,
			ByteLength:       grant.ByteLength,
			StrongETag:       grant.StrongETag,
			ContentEncoding:  grant.ContentEncoding,
		},
	})
	if err != nil {
		t.Fatalf("RenewDirectPlayGrant failed on legacy NUL-stripped binding: %v", err)
	}
	if renewed.RepresentationID != grant.RepresentationID {
		t.Fatalf("representation_id changed across renew: %q != %q", renewed.RepresentationID, grant.RepresentationID)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
