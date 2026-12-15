package newznab

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// The daily API and grab limits an indexer reports about the account
	// (<newznab:apilimits apimax="…" grabmax="…"/>), remembered across
	// restarts so background work sizes itself before the first response.
	store.RegisterAfter("newznab_limits", "newznab")
	store.Register("newznab_limits", 3, `
CREATE TABLE newznab_quota_usage (
  indexer_id TEXT NOT NULL,
  endpoint TEXT NOT NULL,
  kind TEXT NOT NULL,
  day TEXT NOT NULL,
  observed_at BIGINT NOT NULL,
  used INTEGER NOT NULL,
  local_used INTEGER NOT NULL,
  PRIMARY KEY (indexer_id, endpoint, kind)
);
CREATE INDEX newznab_quota_usage_by_day ON newznab_quota_usage(day);
`)
	store.Register("newznab_limits", 2, `ALTER TABLE newznab_api_limits ADD COLUMN endpoint TEXT NOT NULL DEFAULT '';`)
	store.Register("newznab_limits", 1, `CREATE TABLE newznab_api_limits (indexer_id TEXT PRIMARY KEY, api_max INTEGER NOT NULL, grab_max INTEGER NOT NULL DEFAULT 0);`)
}

var (
	// errLocalBudget marks a request Ether refused locally (daily limit,
	// background share, or active Retry-After pause) before contacting the
	// indexer, distinguishing it from a remote HTTP 429 response.
	errLocalBudget = errors.New("newznab: held back by local budget")
	// errSpeculativeShare marks a request held back specifically by the
	// warm-up or viewer detail share while playback budget remains.
	errSpeculativeShare = errors.New("newznab: discovery share reached")
)

// searchGapError marks a search Ether refused without a request because
// the indexer is out of daily quota or paused, for every caller, until a
// known time. The fleet's answer lacks only what that indexer would have
// said, and only until then (core.NoteSearchGap).
type searchGapError struct {
	until time.Time
	err   error
}

func (e *searchGapError) Error() string { return e.err.Error() }
func (e *searchGapError) Unwrap() error { return e.err }

// noteSearchMiss records on ctx's coverage that an indexer's answer is
// missing because of err: a gap when Ether refused the search without a
// request until a known time, otherwise an incomplete search.
func noteSearchMiss(ctx context.Context, err error) {
	var gap *searchGapError
	if errors.As(err, &gap) {
		core.NoteSearchGap(ctx, gap.until)
		return
	}
	core.NoteSearchIncomplete(ctx)
}

const limitObservationBytes = 8192

type reportedQuota struct {
	api, grab         int
	apiUsed, grabUsed *int
}

func (q reportedQuota) empty() bool {
	return q.api == 0 && q.grab == 0 && q.apiUsed == nil && q.grabUsed == nil
}

func (q *reportedQuota) readField(name, value string) {
	n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 31)
	if err != nil {
		return
	}
	count := int(n)
	switch strings.ToLower(name) {
	case "apimax":
		q.api = count
	case "grabmax":
		q.grab = count
	case "apicurrent":
		q.apiUsed = &count
	case "grabcurrent":
		q.grabUsed = &count
	}
}

// reportedLimits reads structured account limits and usage from the response prefix.
func reportedLimits(body []byte) reportedQuota {
	head := bytes.TrimSpace(body[:min(len(body), limitObservationBytes)])
	if len(head) == 0 {
		return reportedQuota{}
	}
	if head[0] == '{' || head[0] == '[' {
		dec := json.NewDecoder(bytes.NewReader(head))
		q, _ := jsonReportedLimits(dec, 0)
		return q
	}
	if head[0] != '<' {
		return reportedQuota{}
	}
	dec := xml.NewDecoder(bytes.NewReader(head))
	for {
		token, err := dec.Token()
		if err != nil {
			return reportedQuota{}
		}
		tag, ok := token.(xml.StartElement)
		if !ok || !strings.EqualFold(tag.Name.Local, "apilimits") {
			continue
		}
		var q reportedQuota
		for _, attr := range tag.Attr {
			q.readField(attr.Name.Local, attr.Value)
		}
		if !q.empty() {
			return q
		}
	}
}

func jsonReportedLimits(dec *json.Decoder, depth int) (reportedQuota, error) {
	if depth >= 64 {
		var skip json.RawMessage
		return reportedQuota{}, dec.Decode(&skip)
	}
	token, err := dec.Token()
	if err != nil {
		return reportedQuota{}, err
	}
	switch token {
	case json.Delim('{'):
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return reportedQuota{}, err
			}
			name, _ := key.(string)
			if strings.EqualFold(name, "apilimits") || strings.EqualFold(name, "newznab:apilimits") {
				var raw json.RawMessage
				if err := dec.Decode(&raw); err != nil {
					return reportedQuota{}, err
				}
				if q := jsonLimitFields(raw); !q.empty() {
					return q, nil
				}
			} else if q, err := jsonReportedLimits(dec, depth+1); !q.empty() || err != nil {
				return q, err
			}
		}
	case json.Delim('['):
		for dec.More() {
			if q, err := jsonReportedLimits(dec, depth+1); !q.empty() || err != nil {
				return q, err
			}
		}
	default:
		return reportedQuota{}, nil
	}
	_, err = dec.Token()
	return reportedQuota{}, err
}

func jsonLimitFields(raw json.RawMessage) reportedQuota {
	var q reportedQuota
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return reportedQuota{}
	}
	// Some JSON encoders put the XML attributes under a separate key.
	if rawAttrs := fields["@attributes"]; rawAttrs != nil {
		var attrs map[string]json.RawMessage
		if json.Unmarshal(rawAttrs, &attrs) == nil {
			fields = attrs
		}
	}
	for name, raw := range fields {
		value := string(raw)
		if len(raw) > 0 && raw[0] == '"' {
			if err := json.Unmarshal(raw, &value); err != nil {
				continue
			}
		}
		q.readField(name, value)
	}
	return q
}

type quotaEndpointKey struct{}

type quotaEndpoint struct {
	id, fingerprint, url string
	generation           uint64
}

type quotaObservation struct {
	endpoint quotaEndpoint
	at       time.Time
	reportedQuota
}

func (c *Client) quotaEndpoint() quotaEndpoint {
	c.cfgMu.RLock()
	defer c.cfgMu.RUnlock()
	return c.quotaEndpointLocked()
}

func (c *Client) quotaEndpointLocked() quotaEndpoint {
	return quotaEndpoint{indexerIDFor(c.cfg), capsEndpointFor(c.cfg), c.cfg.URL, c.quotaGeneration}
}

func (c *Client) withQuotaEndpoint(ctx context.Context) context.Context {
	if _, ok := ctx.Value(quotaEndpointKey{}).(quotaEndpoint); ok {
		return ctx
	}
	return context.WithValue(ctx, quotaEndpointKey{}, c.quotaEndpoint())
}

func (c *Client) noteResponseLimits(ctx context.Context, req *http.Request, resp *http.Response, body []byte) {
	ep, ok := ctx.Value(quotaEndpointKey{}).(quotaEndpoint)
	if !ok || !safefetch.SameOrigin(ep.url, req.URL.String()) ||
		(resp.Request != nil && !safefetch.SameOrigin(ep.url, resp.Request.URL.String())) {
		return
	}
	c.acceptQuotaObservation(ctx, quotaObservation{ep, c.now(), reportedLimits(body)})
}

const (
	learnedLimitsTTL     = 5 * time.Second
	learnedLimitsRetry   = 100 * time.Millisecond
	learnedLimitsTimeout = time.Second
)

type apiLimitState struct {
	mu        sync.Mutex
	endpoint  quotaEndpoint
	api, grab int
	refreshAt time.Time
}

// noteAPILimit handles a limit report explicitly supplied for the current account.
func (c *Client) noteAPILimit(ctx context.Context, body []byte) {
	ep := c.quotaEndpoint()
	c.acceptQuotaObservation(ctx, quotaObservation{ep, c.now(), reportedLimits(body)})
}

func (c *Client) acceptQuotaObservation(ctx context.Context, report quotaObservation) {
	if report.empty() {
		return
	}
	paceKey := c.requestPaceKey(ctx)
	c.cfgMu.RLock()
	defer c.cfgMu.RUnlock()
	if report.endpoint.generation != c.quotaGeneration {
		return
	}
	id, ep := report.endpoint.id, report.endpoint.fingerprint
	c.rememberReportedUsage(ctx, report)
	api, grab := report.api, report.grab
	if api == 0 && grab == 0 {
		return
	}
	s := &c.apiLimit
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.db != nil {
		// Zero is an omitted field. Use the stored row as the source for a
		// matching endpoint so concurrent partial reports preserve each other.
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), learnedLimitsTimeout)
		defer cancel()
		err := c.db.QueryRowContext(wctx, `
			INSERT INTO newznab_api_limits(indexer_id, api_max, grab_max, endpoint)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(indexer_id) DO UPDATE SET
				api_max=CASE WHEN excluded.api_max=0 AND newznab_api_limits.endpoint=excluded.endpoint
					THEN newznab_api_limits.api_max ELSE excluded.api_max END,
				grab_max=CASE WHEN excluded.grab_max=0 AND newznab_api_limits.endpoint=excluded.endpoint
					THEN newznab_api_limits.grab_max ELSE excluded.grab_max END,
				endpoint=excluded.endpoint
			RETURNING api_max, grab_max`, id, api, grab, ep).Scan(&api, &grab)
		if err != nil {
			if debuggate.Enabled(context.Background(), c.log) {
				c.log.Debug("could not remember indexer API limit", "outcome", logredact.ErrorKind(err))
			}
			return
		}
	} else if s.endpoint == report.endpoint {
		if api == 0 {
			api = s.api
		}
		if grab == 0 {
			grab = s.grab
		}
	}
	s.endpoint, s.api, s.grab = report.endpoint, api, grab
	s.refreshAt = report.at.Add(learnedLimitsTTL)
	if report.api > 0 && !c.cfg.UnlimitedDailyLimit && paceKey != "" {
		c.hosts.pacer(paceKey).noteDailyLimit(api)
	}
}

// reportedLimit is the daily API (kind "hit") or grab limit the indexer
// last reported, or 0.
func (c *Client) reportedLimit(kind string) int {
	c.cfgMu.RLock()
	defer c.cfgMu.RUnlock()
	ep := c.quotaEndpointLocked()
	s := &c.apiLimit
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.endpoint != ep {
		s.endpoint, s.api, s.grab, s.refreshAt = ep, 0, 0, time.Time{}
	}
	if c.db != nil && !c.now().Before(s.refreshAt) {
		ctx, cancel := context.WithTimeout(context.Background(), learnedLimitsTimeout)
		defer cancel()
		var api, grab int
		err := c.db.QueryRowContext(ctx, `SELECT api_max,grab_max FROM newznab_api_limits WHERE indexer_id=? AND endpoint=?`, ep.id, ep.fingerprint).Scan(&api, &grab)
		if err == nil || errors.Is(err, sql.ErrNoRows) {
			s.api, s.grab = api, grab
			s.refreshAt = c.now().Add(learnedLimitsTTL)
		} else {
			s.refreshAt = c.now().Add(learnedLimitsRetry)
		}
	}
	if kind == "grab" {
		return s.grab
	}
	return s.api
}

// lowerLimit picks the stricter of two limits; zero means unspecified.
func lowerLimit(a, b int) int {
	if a == 0 || b == 0 {
		return max(a, b)
	}
	return min(a, b)
}

// DailyAPILimit is the lower of the owner's cap and the reported API limit,
// or zero when the owner marked the indexer unlimited.
func (c *Client) DailyAPILimit() int {
	cfg := c.Config()
	if cfg.UnlimitedDailyLimit {
		return 0
	}
	return lowerLimit(cfg.DailyLimit, c.reportedLimit("hit"))
}

func (c *Client) dailyGrabLimit() int {
	cfg := c.Config()
	if cfg.UnlimitedDailyLimit {
		return cfg.DailyGrabs
	}
	return lowerLimit(cfg.DailyGrabs, c.reportedLimit("grab"))
}

func (c *Client) dailyLimitOrAssumed(kind string) int {
	n := c.DailyAPILimit()
	if kind == "grab" {
		cfg := c.Config()
		if cfg.UnlimitedDailyLimit {
			n = cfg.DailyGrabs
		} else {
			n = lowerLimit(cfg.DailyLimit, lowerLimit(cfg.DailyGrabs, c.reportedLimit(kind)))
		}
	}
	if n <= 0 {
		n = config.AssumedDailyLimit
	}
	return n
}

// Unattended warm-ups may spend 10% of each indexer's daily limit.
// Viewer-triggered detail-page discovery has a separate 15% allowance:
// neither class can exhaust the other's share. Availability searches have
// their own allowance (internal/availability); their grabs stay in the
// warm-up share. Playback is never refused by either share.
const (
	warmupShare        = 10
	detailShare        = 15
	warmupHitPurposes  = "'warmup'"
	warmupGrabPurposes = "'warmup','availability'"
	detailPurposes     = "'detail'"
)

// usagePurpose is the purpose a request is recorded and budgeted under: ctx's
// tag, except that a warm-up a viewer promoted to Play is playback from then
// on, while unpromoted speculative work never escapes into playback.
func usagePurpose(ctx context.Context) string {
	p := core.IndexerPurpose(ctx)
	// A detached refill with no viewer waiting must never spend the
	// viewer's detail allowance, even if its caller retained that tag.
	if p == core.IndexerPurposeDetail && core.IsUnattendedSearch(ctx) {
		return core.IndexerPurposeWarmup
	}
	if p == core.IndexerPurposeWarmup && !core.IsUnattendedSearch(ctx) {
		return core.IndexerPurposePlayback
	}
	if p == core.IndexerPurposePlayback && core.IsSpeculative(ctx) {
		return core.IndexerPurposeWarmup
	}
	return p
}

// speculativeRoom checks only the request's own purpose set, using one
// query against newznab_usage's (indexer_id, day, purpose) primary key.
// Fallbacks and rescues inherit their originating class, so they cannot
// escape its allowance. Playback and owner actions bypass these shares.
//
// The purpose share is an approximate allowance: this read and the later
// increment are separate statements, so concurrent reservations can each
// see room and overshoot the share by a slot. That is accepted. The
// combined daily ceiling is the hard limit, and reserve takes it atomically.
func (c *Client) speculativeRoom(ctx context.Context, kind string) error {
	if cfg := c.Config(); cfg.UnlimitedDailyLimit && (kind != "grab" || cfg.DailyGrabs <= 0) {
		return nil
	}
	purposes, share, label := warmupHitPurposes, warmupShare, "background"
	col := "hits"
	if kind == "grab" {
		purposes, col = warmupGrabPurposes, "grabs"
	}
	purpose := usagePurpose(ctx)
	shareAction := lane.Share
	if kind == "grab" {
		shareAction = lane.GrabShare
	}
	lane.Shadow(lane.SiteShare, indexerLane(ctx), shareAction, lane.Indexer, shareCell(purpose, kind))
	switch purpose {
	case core.IndexerPurposeDetail:
		purposes, share, label = detailPurposes, detailShare, "detail"
	case core.IndexerPurposeWarmup:
	case core.IndexerPurposeAvailability:
		if kind != "grab" {
			return nil
		}
	default:
		return nil
	}
	db := c.db
	if db == nil {
		return nil
	}
	var used int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(`+col+`),0) FROM newznab_usage WHERE indexer_id=? AND day=? AND purpose IN (`+purposes+`)`, c.indexerID(), c.today()).Scan(&used); err != nil {
		return err
	}
	if used >= max(1, c.dailyLimitOrAssumed(kind)*share/100) {
		return fmt.Errorf("indexer %q %s %s share: %w: %w: %w", c.Name(), label, kind, errLocalBudget, errSpeculativeShare, core.ErrBudgetExhausted)
	}
	return nil
}
