package releasehealth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet"
)

var ErrBlocked = fmt.Errorf("release excluded by a release health source: %w", core.ErrNotAvailable)

const lookupTimeout = 200 * time.Millisecond

type lookupBudgetKey struct{}

type lookupBudget struct {
	search, content lookupWindow
}

type lookupWindow struct {
	once    sync.Once
	end     time.Time
	answers sync.Map
}

// WithLookupBudget shares a deadline across candidates at each stage. The
// content window starts after the first descriptor has been fetched.
func WithLookupBudget(ctx context.Context) context.Context {
	if ctx.Value(lookupBudgetKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, lookupBudgetKey{}, &lookupBudget{})
}

type playContextKey struct{}

// WithPlayback marks real playback without changing the indexer's purpose.
func WithPlayback(ctx context.Context) context.Context {
	return context.WithValue(WithLookupBudget(ctx), playContextKey{}, true)
}

func PlaybackContext(ctx context.Context) bool {
	active, _ := ctx.Value(playContextKey{}).(bool)
	return active || core.IndexerPurpose(ctx) == core.IndexerPurposePlayback || core.ExplicitPlay(ctx)
}

const maxPendingNZBBytes = 64 << 20
const maxCheckedProviders = 128
const checkedProviderTTL = 5 * time.Minute

type checkedProvider struct {
	hosts []string
	keys  []string
	at    time.Time
}

type Service struct {
	config      func() (config.EffectiveReleaseHealth, []config.UsenetProvider)
	client      *http.Client
	lookupSlots chan struct{}
	lists       atomic.Pointer[subscriptions]
	queue       chan result
	pending     atomic.Int64
	checkedMu   sync.Mutex
	checked     map[string]checkedProvider
	wake        chan struct{}
	urls        atomic.Pointer[[]string]
	events      *events.Bus
	stop        context.CancelFunc
	wg          sync.WaitGroup
}

func New(readConfig func() (config.EffectiveReleaseHealth, []config.UsenetProvider), client *http.Client, bus *events.Bus) *Service {
	// A redirect must not send lookup or report bodies to another endpoint.
	httpClient := *client
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{config: readConfig, client: &httpClient, lookupSlots: make(chan struct{}, 8), queue: make(chan result, 8), checked: make(map[string]checkedProvider), wake: make(chan struct{}, 1), events: bus, stop: cancel}
	s.lists.Store(&subscriptions{})
	cfg, _ := readConfig()
	urls := listURLs(cfg.BlocklistURLs)
	s.urls.Store(&urls)
	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		tick := time.NewTicker(5 * time.Minute)
		defer tick.Stop()
		for {
			s.refresh(ctx)
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			case <-s.wake:
			}
		}
	}()
	go func() {
		defer s.wg.Done()
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case job := <-s.queue:
				s.publish(ctx, job)
				s.pending.Add(-int64(len(job.data)))
			}
		}
	}()
	return s
}

func (s *Service) UpdateSubscriptions(cfg config.ReleaseHealth) {
	urls := listURLs(cfg.Effective().BlocklistURLs)
	if prev := s.urls.Swap(&urls); !slices.Equal(*prev, urls) {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

func (s *Service) Observing() bool {
	if s == nil {
		return false
	}
	cfg, _ := s.config()
	return cfg.PlayEvents || (cfg.Report && config.ReleaseHealthURL(cfg.HubURL))
}

func (s *Service) KeysForObservation(r core.Release) []string {
	if !s.Observing() || selectedUsenetData(r) {
		return nil
	}
	return searchKeys(r, false)
}

func (s *Service) Close() {
	s.stop()
	s.wg.Wait()
	s.client.CloseIdleConnections()
}

func providerHosts(providers []config.UsenetProvider) []string {
	var hosts []string
	for _, p := range providers {
		if host := providerHost(p.Host); p.Enabled && host != "" {
			hosts = append(hosts, host)
		}
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}

func providerHost(raw string) string {
	host := normalizeHost(raw)
	if net.ParseIP(strings.Trim(host, "[]")) != nil {
		return strings.Trim(host, "[]")
	}
	if host == "" || len(host) > 253 {
		return ""
	}
	for _, c := range host {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return ""
		}
	}
	return host
}

func configuredEvidence(hosts, configured []string) []string {
	out := make([]string, 0, len(hosts))
	for _, raw := range hosts {
		if host := providerHost(raw); slices.Contains(configured, host) {
			out = append(out, host)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (s *Service) listed(cfg config.EffectiveReleaseHealth, providers []config.UsenetProvider, keys []string) bool {
	lists := *s.lists.Load()
	for _, url := range listURLs(cfg.BlocklistURLs) {
		for _, key := range keys {
			for _, entry := range lists[url].entries[key] {
				if entry.covers(providers) {
					return true
				}
			}
		}
	}
	return false
}

// CheckSearch applies the subscription to search metadata and consults the hub
// only while the foreground lookup budget remains.
func (s *Service) CheckSearch(ctx context.Context, rel core.Release) error {
	cfg, providers := s.config()
	if len(cfg.BlocklistURLs) == 0 && !cfg.Lookup {
		return nil
	}
	if s.listed(cfg, providers, searchKeys(rel, false)) {
		return ErrBlocked
	}
	return s.lookup(ctx, cfg, providers, searchKeys(rel, true), false)
}

// CheckNZB applies content-key verdicts after the descriptor becomes available.
func (s *Service) CheckNZB(ctx context.Context, rel core.Release, data []byte) error {
	return s.checkNZB(ctx, &rel, data, true)
}

func (s *Service) CheckBlocklist(rel core.Release, data []byte) error {
	return s.checkNZB(context.Background(), &rel, data, false)
}

// CheckSelectedNZB applies content policy to the selected descriptor after
// the original descriptor and its search metadata have already been checked.
func (s *Service) CheckSelectedNZB(ctx context.Context, data []byte) error {
	return s.checkNZB(ctx, nil, data, true)
}

func (s *Service) checkNZB(ctx context.Context, rel *core.Release, data []byte, lookup bool) error {
	cfg, providers := s.config()
	lookup = lookup && lookupEnabled(ctx, cfg)
	if len(cfg.BlocklistURLs) == 0 && !lookup {
		return nil
	}
	if rel != nil && len(cfg.BlocklistURLs) > 0 && s.listed(cfg, providers, searchKeys(*rel, false)) {
		return ErrBlocked
	}
	if len(data) == 0 || (!lookup && !(*s.lists.Load()).hasContentKeys(cfg)) {
		return nil
	}
	ids, _, ok := nzb.ReleaseHealthIDs(data)
	if !ok {
		return nil
	}
	keys := []string{contentKey(ids)}
	if s.listed(cfg, providers, keys) {
		return ErrBlocked
	}
	if lookup {
		return s.lookup(ctx, cfg, providers, keys, true)
	}
	return nil
}

func lookupEnabled(ctx context.Context, cfg config.EffectiveReleaseHealth) bool {
	return cfg.Lookup && config.ReleaseHealthURL(cfg.HubURL) && !core.IsSpeculative(ctx) &&
		!core.SpeculativeIndexerWork(ctx) && !core.IsBackgroundCheck(ctx) && !core.IsBackgroundAnalysis(ctx)
}

func (s *Service) lookup(ctx context.Context, cfg config.EffectiveReleaseHealth, providers []config.UsenetProvider, keys []string, content bool) error {
	// Each call looks up one release, with at most four search keys or one content key.
	if !lookupEnabled(ctx, cfg) {
		return nil
	}
	hosts := providerHosts(providers)
	if len(keys) == 0 || len(hosts) == 0 {
		return nil
	}
	cacheKey := cfg.HubURL + "\x00" + strings.Join(keys, ",") + "\x00" + strings.Join(hosts, ",")
	end := time.Now().Add(lookupTimeout)
	var budget *lookupWindow
	if windows, _ := ctx.Value(lookupBudgetKey{}).(*lookupBudget); windows != nil {
		budget = &windows.search
		if content {
			budget = &windows.content
		}
	}
	if budget != nil {
		if answer, ok := budget.answers.Load(cacheKey); ok {
			if answer == true {
				return ErrBlocked
			}
			return nil
		}
		budget.once.Do(func() { budget.end = end })
		end = budget.end
	}
	if !time.Now().Before(end) {
		return nil
	}
	select {
	case s.lookupSlots <- struct{}{}:
		defer func() { <-s.lookupSlots }()
	default:
		return nil
	}
	ctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	input := struct {
		Keys  []string `json:"keys"`
		Hosts []string `json:"hosts"`
	}{keys, hosts}
	var response struct {
		Complete bool `json:"complete"`
		Results  map[string]struct {
			Status string `json:"status"`
			At     *int64 `json:"at"`
		} `json:"results"`
	}
	if !s.post(ctx, cfg.HubURL, "/api/v1/health/lookup", input, func(raw []byte) bool {
		return json.Unmarshal(raw, &response) == nil && response.Results != nil
	}) {
		return nil
	}
	blocked := slices.ContainsFunc(keys, func(key string) bool {
		status := response.Results[key].Status
		return status == "unplayable" || (status == "dead" && response.Complete)
	})
	if budget != nil {
		budget.answers.Store(cacheKey, blocked)
	}
	if blocked {
		return ErrBlocked
	}
	return nil
}

func (s *Service) post(ctx context.Context, base, suffix string, input any, decode func([]byte) bool) bool {
	if raw, ok := config.EnvReleaseHealthHubURL(); ok && strings.TrimSpace(raw) == base {
		ctx = egress.WithOperatorCredential(ctx)
	}
	body, err := json.Marshal(input)
	if err != nil {
		return false
	}
	baseURL, rawQuery, hasQuery := strings.Cut(base, "?")
	endpoint := strings.TrimRight(baseURL, "/") + suffix
	if hasQuery {
		endpoint += "?" + rawQuery
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := s.client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return false
	}
	if decode == nil {
		return true
	}
	const maxResponse = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	return err == nil && len(raw) <= maxResponse && decode(raw)
}

type result struct {
	rel     core.Release
	keys    []string
	data    []byte
	hosts   []string
	outcome string
	reason  string
	at      time.Time
	hub     string
	emit    bool
	reused  bool
}

func checkedProviderKey(rel core.Release) string {
	if rel.SourceHash == "" {
		return ""
	}
	return rel.ID + "\x00" + rel.ScopedContentID(rel.SourceHash)
}

func (s *Service) retireCheckedProvider(rel core.Release) {
	key := checkedProviderKey(rel)
	if key != "" {
		s.checkedMu.Lock()
		delete(s.checked, key)
		s.checkedMu.Unlock()
	}
}

func (s *Service) checkedHosts(rel core.Release, hosts, keys []string, opened bool) ([]string, []string) {
	key := checkedProviderKey(rel)
	if key == "" || (opened && len(hosts) > 0) || (!opened && len(hosts) == 0) {
		return hosts, keys
	}
	s.checkedMu.Lock()
	defer s.checkedMu.Unlock()
	now := time.Now()
	cutoff := now.Add(-checkedProviderTTL)
	if opened {
		if checked, found := s.checked[key]; found {
			if checked.at.After(cutoff) {
				return checked.hosts, append(keys, checked.keys...)
			}
			delete(s.checked, key)
		}
		return hosts, keys
	}
	if _, found := s.checked[key]; !found && len(s.checked) >= maxCheckedProviders {
		var oldestKey string
		var oldest time.Time
		for cachedKey, checked := range s.checked {
			if !checked.at.After(cutoff) {
				delete(s.checked, cachedKey)
			} else if oldestKey == "" || checked.at.Before(oldest) {
				oldestKey, oldest = cachedKey, checked.at
			}
		}
		if len(s.checked) >= maxCheckedProviders {
			delete(s.checked, oldestKey)
		}
	}
	s.checked[key] = checkedProvider{hosts, slices.Clone(keys), now}
	return hosts, keys
}

// ObserveOpen joins a successful open to its staged check when one owns
// this payload. Failures and independent opens use their own evidence.
func (s *Service) ObserveOpen(ctx context.Context, rel core.Release, data []byte, evidence *core.ReleaseEvidence, err error, opened, verified bool, staged *core.StagedHealth) {
	if eligibleObservation(ctx) && err == nil && opened && staged.Started() && staged.Opened != nil &&
		staged.Opened(ctx, rel, data, evidence) {
		return
	}
	s.Observe(ctx, rel, nil, data, evidence, err, opened, true, !verified || err != nil)
}

// ObserveStaged uses the evidence belonging to this particular attempt.
func (s *Service) ObserveStaged(ctx context.Context, rel core.Release, keys []string, data []byte, evidence *core.ReleaseEvidence, err error, healthy, opened, reporting bool) {
	s.observe(ctx, rel, keys, data, evidence, err, healthy, opened, reporting, true)
}

func eligibleObservation(ctx context.Context) bool {
	return ctx.Err() == nil && !core.IsSpeculative(ctx) && !core.SpeculativeIndexerWork(ctx) &&
		!core.IsBackgroundCheck(ctx) && !core.IsBackgroundAnalysis(ctx)
}

// Observe records a fresh health check or foreground source open.
func (s *Service) Observe(ctx context.Context, rel core.Release, keys []string, data []byte, evidence *core.ReleaseEvidence, err error, healthy, opened, reporting bool) {
	s.observe(ctx, rel, keys, data, evidence, err, healthy, opened, reporting, false)
}

func (s *Service) observe(ctx context.Context, rel core.Release, keys []string, data []byte, evidence *core.ReleaseEvidence, err error, healthy, opened, reporting, staged bool) {
	if evidence == nil || !eligibleObservation(ctx) {
		return
	}
	if transientResult(err) {
		return
	}
	cfg, providers := s.config()
	configured := providerHosts(providers)
	success, missing := evidence.Hosts()
	success = configuredEvidence(success, configured)
	if len(missing) == 0 {
		missing = core.ConfirmedArticleAbsence(err)
	}
	missing = configuredEvidence(missing, configured)
	var outcome, reason string
	var hosts []string
	var reused bool
	switch {
	case healthy && err == nil:
		outcome, hosts = "ok", success
		if !staged {
			hosts, keys = s.checkedHosts(rel, hosts, keys, opened)
			hosts = configuredEvidence(hosts, configured)
			reused = opened && len(success) == 0 && len(hosts) > 0
		}
	case !rel.Info.FullSeason && !rel.HasFileOrEpisodeScope() &&
		(errors.Is(err, stream.ErrEncrypted) || errors.Is(err, stream.ErrNoPlayableFile)):
		outcome, hosts = "defect", success
		reason = "no_playable_file"
		if errors.Is(err, stream.ErrEncrypted) {
			reason = "encrypted"
		}
	case errors.Is(err, core.ErrArticleMissing):
		if errors.Is(err, stream.ErrIncomplete) || len(missing) == 0 || !slices.Equal(missing, configured) {
			return
		}
		s.retireCheckedProvider(rel)
		outcome, hosts = "missing", missing
	case err != nil:
		return
	}
	if outcome == "ok" && len(hosts) == 0 {
		outcome = ""
	}
	if len(data) == 0 || len(data) > maxPendingNZBBytes {
		return
	}
	var hub string
	if reporting && cfg.Report && config.ReleaseHealthURL(cfg.HubURL) {
		hub = cfg.HubURL
	}
	emit := cfg.PlayEvents && len(hosts) > 0 && outcome != "" && (opened || !healthy)
	if hub == "" && !emit {
		return
	}
	size := int64(len(data))
	if s.pending.Add(size) > maxPendingNZBBytes {
		s.pending.Add(-size)
		return
	}
	job := result{rel: rel, keys: keys, data: data, hosts: hosts, outcome: outcome, reason: reason, at: time.Now(), hub: hub, emit: emit, reused: reused}
	select {
	case s.queue <- job:
	default:
		s.pending.Add(-size)
	}
}

func transientResult(err error) bool {
	for _, transient := range []error{
		context.Canceled, context.DeadlineExceeded, os.ErrDeadlineExceeded,
		core.ErrBudgetExhausted, core.ErrSourceUnavailable, core.ErrStreamLimit,
		usenet.ErrAuthFailed, usenet.ErrAuthRequired, usenet.ErrServiceUnavailable,
	} {
		if errors.Is(err, transient) {
			return true
		}
	}
	var network net.Error
	return errors.As(err, &network) && network.Timeout()
}

func (s *Service) publish(ctx context.Context, job result) {
	cfg, _ := s.config()
	report := cfg.Report && job.hub != "" && cfg.HubURL == job.hub
	emit := job.emit && cfg.PlayEvents && s.events != nil
	if !report && !emit {
		return
	}
	ids, newest, valid := nzb.ReleaseHealthIDs(job.data)
	if !valid {
		return
	}
	if post := postDate(job.rel); post.After(newest) {
		newest = post
	}
	if job.outcome == "missing" && (newest.IsZero() || job.at.Sub(newest) < 48*time.Hour) {
		return
	}
	nh1 := contentKey(ids)
	keys := []string{nh1}
	if !selectedUsenetData(job.rel) {
		if postDate(job.rel).IsZero() {
			job.rel.UsenetDate = newest
		}
		keys = append(keys, searchKeys(job.rel, false)...)
		// Preserve the search fingerprint when NZB metadata supplied a poster or
		// date. Use the exact post day for the single name key.
		for _, key := range job.keys {
			if strings.HasPrefix(key, "wd1:") && releaseKey(key) && !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	if emit {
		for _, host := range job.hosts {
			_ = s.events.PublishTyped(events.EventReleasePlayOutcome, events.ReleasePlayOutcomePayload{
				Keys: keys, Host: host, Outcome: job.outcome, MessageIDs: ids,
			}, events.WithOccurredAt(job.at))
		}
	}
	outcome, hosts := job.outcome, job.hosts
	if job.reused {
		// An open can emit a play event using its recent check. The hub
		// receives the release keys without counting that evidence again.
		outcome, hosts = "", nil
	}
	if report && (outcome != "" || len(keys) > 1) {
		// Send one observation per request.
		input := struct {
			Observations []observation `json:"observations"`
		}{[]observation{{Keys: keys, Outcome: outcome, Reason: job.reason, Hosts: hosts, At: job.at.Unix()}}}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		s.post(ctx, job.hub, "/api/v1/health/observations", input, nil)
	}
}

type observation struct {
	Keys    []string `json:"keys"`
	Outcome string   `json:"outcome,omitempty"`
	Reason  string   `json:"reason,omitempty"`
	Hosts   []string `json:"hosts,omitempty"`
	At      int64    `json:"at"`
}
