package mediabrowser

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

type mediaHomeCache struct {
	mu      sync.Mutex
	entries map[string]*mediaHomeEntry
}

type mediaHomeEntry struct {
	hard     mediaHomeStamp
	soft     frontend.PageFreshness
	at       time.Time
	flight   *mediaHomeFlight
	page     *mediaHomePage
	partial  *mediaHomePage
	failedAt time.Time
}

type mediaHomeStamp struct {
	freshness frontend.PageFreshness
	listing   string
	model     uint64
}

type mediaHomeFlight struct {
	cancel  context.CancelFunc
	updated chan struct{}
	turn    frontend.HomeTurn
}

type mediaHomePage struct {
	header  http.Header
	code    int
	body    []byte
	until   time.Time
	checks  responseexpiry.Checks
	deliver func(*http.Request)
}

// mediaHomeRowTimeoutKey marks a Home build in which a row read ran out of
// time. That row is not waiting on deferred work that will settle, so the
// page is not kept.
type mediaHomeRowTimeoutKey struct{}

func mediaHomeStamps(f frontend.PageFreshness) (frontend.PageFreshness, frontend.PageFreshness) {
	soft := frontend.PageFreshness{Images: f.Images, Screens: f.Screens}
	f.Images, f.Screens = 0, 0
	return f, soft
}

func homeListing(ctx context.Context, experience frontend.Experience, viewer *frontend.Viewer) (string, bool, error) {
	source, ok := experience.(interface {
		HomeRevision(context.Context, *frontend.Viewer) (frontend.HomeRevision, bool, error)
	})
	if !ok {
		return "", false, nil
	}
	revision, supported, err := source.HomeRevision(ctx, viewer)
	return fmt.Sprintf("%s|%d|%d", revision.MembershipStamp(), revision.Policy, revision.Recommendations), supported, err
}

// The route already ran authentication and checked the current viewer before
// admitting a detached job. Include client shape and origin in its key.
func (i *instance) homeRoute(next http.HandlerFunc, latest bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(frontend.WithHomeSourceReporter(r.Context(), i.host.ReportHomeSourceFailure))
		v, _, err := i.viewer(r)
		if err != nil || !frontend.HasHomeResponseBudget(r.Context()) || i.host.PageFreshness == nil {
			next(w, r)
			return
		}
		viewer, _ := json.Marshal(v)
		address, _, _ := net.SplitHostPort(r.RemoteAddr)
		if i.host.ClientIP != nil {
			ip, _ := i.host.ClientIP(r)
			address = ip.String()
		}
		origin, _ := resolveRequestOrigin(r, i.host.Origin)
		key := fmt.Sprintf("%s|%v|%s|%v|%s", browseCacheKey(frontend.PageFreshness{}, r), origin, address, device(r), viewer)
		listing, supported, err := homeListing(r.Context(), i.host.Experience, v)
		if err != nil {
			i.writePendingMediaHome(w, r, nil, latest)
			return
		}
		freshness, soft := mediaHomeStamps(i.host.PageFreshness())
		hard := mediaHomeStamp{freshness: freshness, listing: listing}
		if supported {
			hard.freshness.Watch = 0
		} else if revision := i.host.RecommendationRevision; revision != nil {
			hard.model = revision(v.ID)
		}
		c := &i.homeBuilds
		c.mu.Lock()
		if c.entries == nil {
			c.entries = make(map[string]*mediaHomeEntry)
		}
		e := c.entries[key]
		if e == nil {
			if len(c.entries) >= browseCacheLimit {
				var oldest string
				var at time.Time
				for k, candidate := range c.entries {
					if candidate.flight == nil && (oldest == "" || candidate.at.Before(at)) {
						oldest, at = k, candidate.at
					}
				}
				if oldest == "" {
					c.mu.Unlock()
					i.writePendingMediaHome(w, r, nil, latest)
					return
				}
				delete(c.entries, oldest)
			}
			e = &mediaHomeEntry{hard: hard, soft: soft, at: time.Now()}
			c.entries[key] = e
		}
		if e.hard != hard {
			e.hard, e.soft, e.page, e.partial = hard, soft, nil, nil
			e.failedAt = time.Time{}
			if e.flight != nil {
				e.flight.cancel()
			}
		}
		cachedPage := e.page
		c.mu.Unlock()
		valid := cachedPage != nil && responseexpiry.Valid(cachedPage.until, i.host.BrowseClock()) && cachedPage.checks.Valid(r.Context())

		c.mu.Lock()
		if c.entries[key] != e {
			c.mu.Unlock()
			i.writePendingMediaHome(w, r, nil, latest)
			return
		}
		// Another request of this shape can have seen a newer stamp. What is
		// built for that one is good for this one too.
		hard = e.hard
		if e.page == cachedPage && !valid {
			e.page = nil
		}
		var started *mediaHomeStamp // what this request last began a build for
		// begin starts a build unless one runs. The caller holds c.mu.
		begin := func() {
			if r.Method != http.MethodGet || e.flight != nil || time.Since(e.failedAt) < 5*time.Second {
				return
			}
			stamp := e.hard
			started = &stamp
			ctx, cancel := context.WithCancel(i.life)
			f := &mediaHomeFlight{cancel: cancel, updated: make(chan struct{})}
			e.flight = f
			e.soft = soft
			p, _ := r.Context().Value(principalKey{}).(principal)
			ctx = reqmemo.With(frontend.WithRequestMemo(frontend.WithQuietIdentity(context.WithValue(ctx, principalKey{}, p))))
			template := r.Clone(ctx)
			template.Method = http.MethodGet
			if !i.startBackground(func(context.Context) { i.buildMediaHome(ctx, template, next, e, f) }) {
				cancel()
				e.flight = nil
			}
		}
		if e.page == nil || e.soft != soft || time.Since(e.at) >= time.Minute {
			begin()
		}
		c.mu.Unlock()

		cutoff, stop := frontend.HomeResponseCutoff(r.Context())
		defer stop()
		expired := false
		var joined *mediaHomeFlight
		var left func(context.Context)
		for {
			c.mu.Lock()
			if e.page == nil && !expired && (started == nil || *started != e.hard) {
				// The build this request found, or began, was for an older
				// stamp and ended without a page.
				begin()
			}
			page, partial, flight := e.page, e.partial, e.flight
			var updated <-chan struct{}
			if flight != nil {
				updated = flight.updated
			}
			c.mu.Unlock()
			if page != nil && (page.code != http.StatusOK || responseexpiry.Valid(page.until, i.host.BrowseClock()) && page.checks.Valid(r.Context())) {
				// Cached pending pages are reused until their inputs settle.
				// They remain no-store to clients.
				if page == cachedPage && page.code == http.StatusOK {
					perftrace.CacheHit(r.Context())
				}
				for name, values := range page.header {
					w.Header()[name] = values
				}
				w.WriteHeader(page.code)
				if r.Method != http.MethodHead {
					_, err := w.Write(page.body)
					if err == nil && page.deliver != nil && r.Context().Err() == nil {
						page.deliver(r)
					}
				}
				return
			}
			var body []byte
			if partial != nil && responseexpiry.Valid(partial.until, i.host.BrowseClock()) && partial.checks.Valid(r.Context()) {
				body = partial.body
				frontend.PublishHomePartial(r.Context(), body)
			}
			if updated != nil && !expired {
				if flight != joined {
					joined, left = flight, flight.turn.Awaited()
				}
				select {
				case <-updated:
				case <-cutoff:
					expired = true
				case <-r.Context().Done():
				}
				if r.Context().Err() != nil {
					left(r.Context())
					if !expired {
						return
					}
				}
				continue
			}
			i.writePendingMediaHome(w, r, body, latest)
			return
		}
	}
}

func (i *instance) writePendingMediaHome(w http.ResponseWriter, r *http.Request, body []byte, latest bool) {
	if len(body) == 0 {
		if latest {
			body = []byte("[]")
		} else {
			body, _ = json.Marshal(i.queryResult([]any{}, 0, 0))
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

type mediaHomeWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (w *mediaHomeWriter) Header() http.Header { return w.header }
func (w *mediaHomeWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}
func (w *mediaHomeWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(p)
}

func (i *instance) buildMediaHome(parent context.Context, r *http.Request, next http.HandlerFunc, e *mediaHomeEntry, f *mediaHomeFlight) {
	c := &i.homeBuilds
	hardFailure := false
	var pending atomic.Bool
	defer func() {
		if err := recover(); err != nil {
			hardFailure = true
			if i.host.Log != nil {
				i.host.Log.Error("Home build failed", "route", r.URL.Path, "error", err)
			}
		}
		superseded := parent.Err() != nil
		f.cancel()
		c.mu.Lock()
		e.flight = nil
		if hardFailure && !pending.Load() && !superseded {
			e.failedAt = time.Now()
		} else {
			e.failedAt = time.Time{}
		}
		close(f.updated)
		c.mu.Unlock()
	}()
	if number, err := ids.ParseGUID(ids.View, firstLibraryParent(r)); err == nil && ids.PersonalView(number) {
		// A personal folder's page waits for the shelf build here. Waiting with
		// a slot taken could leave the shelf build without one.
		if v, _, err := i.viewer(r); err == nil && v != nil {
			i.personalByNumber(r.WithContext(frontend.WithHomeTurn(r.Context(), &f.turn)), v, number)
		}
	}
	ctx, finish, ok := frontend.StartHomeBuild(parent, &f.turn, func(row string) {
		if i.host.Log != nil {
			i.host.Log.Warn("Home took too long to build", "protocol", i.protocol, "route", r.URL.Path, "row", row, "problem", "home-build-timeout")
		}
	})
	if !ok {
		return
	}
	defer finish()
	ctx, expiry := i.host.TrackScopedBrowseExpiry(ctx)
	ctx = frontend.WithFullHomeWorkPending(frontend.WithHomeSourceReporter(ctx, i.host.ReportHomeSourceFailure), func() { pending.Store(true) })
	var rowTimedOut atomic.Bool
	ctx = context.WithValue(ctx, mediaHomeRowTimeoutKey{}, &rowTimedOut)
	var deliver func(*http.Request)
	ctx = context.WithValue(ctx, mediaHomeDeliveryKey{}, &deliver)
	ctx = frontend.WithHomePartial(ctx, func(body []byte) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if ctx.Err() == nil && len(body) <= browseCacheMaxBody {
			e.partial = &mediaHomePage{body: body, until: expiry.Until(), checks: expiry.DeliveryChecks()}
			close(f.updated)
			f.updated = make(chan struct{})
		}
	})
	w := &mediaHomeWriter{header: make(http.Header)}
	next(w, r.WithContext(ctx))
	until, err := expiry.Resolve(ctx)
	hardFailure = w.code >= 500 || err != nil || ctx.Err() == context.DeadlineExceeded
	checks := expiry.DeliveryChecks()
	if expiry.Partial() {
		pending.Store(true)
	}
	if err != nil || !checks.Valid(ctx) || !responseexpiry.Valid(until, i.host.BrowseClock()) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || w.code == 0 {
		return
	}
	if pending.Load() && w.code == http.StatusOK && !rowTimedOut.Load() {
		// Only deferred work is missing. Keep the page until some of it
		// settles (core.HomeWorkSettled): building again before then reads
		// the same unfinished inputs. Clients still must not store it.
		expiry.MarkPartial()
		header := w.header.Clone()
		header.Set("Cache-Control", "no-store")
		header.Del("ETag")
		e.page = &mediaHomePage{header: header, code: w.code, body: w.body.Bytes(), until: until, checks: expiry.Checks(), deliver: deliver}
		// The work can settle before a waiting request reads the page. It
		// still answers better than an empty list.
		e.partial = &mediaHomePage{body: w.body.Bytes(), until: until, checks: checks}
		e.at = time.Now()
		return
	}
	if pending.Load() || w.code >= 500 {
		if w.code == http.StatusOK {
			e.partial = &mediaHomePage{body: w.body.Bytes(), until: until, checks: checks}
		}
		return
	}
	e.page = &mediaHomePage{header: w.header, code: w.code, body: w.body.Bytes(), until: until, checks: checks, deliver: deliver}
	e.partial = nil
	e.at = time.Now()
}

func publishMediaHomeRow(r *http.Request, body any) {
	if frontend.FullHomeBuild(r.Context()) {
		if data, err := json.Marshal(body); err == nil {
			frontend.PublishHomePartial(r.Context(), data)
		}
	}
}

type mediaHomeDeliveryKey struct{}

func readMediaHomeRow[T any](r *http.Request, name string, read func(*http.Request) T) (T, bool) {
	if !frontend.FullHomeBuild(r.Context()) {
		return read(r), true
	}
	frontend.SetHomeBuildStage(r.Context(), name)
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	row := read(r.WithContext(ctx))
	if ctx.Err() == nil {
		return row, true
	}
	if timedOut, ok := r.Context().Value(mediaHomeRowTimeoutKey{}).(*atomic.Bool); ok {
		timedOut.Store(true)
	}
	frontend.ReportHomeWorkPending(r.Context())
	var empty T
	return empty, false
}
