package plex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// Plex Home (/hubs, /hubs/promoted, /hubs/sections/{id}) is served from
// memory. A screen is built once per viewer and request shape, encoded, and
// stamped with the viewer's revision (frontend.HomeRevision: watch state,
// playlists, watchlist, favorites, exclusions, plus the policy epoch for a
// restricted viewer), the viewer's effective policy, the owner's settings
// and the Home layout. A
// request whose stamp matches is answered from the stored bytes with one
// revision read, whatever the library size; a different stamp is rebuilt on
// the request, so Continue Watching and policy changes are never late.
// Shared inputs (catalogue writes, the epoch for unrestricted viewers, the
// daypart, age) refresh the screen behind the response, one background
// build at a time. The key includes the viewer and the client's rendering
// and shelf scope so each device receives links it can open.
const (
	homeCacheMaxEntries = 256
	homeCacheMaxBytes   = 48 << 20
	// homeRefreshAfter: a screen this old is served and rebuilt behind it.
	homeRefreshAfter = time.Minute
	// homeProvisionalRefresh: after this long the next use of a provisional
	// screen asks for a refresh.
	homeProvisionalRefresh = 5 * time.Second
	// homeMaxStale: rebuild on the request if a refresh is not already running.
	homeMaxStale = 30 * time.Minute
	// homeRefreshQueue bounds pending background rebuilds; one runs at a time.
	homeRefreshQueue   = 64
	homeRefreshTimeout = 30 * time.Second
)

type homeOutcome uint8

// Outcomes are ordered so a section failure takes precedence over provisional rows.
const (
	homeComplete homeOutcome = iota
	homeEmpty
	homeProvisional
	homeFailed
)

// homeBuild is one built Home screen. A failed recommendation read can
// still produce fallback rows. err is reserved for errors sent to clients.
type homeBuild struct {
	err error
	mc  *model.MediaContainer
	// served is the recommender's view of the written rows (impressions).
	served map[string]frontend.Hub
	// section is the personalization context's section (0 = Home).
	section     int
	outcome     homeOutcome
	pluginItems bool
	skipCache   bool
}

type homeBuildFunc func(ctx context.Context, r *http.Request) homeBuild

type homeEntry struct {
	key         string
	route       string
	hard        homeStamp
	soft        string
	body, gz    []byte
	offset      *int
	total       *int
	size        int64
	builtAt     time.Time
	usedAt      time.Time
	outcome     homeOutcome
	generation  uint64
	pluginItems bool
	impressions []homeImpression
	warm        frontend.RatingKey
	section     int
	build       homeBuildFunc
	tmpl        *http.Request // the latest request of this shape, detached
	pr          Request
	queued      bool
	flight      *homeFlight
}

type homeFlight struct {
	hard homeStamp
}

type homeCache struct {
	mu         sync.Mutex
	entries    map[string]*homeEntry
	bytes      int64
	generation uint64
	queue      chan string
}

func newHomeCache() *homeCache {
	return &homeCache{entries: map[string]*homeEntry{}, queue: make(chan string, homeRefreshQueue)}
}

// serveHome answers a Home route from the viewer's cached screen, or builds,
// writes and stores it.
func (s *Server) serveHome(w http.ResponseWriter, r *http.Request, route string, build homeBuildFunc) {
	ctx := r.Context()
	pr := FromContext(ctx)
	w.Header().Add("Vary", "X-Plex-Language, X-Plex-Accept-Language, Accept-Language")
	head := r.Method == http.MethodHead
	uncached := func() {
		if head {
			s.writeHomeHead(w, r)
			return
		}
		s.writeHomeBuild(w, r, build(ctx, r))
	}
	if s.homeCache() == nil || pr == nil || pr.User == nil || s.liveSessionOnClient(pr) {
		uncached()
		return
	}
	rev, ok, err := s.homeRevision(ctx, pr.User)
	if !ok || err != nil {
		uncached()
		return
	}
	key := s.homeKey(route, r, pr)
	hard, soft := s.homeStamps(pr, rev)
	hard.recommendations = s.sectionRecommendationRevision(route, pr.User.ID)
	c := s.homeCache()
	now := time.Now()
	c.mu.Lock()
	e := c.entries[key]
	if e != nil && e.hard.matches(hard, e.pluginItems) {
		age := now.Sub(e.builtAt)
		refreshing := e.flight != nil && e.flight.hard == hard
		if age < homeMaxStale || refreshing {
			e.usedAt = now
			if !head {
				e.tmpl, e.pr = detachedTemplate(r, pr)
			}
			stale := e.soft != soft || age >= homeRefreshAfter || e.outcome == homeProvisional && age >= homeProvisionalRefresh
			body, gz, offset, total := e.body, e.gz, e.offset, e.total
			impressions, warm, section := e.impressions, e.warm, e.section
			c.mu.Unlock()
			if head {
				s.writeBody(w, r, http.StatusOK, body, gz, offset, total)
				return
			}
			if stale && !refreshing {
				s.queueHomeRefresh(key)
			}
			s.writeBody(w, r, http.StatusOK, body, gz, offset, total)
			s.recordCompactImpressions(pr, s.hubContext(pr, section), impressions)
			s.warmKey(ctx, pr, warm)
			return
		}
	}
	if head {
		c.mu.Unlock()
		s.writeHomeHead(w, r)
		return
	}
	c.generation++
	generation := c.generation
	c.mu.Unlock()
	b := s.buildHomeScreen(r, build)
	if b.err != nil {
		writePluginShelfError(w, b.err)
		return
	}
	tmpl, prc := detachedTemplate(r, pr)
	e, err = s.prepareHomeEntry(r, b, homeEntry{key: key, route: route, hard: hard, soft: soft,
		generation: generation, build: build, tmpl: tmpl, pr: prc})
	if err != nil {
		s.log.Error("encode response", "path", r.URL.Path, "err", err)
		writeHTTPError(w, http.StatusInternalServerError)
		return
	}
	if b.skipCache || b.outcome == homeFailed {
		w.Header().Set("Cache-Control", "no-store")
	}
	s.writeBody(w, r, http.StatusOK, e.body, e.gz, e.offset, e.total)
	s.collectHomeEntryFacts(r, b, e)
	s.recordCompactImpressions(pr, s.hubContext(pr, e.section), e.impressions)
	s.warmKey(ctx, pr, e.warm)
	if !b.skipCache {
		s.storeHome(ctx, e)
	}
}

// prepareHomeEntry encodes and stamps a screen for either publication path.
func (s *Server) prepareHomeEntry(r *http.Request, b homeBuild, e homeEntry) (*homeEntry, error) {
	body, err := s.encodeResponse(r, b.mc)
	if err != nil {
		return nil, err
	}
	e.body, e.gz = body, gzipBody(body)
	e.offset, e.total = b.mc.Offset, b.mc.TotalSize
	e.builtAt = time.Now()
	e.usedAt = e.builtAt
	e.outcome, e.pluginItems, e.section = b.outcome, b.pluginItems, b.section
	if e.outcome == homeComplete && len(b.mc.Hub) == 0 {
		e.outcome = homeEmpty
	}
	return &e, nil
}

func (s *Server) collectHomeEntryFacts(r *http.Request, b homeBuild, e *homeEntry) {
	e.impressions = s.impressionHubs(r.Context(), FromContext(r.Context()), b.mc.Hub, b.served)
	e.warm, _ = firstBrowseWarmKey(b.mc.Hub)
}

// A HEAD probe can send representation headers without producing the
// representation. Content-Length and paging headers require a built screen.
func (s *Server) writeHomeHead(w http.ResponseWriter, r *http.Request) {
	pr := FromContext(r.Context())
	if pr.versionErr != nil {
		writeHTTPError(w, http.StatusServiceUnavailable)
		return
	}
	h := w.Header()
	h.Set("Content-Type", pr.Format.ContentType())
	if h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", "no-cache")
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) homeRevision(ctx context.Context, viewer *frontend.User) (frontend.HomeRevision, bool, error) {
	if viewer == nil {
		return s.exp().HomeRevision(ctx, nil)
	}
	type snapshot struct {
		revision  frontend.HomeRevision
		supported bool
	}
	value, err := reqmemo.Do(ctx, fmt.Sprintf("plex:home-revision:%p:%d", s, viewer.ID), func() (snapshot, error) {
		revision, supported, err := s.exp().HomeRevision(ctx, viewer)
		return snapshot{revision, supported}, err
	})
	return value.revision, value.supported, err
}

type homePluginReadKey struct{}

// A plugin sync invalidates screens whose contents came from plugin items.
func markHomePluginRead(ctx context.Context) {
	if read, ok := ctx.Value(homePluginReadKey{}).(*atomic.Bool); ok {
		read.Store(true)
	}
}

func (s *Server) buildHomeScreen(r *http.Request, build homeBuildFunc) homeBuild {
	defer frontend.MeasureWait(r.Context(), "rows.build")()
	var read atomic.Bool
	ctx := context.WithValue(s.exp().NoProviderWait(r.Context()), homePluginReadKey{}, &read)
	b := build(ctx, r.WithContext(ctx))
	b.pluginItems = read.Load()
	if b.err != nil {
		return b
	}
	for _, h := range b.mc.Hub {
		for _, item := range h.Metadata {
			if key, err := frontend.ParseRatingKey(item.RatingKey); err == nil && key.IsPluginKey() {
				b.pluginItems = true
			}
		}
	}
	return b
}

// writeHomeBuild writes an uncached build exactly as the handler always did.
func (s *Server) writeHomeBuild(w http.ResponseWriter, r *http.Request, b homeBuild) {
	if b.err != nil {
		writePluginShelfError(w, b.err)
		return
	}
	if b.skipCache || b.outcome == homeFailed {
		w.Header().Set("Cache-Control", "no-store")
	}
	pr := FromContext(r.Context())
	s.write(w, r, b.mc)
	s.recordImpressions(r.Context(), pr, s.hubContext(pr, b.section), b.mc.Hub, b.served)
	s.warmBrowseLink(r.Context(), pr, b.mc.Hub)
}

// liveSessionOnClient reports a live playback session of this viewer on
// this client: its rows render the session's probed media, so they are
// built fresh and not stored.
func (s *Server) liveSessionOnClient(pr *Request) bool {
	if s.playback() == nil || pr.ClientID == "" {
		return false
	}
	for _, ps := range s.playback().Sessions() {
		if ps != nil && ps.UserID == pr.User.ID && ps.ClientID == pr.ClientID {
			return true
		}
	}
	return false
}

// homeKey includes the request scope used by shelf generation links,
// along with the route, query, paging, format and effective client profile.
func (s *Server) homeKey(route string, r *http.Request, pr *Request) string {
	q := url.Values{}
	for k, vs := range r.URL.Query() {
		switch strings.ToLower(k) {
		case "x-plex-token", "x-plex-client-identifier", "x-plex-session-identifier", "x-plex-device-name":
			continue
		}
		// selectHomeHubs treats identifiers as a set. Preserve value order
		// for other options, including those read with Values.Get.
		if k == "identifier" {
			vs = append([]string(nil), vs...)
			sort.Strings(vs)
		}
		q[k] = vs
	}
	caps := s.clientCaps(pr)
	caps.ClientID, caps.DeviceName = "", ""
	capsJSON, _ := json.Marshal(caps)
	h := sha256.New()
	for _, part := range []string{route, strconv.FormatInt(pr.User.ID, 10), q.Encode(), strconv.Itoa(int(pr.Format)),
		strconv.Itoa(pr.Start), strconv.Itoa(pr.Size), strconv.FormatBool(pr.HasPage), strconv.FormatBool(pr.Remote),
		pr.Product, pr.Version, pr.Platform, pr.PlatformVersion, pr.Device, pr.Model,
		pr.Language, pr.ProfileExtra, pr.ClientCapabilities, string(capsJSON), strconv.FormatBool(pr.hideUnwatchedEpisodeCounts)} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	if pr.RowLocale != "" && pr.RowLocale != "en" {
		h.Write([]byte(pr.RowLocale))
	}
	return hex.EncodeToString(h.Sum(nil))
}

type recommendationRevisionSource interface {
	RecommendationRevision(viewerID int64) uint64
}

func (s *Server) sectionRecommendationRevision(route string, viewerID int64) uint64 {
	if !strings.HasPrefix(route, "hubs/sections/") {
		return 0
	}
	if source, ok := s.recommender().(recommendationRevisionSource); ok {
		return source.RecommendationRevision(viewerID)
	}
	return 0
}

type homeStamp struct {
	authorization   string
	recommendations uint64
	kindSync        uint64
}

func (s homeStamp) matches(other homeStamp, pluginItems bool) bool {
	return s.authorization == other.authorization && s.recommendations == other.recommendations && (!pluginItems || s.kindSync == other.kindSync)
}

// homeStamps returns the hard stamp (a mismatch rebuilds on the request)
// and the soft one (a mismatch refreshes behind the response).
func (s *Server) homeStamps(pr *Request, rev frontend.HomeRevision) (homeStamp, string) {
	restricted := s.viewerRestricted(pr.User)
	userJSON, _ := json.Marshal(pr.User)
	var layout, config, catalog, libs, kindSync uint64
	if fn := s.getHost().PageFreshness; fn != nil {
		f := fn()
		layout, config, catalog, libs, kindSync = f.Layout, f.Config, f.Catalog, f.Libraries, f.KindSync
	}
	hard := rev.Viewer + "|" + strconv.FormatUint(layout, 36) + "|" + strconv.FormatUint(config, 36) + "|" + strconv.FormatUint(libs, 36) + "|" + strconv.FormatBool(restricted) + "|" + strconv.FormatBool(pr.User.Delegated) + "|" + string(userJSON)
	soft := strconv.FormatUint(catalog, 36)
	if restricted {
		hard += "|" + strconv.FormatInt(rev.Policy, 36)
	} else {
		soft += "|" + strconv.FormatInt(rev.Policy, 36)
	}
	hc := s.hubContext(pr, 0)
	soft += "|" + hc.Daypart + "|" + strconv.FormatBool(hc.Weekend) + "|" + hc.Now.Format("2006-01-02T15")
	return homeStamp{authorization: hard, kindSync: kindSync}, soft
}

// detachedTemplate keeps what a background rebuild needs from a request:
// its URL and headers, without its body or context.
func detachedTemplate(r *http.Request, pr *Request) (*http.Request, Request) {
	t := &http.Request{Method: http.MethodGet, URL: r.URL, Header: r.Header.Clone(), Host: r.Host, RemoteAddr: r.RemoteAddr, Proto: r.Proto, ProtoMajor: r.ProtoMajor, ProtoMinor: r.ProtoMinor}
	return t, *pr
}

func (s *Server) storeHome(ctx context.Context, e *homeEntry) {
	if e.outcome == homeFailed {
		return
	}
	e.size = int64(len(e.body)+len(e.gz)) + 2048
	for _, r := range e.impressions {
		e.size += int64(len(r.id)+len(r.title)) + 8*int64(len(r.keys)) + 64
	}
	c := s.homeCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || e.size > homeCacheMaxBytes/8 {
		return
	}
	old := c.entries[e.key]
	if e.flight != nil {
		// A refresh may only publish while its entry still owns the flight.
		if old == nil || old.flight != e.flight {
			return
		}
		e.usedAt, e.tmpl, e.pr = old.usedAt, old.tmpl, old.pr
	}
	if old != nil {
		// Compare build starts so a slow build cannot undo a newer publication.
		if old.generation > e.generation || old.hard.recommendations > e.hard.recommendations {
			return
		}
		if e.outcome == homeProvisional && old.outcome < homeProvisional && old.hard.matches(e.hard, old.pluginItems) {
			return
		}
		c.bytes -= old.size
		e.queued, e.flight = old.queued, old.flight
		delete(c.entries, e.key)
	}
	for len(c.entries) >= homeCacheMaxEntries || c.bytes+e.size > homeCacheMaxBytes {
		var victim *homeEntry
		for _, o := range c.entries {
			if victim == nil || o.usedAt.Before(victim.usedAt) {
				victim = o
			}
		}
		if victim == nil {
			break
		}
		c.bytes -= victim.size
		delete(c.entries, victim.key)
	}
	c.entries[e.key] = e
	c.bytes += e.size
}

func (s *Server) queueHomeRefresh(key string) {
	c := s.homeCache()
	c.mu.Lock()
	e := c.entries[key]
	if e == nil || e.queued {
		c.mu.Unlock()
		return
	}
	e.queued = true
	c.mu.Unlock()
	select {
	case c.queue <- key:
	default:
		c.mu.Lock()
		if e := c.entries[key]; e != nil {
			e.queued = false
		}
		c.mu.Unlock()
	}
}

// homeRefresher handles soft refreshes prompted by a request.
func (s *Server) homeRefresher() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case key := <-s.homeCache().queue:
			s.refreshHome(key)
		}
	}
}

func (s *Server) refreshHome(key string) {
	c := s.homeCache()
	c.mu.Lock()
	e := c.entries[key]
	if e == nil {
		c.mu.Unlock()
		return
	}
	e.queued = false
	build, tmpl, prc := e.build, e.tmpl, e.pr
	c.generation++
	generation := c.generation
	route, recorded := e.route, e.hard
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(s.ctx, homeRefreshTimeout)
	defer cancel()
	ctx = withRequest(ctx, &prc)
	if s.plexMetaOn() {
		ctx = frontend.WithPlexSaferRating(ctx)
	}
	ctx = reqmemo.With(ctx)
	pr := FromContext(ctx)
	rev, ok, err := s.homeRevision(ctx, pr.User)
	if !ok || err != nil {
		return
	}
	hard, soft := s.homeStamps(pr, rev)
	hard.recommendations = s.sectionRecommendationRevision(route, pr.User.ID)
	if strings.HasPrefix(route, "hubs/sections/") && !recorded.matches(hard, e.pluginItems) {
		// The next request can build under the current model and layout.
		return
	}
	flight := &homeFlight{hard: hard}
	c.mu.Lock()
	if c.entries[key] != e || e.flight != nil {
		c.mu.Unlock()
		return
	}
	e.flight = flight
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if cur := c.entries[key]; cur != nil && cur.flight == flight {
			cur.flight = nil
		}
		c.mu.Unlock()
	}()
	r := tmpl.WithContext(ctx)
	b := s.buildHomeScreen(r, build)
	if b.err != nil || b.skipCache || b.outcome == homeFailed || ctx.Err() != nil {
		return
	}
	entry, err := s.prepareHomeEntry(r, b, homeEntry{key: key, route: route, hard: hard, soft: soft,
		generation: generation, build: build, flight: flight})
	if err == nil {
		s.collectHomeEntryFacts(r, b, entry)
		s.storeHome(ctx, entry)
	}
}

// gzipBody precompresses a stored body the way writeBody would.
func gzipBody(body []byte) []byte {
	if len(body) <= 1024 {
		return nil
	}
	var buf bytes.Buffer
	_ = writeGzip(&buf, body)
	return buf.Bytes()
}

// homeImpression is one written row as recordImpressions reports it: the
// row's identity and its item keys (the recommender reads nothing else).
type homeImpression struct {
	id, title string
	keys      []frontend.RatingKey
}

// impressionHubs is what recordImpressions reports for the written rows.
func (s *Server) impressionHubs(ctx context.Context, pr *Request, written []model.Hub, served map[string]frontend.Hub) []homeImpression {
	if _, ok := s.recommender().(frontend.ImpressionSink); !ok || pr.User == nil {
		return nil
	}
	out := make([]homeImpression, 0, len(written))
	for _, mh := range written {
		h, ok := served[mh.HubIdentifier]
		if !ok {
			continue
		}
		items := s.filterAllowed(ctx, pr.User, h.Items)
		keys := make([]frontend.RatingKey, len(items))
		for i := range items {
			keys[i] = items[i].Key
		}
		out = append(out, homeImpression{id: h.ID, title: h.Title, keys: keys})
	}
	return out
}

func (s *Server) recordCompactImpressions(pr *Request, hc frontend.HubContext, rows []homeImpression) {
	sink, ok := s.recommender().(frontend.ImpressionSink)
	if !ok || pr.User == nil || len(rows) == 0 {
		return
	}
	hubs := make([]frontend.Hub, len(rows))
	for i, r := range rows {
		items := make([]frontend.Title, len(r.keys))
		for j, k := range r.keys {
			items[j].Key = k
		}
		hubs[i] = frontend.Hub{ID: r.id, Title: r.title, Items: items}
	}
	sink.RecordImpressions(pr.User, hc, hubs)
}

func (s *Server) warmKey(ctx context.Context, pr *Request, key frontend.RatingKey) {
	if key == 0 || pr == nil || pr.User == nil || libraryToolClient(pr) {
		return
	}
	if pw, ok := s.playback().(frontend.Prewarmer); ok {
		pw.Prewarm(frontend.DetachQueryStats(context.WithoutCancel(ctx)), pr.User, key, s.clientCaps(pr), frontend.PrewarmOptions{Reason: frontend.PrewarmBrowse})
	}
}

// BackgroundBusy is how many Home screens are queued for or being rebuilt
// behind a response: the performance gate waits for none before each
// measured request.
func (s *Server) BackgroundBusy() int {
	if s.homeCache() == nil {
		return 0
	}
	c := s.homeCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.queue)
	for _, e := range c.entries {
		if e.queued || e.flight != nil {
			n++
		}
	}
	return n
}
