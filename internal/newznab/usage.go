package newznab

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

// newznab_usage breaks newznab_budget's real request counts down by why
// each request was made (core.IndexerPurpose*). It is its own component
// so the newznab migrations upgrade fixtures pin stay untouched. Rows
// follow the budget's retention (Prune).
//
// newznab_identity_usage records credential-free outbound request counts by
// request type, effective identity profile, and route (direct vs Prowlarr /
// redirect) in its own component so pinned newznab_usage versions stay intact.
func init() {
	store.Register("newznab_usage", 2, `
CREATE TABLE newznab_request_usage (
  at BIGINT NOT NULL,
  indexer_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  background INTEGER NOT NULL,
  count INTEGER NOT NULL,
  PRIMARY KEY (at, indexer_id, kind, background)
);`)
	store.Register("newznab_usage", 1, `
CREATE TABLE newznab_usage (
  indexer_id TEXT NOT NULL,
  day TEXT NOT NULL,
  purpose TEXT NOT NULL,
  hits INTEGER NOT NULL DEFAULT 0,
  grabs INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (indexer_id, day, purpose)
);`)
	store.Register("newznab_identity_usage", 1, `
CREATE TABLE newznab_identity_usage (
  indexer_id TEXT NOT NULL,
  day TEXT NOT NULL,
  request_type TEXT NOT NULL,
  profile TEXT NOT NULL,
  route TEXT NOT NULL,
  count INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (indexer_id, day, request_type, profile, route)
);`)
}

// Credential-free request types and outbound routes reported in test results
// and indexer activity details.
const (
	RequestTypeCaps        = "caps"
	RequestTypeTest        = "test"
	RequestTypeSearch      = "search"
	RequestTypeFeed        = "feed"
	RequestTypeBackground  = "background"
	RequestTypeNZBGrab     = "nzb_grab"
	RequestTypeTorrentGrab = "torrent_grab"

	RouteDirect           = "direct"
	RouteRedirect         = "redirect"
	RouteProwlarr         = "prowlarr"
	RouteProwlarrRedirect = "prowlarr_redirect"
)

// TestReport summarizes the effective identity profile, request type, and
// route used by a manual indexer or capabilities test without exposing URLs,
// API keys, cookies, or header values.
type TestReport struct {
	Profile     string `json:"profile,omitempty"`
	RuleID      string `json:"ruleId,omitempty"`
	UserAgent   string `json:"userAgent,omitempty"`
	RequestType string `json:"requestType,omitempty"`
	Route       string `json:"route,omitempty"`
}

// IdentityRequestCount is one credential-free slice of an indexer's outbound
// HTTP requests by request type, effective identity profile, and route.
type IdentityRequestCount struct {
	RequestType string `json:"requestType"`
	Profile     string `json:"profile"`
	Route       string `json:"route"`
	Count       int64  `json:"count"`
}

type identityReqKey struct {
	reqType string
	profile string
	route   string
}

type identityDayKey struct {
	day string
	identityReqKey
}

type identityRequestTypeCtxKey struct{}

func withIdentityRequestType(ctx context.Context, reqType string) context.Context {
	return context.WithValue(ctx, identityRequestTypeCtxKey{}, reqType)
}

func identityRequestType(ctx context.Context) string {
	if explicit, ok := ctx.Value(identityRequestTypeCtxKey{}).(string); ok && explicit != "" {
		return sanitizeIdentityRequestType(explicit)
	}
	if _, caps := ctx.Value(capsRequestKey{}).(bool); caps {
		return RequestTypeCaps
	}
	switch core.IndexerPurpose(ctx) {
	case core.IndexerPurposeTest:
		return RequestTypeTest
	case core.IndexerPurposeFeed:
		return RequestTypeFeed
	}
	if backgroundSearch(ctx) {
		return RequestTypeBackground
	}
	switch usagePurpose(ctx) {
	case core.IndexerPurposeWarmup, core.IndexerPurposeAvailability:
		return RequestTypeBackground
	}
	return RequestTypeSearch
}

type identityObserverCtxKey struct{}

type identityObserver struct {
	mu   sync.Mutex
	rep  TestReport
	seen bool
}

func withIdentityObserver(ctx context.Context) (context.Context, *identityObserver) {
	obs := &identityObserver{}
	return context.WithValue(ctx, identityObserverCtxKey{}, obs), obs
}

func (o *identityObserver) record(id config.Identity, profile, reqType, route string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.rep = TestReport{
		Profile:     profile,
		RuleID:      id.RuleID,
		UserAgent:   id.UserAgent,
		RequestType: reqType,
		Route:       route,
	}
	o.seen = true
}

func (o *identityObserver) report(fallback TestReport) TestReport {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.seen {
		return o.rep
	}
	return fallback
}

func sanitizeIdentityProfile(profile string) string {
	p := strings.ToLower(strings.TrimSpace(profile))
	if _, ok := config.LookupProfile(p); ok {
		return p
	}
	return "ether"
}

func sanitizeIdentityRequestType(rt string) string {
	switch rt {
	case RequestTypeCaps, RequestTypeTest, RequestTypeSearch, RequestTypeFeed, RequestTypeBackground, RequestTypeNZBGrab, RequestTypeTorrentGrab:
		return rt
	default:
		return RequestTypeSearch
	}
}

func sanitizeIdentityRoute(route string) string {
	switch route {
	case RouteDirect, RouteRedirect, RouteProwlarr, RouteProwlarrRedirect:
		return route
	default:
		return RouteDirect
	}
}

func (c *Client) setProwlarrURL(u string) {
	c.cfgMu.Lock()
	c.prowlarrURL = strings.TrimSpace(u)
	c.cfgMu.Unlock()
}

func (c *Client) isProwlarr() bool {
	c.cfgMu.RLock()
	cfg := c.cfg
	purl := c.prowlarrURL
	c.cfgMu.RUnlock()
	if isProwlarrIndexer(cfg) {
		return true
	}
	return purl != "" && cfg.URL != "" && safefetch.SameOrigin(purl, cfg.URL)
}

func (c *Client) classifyRoute(initialURL string, redirected bool) string {
	prowlarr := c.isProwlarr()
	if !prowlarr {
		c.cfgMu.RLock()
		purl := c.prowlarrURL
		c.cfgMu.RUnlock()
		if purl != "" && initialURL != "" && safefetch.SameOrigin(purl, initialURL) {
			prowlarr = true
		}
	}
	if prowlarr {
		if redirected {
			return RouteProwlarrRedirect
		}
		return RouteProwlarr
	}
	if redirected {
		return RouteRedirect
	}
	return RouteDirect
}

// recordIdentityRequest records one outbound HTTP request's sanitized profile,
// request type, and route. It never stores or logs URLs, keys, or header values.
func (c *Client) recordIdentityRequest(ctx context.Context, id config.Identity, reqType, route string) {
	profile := sanitizeIdentityProfile(id.Profile)
	rt := sanitizeIdentityRequestType(reqType)
	r := sanitizeIdentityRoute(route)
	key := identityDayKey{day: c.today(), identityReqKey: identityReqKey{reqType: rt, profile: profile, route: r}}
	obs, _ := ctx.Value(identityObserverCtxKey{}).(*identityObserver)
	if obs != nil {
		obs.record(id, profile, rt, r)
	}
	if c.db == nil {
		c.budgetMu.Lock()
		if c.memIdentity == nil {
			c.memIdentity = map[identityDayKey]int64{}
		}
		c.memIdentity[key]++
		c.budgetMu.Unlock()
		return
	}
	if obs != nil {
		// Explicit connection tests return their diagnostics immediately.
		c.writeIdentityUsage(key, 1)
		return
	}
	// Coalesce counts while a single writer per indexer drains the pending
	// batch. The HTTP response and its search deadline never wait on SQLite.
	c.identityMu.Lock()
	defer c.identityMu.Unlock()
	if c.identityPending == nil {
		c.identityPending = map[identityDayKey]int64{}
	}
	c.identityPending[key]++
	if c.identityDone == nil {
		c.identityDone = make(chan struct{})
		go c.drainIdentityUsage()
	}
}

func (c *Client) drainIdentityUsage() {
	for {
		c.identityMu.Lock()
		batch := c.identityPending
		c.identityPending = nil
		if len(batch) == 0 {
			close(c.identityDone)
			c.identityDone = nil
			c.identityMu.Unlock()
			return
		}
		c.identityMu.Unlock()
		for key, count := range batch {
			c.writeIdentityUsage(key, count)
		}
	}
}

func (c *Client) writeIdentityUsage(key identityDayKey, count int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := c.db.ExecContext(ctx,
		`INSERT INTO newznab_identity_usage(indexer_id, day, request_type, profile, route, count) VALUES (?,?,?,?,?,?)
ON CONFLICT(indexer_id, day, request_type, profile, route) DO UPDATE SET count=newznab_identity_usage.count+excluded.count`,
		c.indexerID(), key.day, key.reqType, key.profile, key.route, count)
	if err != nil && debuggate.Enabled(ctx, c.log) {
		c.log.Debug("newznab: record identity usage", "outcome", logredact.ErrorKind(err))
	}
}

// PurposeUnattributed labels budget hits older than purpose tracking (or
// spent by a node that predates it): the budget counted them, newznab_usage
// did not.
const PurposeUnattributed = "unattributed"

// capsPurpose attributes a capability fetch. The owner's Test button
// fetches caps as part of the test, so that stays a test.
type capsRequestKey struct{}

func capsPurpose(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, capsRequestKey{}, backgroundSearch(ctx))
	if core.IndexerPurpose(ctx) != core.IndexerPurposeTest {
		ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposeCaps)
	}
	return ctx
}

// recordUsage adds one reserved request to the purpose breakdown. It runs
// after the budget accepted the request and never fails it: the breakdown
// is observability only.
func (c *Client) recordUsage(ctx context.Context, kind string) {
	db := c.db
	if db == nil {
		return
	}
	col := "hits"
	if kind == "grab" {
		col = "grabs"
	}
	reqKind := "search"
	bg := backgroundSearch(ctx)
	if wasBackground, caps := ctx.Value(capsRequestKey{}).(bool); caps {
		reqKind, bg = "caps", wasBackground
	} else if kind == "grab" {
		reqKind = "grab"
	}
	// Persist both the calendar-day purpose counters and rolling request
	// figures, including attempts that return a service refusal.
	_, err := db.ExecContext(context.WithoutCancel(ctx),
		`INSERT INTO newznab_request_usage(at,indexer_id,kind,background,count) VALUES(?,?,?,?,1)
ON CONFLICT(at,indexer_id,kind,background) DO UPDATE SET count=newznab_request_usage.count+1`,
		c.now().Unix(), c.indexerID(), reqKind, store.BoolInt(bg))
	if err != nil {
		if debuggate.Enabled(context.Background(), c.log) {
			c.log.Debug("newznab: record rolling usage", "outcome", logredact.ErrorKind(err))
		}
	}
	_, err = db.ExecContext(context.WithoutCancel(ctx),
		`INSERT INTO newznab_usage(indexer_id, day, purpose, `+col+`) VALUES (?,?,?,1)
ON CONFLICT(indexer_id, day, purpose) DO UPDATE SET `+col+`=newznab_usage.`+col+`+1`,
		c.indexerID(), c.today(), usagePurpose(ctx))
	if err != nil {
		if debuggate.Enabled(context.Background(), c.log) {
			c.log.Debug("newznab: record usage", "outcome", logredact.ErrorKind(err))
		}
	}
}

// TestIndexer records manual requests against the same account budget as searches.
func (m *Manager) TestIndexer(ctx context.Context, cfg config.Indexer, policy config.ClientIdentity) error {
	_, err := m.TestIndexerDetailed(ctx, cfg, policy)
	return err
}

// TestIndexerDetailed runs TestIndexer and returns credential-free identity
// and route details for the request.
func (m *Manager) TestIndexerDetailed(ctx context.Context, cfg config.Indexer, policy config.ClientIdentity) (TestReport, error) {
	return TestDetailedWithOptions(core.WithIndexerPurpose(ctx, core.IndexerPurposeTest), cfg, Options{
		ClientIdentity: policy,
		ProwlarrURL:    m.prowlarrURL(),
		testDB:         m.db,
		onEvent:        m.emitEvent,
	})
}

// TestIndexerCaps runs a single t=caps request through the resolved identity
// for cfg under policy, recording the request as a manual test.
func (m *Manager) TestIndexerCaps(ctx context.Context, cfg config.Indexer, policy config.ClientIdentity) (config.Identity, error) {
	return TestCapsWithOptions(core.WithIndexerPurpose(ctx, core.IndexerPurposeTest), cfg, Options{
		ClientIdentity: policy,
		ProwlarrURL:    m.prowlarrURL(),
		testDB:         m.db,
		onEvent:        m.emitEvent,
	})
}

// TestIndexerCapsDetailed runs TestIndexerCaps and returns credential-free
// identity, request type, and route details.
func (m *Manager) TestIndexerCapsDetailed(ctx context.Context, cfg config.Indexer, policy config.ClientIdentity) (TestReport, error) {
	return TestCapsDetailedWithOptions(core.WithIndexerPurpose(ctx, core.IndexerPurposeTest), cfg, Options{
		ClientIdentity: policy,
		ProwlarrURL:    m.prowlarrURL(),
		testDB:         m.db,
		onEvent:        m.emitEvent,
	})
}

// PurposeCount is one purpose's share of a usage window.
type PurposeCount struct {
	Purpose string `json:"purpose"`
	Hits    int64  `json:"hits"`
	Grabs   int64  `json:"grabs"`
}

// UsageWindow totals one indexer's real API hits and grabs over a window.
type UsageWindow struct {
	Hits     int64                  `json:"hits"`
	Grabs    int64                  `json:"grabs"`
	Purposes []PurposeCount         `json:"purposes"`
	Requests []IdentityRequestCount `json:"requests"`
}

// UsageDay is one UTC day's totals.
type UsageDay struct {
	Day   string `json:"day"`
	Hits  int64  `json:"hits"`
	Grabs int64  `json:"grabs"`
}

// IndexerUsage is one configured indexer's request history: what it would
// show on the indexer's own API-hit counter, by purpose.
type RequestUsage struct {
	Searches   int64 `json:"searches"`
	Grabs      int64 `json:"grabs"`
	Background int64 `json:"background"`
}

type IndexerUsage struct {
	ID                  string       `json:"id"`
	Name                string       `json:"name"`
	Enabled             bool         `json:"enabled"`
	Torrent             bool         `json:"torrent"`
	DailyLimit          int          `json:"dailyLimit"`
	UnlimitedDailyLimit bool         `json:"unlimitedDailyLimit,omitempty"`
	TotalCap            int          `json:"totalCap"`
	ResetAt             int64        `json:"resetAt"`
	Last24Hours         RequestUsage `json:"last24Hours"`
	DailyGrabs          int          `json:"dailyGrabs"`
	RetryAt             int64        `json:"retryAt,omitempty"`
	PausedUntil         int64        `json:"pausedUntil,omitempty"`
	MissingDefinition   bool         `json:"missingDefinition,omitempty"`
	Today               UsageWindow  `json:"today"`
	Week                UsageWindow  `json:"week"`
	Month               UsageWindow  `json:"month"`
	Days                []UsageDay   `json:"days"`
}

// UsageReport is every configured indexer's usage. Days are UTC.
type UsageReport struct {
	Today      string         `json:"today"`
	WeekStart  string         `json:"weekStart"`
	MonthStart string         `json:"monthStart"`
	Indexers   []IndexerUsage `json:"indexers"`
}

// usageDays is how many recent days the report lists one by one.
const usageDays = 14

// Usage reports each configured indexer's real API hits and grabs for
// today, the last 7 days and this UTC month, split by purpose. Totals are
// newznab_budget's counts, including manual tests. Budget hits the breakdown
// does not explain are reported as PurposeUnattributed.
func (m *Manager) Usage(ctx context.Context) (UsageReport, error) {
	now := time.Now
	if m.opts.Now != nil {
		now = m.opts.Now
	}
	t := now().UTC()
	day := func(d time.Time) string { return d.Format("2006-01-02") }
	rep := UsageReport{
		Today:      day(t),
		WeekStart:  day(t.AddDate(0, 0, -6)),
		MonthStart: day(time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)),
		Indexers:   []IndexerUsage{},
	}
	from := min(rep.WeekStart, rep.MonthStart, day(t.AddDate(0, 0, -(usageDays-1))))

	type key struct{ id, day string }
	budget := map[key][2]int64{}
	purposes := map[key]map[string][2]int64{}
	identities := map[key]map[identityReqKey]int64{}
	recent := map[string]RequestUsage{}
	if m.db != nil {
		if err := scanRows(ctx, m.db, `SELECT indexer_id,
SUM(CASE WHEN kind='search' THEN count ELSE 0 END),
SUM(CASE WHEN kind='grab' THEN count ELSE 0 END),
SUM(CASE WHEN background=1 THEN count ELSE 0 END)
FROM newznab_request_usage WHERE at>? GROUP BY indexer_id`, t.Add(-24*time.Hour).Unix(), func(rows *sql.Rows) error {
			var id string
			var r RequestUsage
			if err := rows.Scan(&id, &r.Searches, &r.Grabs, &r.Background); err != nil {
				return err
			}
			recent[id] = r
			return nil
		}); err != nil {
			return rep, err
		}
		if err := scanRows(ctx, m.db, `SELECT indexer_id, day, hits, grabs FROM newznab_budget WHERE day>=?`, from, func(rows *sql.Rows) error {
			var k key
			var v [2]int64
			if err := rows.Scan(&k.id, &k.day, &v[0], &v[1]); err != nil {
				return err
			}
			budget[k] = v
			return nil
		}); err != nil {
			return rep, err
		}
		if err := scanRows(ctx, m.db, `SELECT indexer_id, day, purpose, hits, grabs FROM newznab_usage WHERE day>=?`, from, func(rows *sql.Rows) error {
			var k key
			var p string
			var v [2]int64
			if err := rows.Scan(&k.id, &k.day, &p, &v[0], &v[1]); err != nil {
				return err
			}
			if purposes[k] == nil {
				purposes[k] = map[string][2]int64{}
			}
			purposes[k][p] = v
			return nil
		}); err != nil {
			return rep, err
		}
		if err := scanRows(ctx, m.db, `SELECT indexer_id, day, request_type, profile, route, count FROM newznab_identity_usage WHERE day>=?`, from, func(rows *sql.Rows) error {
			var k key
			var ik identityReqKey
			var count int64
			if err := rows.Scan(&k.id, &k.day, &ik.reqType, &ik.profile, &ik.route, &count); err != nil {
				return err
			}
			ik.reqType = sanitizeIdentityRequestType(ik.reqType)
			ik.profile = sanitizeIdentityProfile(ik.profile)
			ik.route = sanitizeIdentityRoute(ik.route)
			if identities[k] == nil {
				identities[k] = map[identityReqKey]int64{}
			}
			identities[k][ik] += count
			return nil
		}); err != nil {
			return rep, err
		}
	} else {
		for _, cl := range m.Clients() {
			id := cl.indexerID()
			cl.budgetMu.Lock()
			for dk, n := range cl.memIdentity {
				if dk.day < from {
					continue
				}
				k := key{id: id, day: dk.day}
				if identities[k] == nil {
					identities[k] = map[identityReqKey]int64{}
				}
				identities[k][dk.identityReqKey] += n
			}
			cl.budgetMu.Unlock()
		}
	}
	// Any budget the individual purposes do not cover is unattributed.
	dayPurposes := func(k key) map[string][2]int64 {
		out := map[string][2]int64{}
		var covered [2]int64
		for p, v := range purposes[k] {
			addCount(out, p, v)
			covered[0] += v[0]
			covered[1] += v[1]
		}
		b := budget[k]
		if rest := [2]int64{max(0, b[0]-covered[0]), max(0, b[1]-covered[1])}; rest != [2]int64{} {
			out[PurposeUnattributed] = rest
		}
		return out
	}

	for _, cl := range m.Clients() {
		cfg := cl.Config()
		clNow := cl.now()
		totalCap := cfg.DailyLimit
		if cfg.UnlimitedDailyLimit {
			totalCap = 0
		}
		u := IndexerUsage{
			ID: cl.indexerID(), Name: cl.Name(), Enabled: cfg.Enabled, Torrent: cfg.IsTorrent(),
			DailyLimit: cl.DailyAPILimit(), UnlimitedDailyLimit: cfg.UnlimitedDailyLimit,
			DailyGrabs: cl.dailyGrabLimit(),
			TotalCap:   totalCap, ResetAt: nextBudgetDay(t).Unix(), Last24Hours: recent[cl.indexerID()],
			PausedUntil:       cl.br.pausedUntil(clNow),
			MissingDefinition: cl.missingDefinition(),
			Days:              []UsageDay{},
		}
		if until, err := cl.rateLimitUntil(ctx); err == nil && clNow.Before(until) {
			u.RetryAt = until.Unix()
		}
		today, week, month := map[string][2]int64{}, map[string][2]int64{}, map[string][2]int64{}
		todayID, weekID, monthID := map[identityReqKey]int64{}, map[identityReqKey]int64{}, map[identityReqKey]int64{}
		for i := usageDays - 1; i >= 0; i-- {
			d := day(t.AddDate(0, 0, -i))
			ud := UsageDay{Day: d}
			dk := key{u.ID, d}
			for p, v := range dayPurposes(dk) {
				ud.Hits += v[0]
				ud.Grabs += v[1]
				if d == rep.Today {
					addCount(today, p, v)
				}
				if d >= rep.WeekStart {
					addCount(week, p, v)
				}
				if d >= rep.MonthStart {
					addCount(month, p, v)
				}
			}
			for ik, count := range identities[dk] {
				if d == rep.Today {
					todayID[ik] += count
				}
				if d >= rep.WeekStart {
					weekID[ik] += count
				}
				if d >= rep.MonthStart {
					monthID[ik] += count
				}
			}
			u.Days = append(u.Days, ud)
		}
		// Month days older than the listed window (late in a long month).
		for d := rep.MonthStart; d < day(t.AddDate(0, 0, -(usageDays-1))); {
			dk := key{u.ID, d}
			for p, v := range dayPurposes(dk) {
				addCount(month, p, v)
			}
			for ik, count := range identities[dk] {
				monthID[ik] += count
			}
			next, err := time.Parse("2006-01-02", d)
			if err != nil {
				break
			}
			d = day(next.AddDate(0, 0, 1))
		}
		u.Today, u.Week, u.Month = window(today, todayID), window(week, weekID), window(month, monthID)
		rep.Indexers = append(rep.Indexers, u)
	}
	return rep, nil
}

func addCount(m map[string][2]int64, p string, v [2]int64) {
	c := m[p]
	m[p] = [2]int64{c[0] + v[0], c[1] + v[1]}
}

func window(m map[string][2]int64, idCounts map[identityReqKey]int64) UsageWindow {
	w := UsageWindow{
		Purposes: []PurposeCount{},
		Requests: []IdentityRequestCount{},
	}
	for p, v := range m {
		if v == [2]int64{} {
			continue
		}
		w.Hits += v[0]
		w.Grabs += v[1]
		w.Purposes = append(w.Purposes, PurposeCount{Purpose: p, Hits: v[0], Grabs: v[1]})
	}
	slices.SortFunc(w.Purposes, func(a, b PurposeCount) int {
		return cmp.Or(cmp.Compare(b.Hits, a.Hits), cmp.Compare(b.Grabs, a.Grabs), cmp.Compare(a.Purpose, b.Purpose))
	})
	for ik, count := range idCounts {
		if count <= 0 {
			continue
		}
		w.Requests = append(w.Requests, IdentityRequestCount{
			RequestType: ik.reqType,
			Profile:     ik.profile,
			Route:       ik.route,
			Count:       count,
		})
	}
	slices.SortFunc(w.Requests, func(a, b IdentityRequestCount) int {
		return cmp.Or(
			cmp.Compare(b.Count, a.Count),
			cmp.Compare(a.RequestType, b.RequestType),
			cmp.Compare(a.Profile, b.Profile),
			cmp.Compare(a.Route, b.Route),
		)
	})
	return w
}

func scanRows(ctx context.Context, db *sql.DB, q string, arg any, each func(*sql.Rows) error) error {
	rows, err := db.QueryContext(ctx, q, arg)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := each(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// UsageHandler serves Usage as JSON at its root (GET).
func (m *Manager) UsageHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || (r.URL.Path != "/" && r.URL.Path != "") {
			http.NotFound(w, r)
			return
		}
		rep, err := m.Usage(r.Context())
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if err != nil {
			m.log.Warn("newznab: usage report", "outcome", logredact.ErrorKind(err))
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "usage_unavailable", "message": "Indexer usage is unavailable"}})
			return
		}
		_ = json.NewEncoder(w).Encode(rep)
	})
}
