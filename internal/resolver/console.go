package resolver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// The release console is the owner's view into release selection: an
// interactive search that explains every result with the same ranking
// Resolve uses, owner pins (pins.go), the blocklist (blocklist.go) and the
// persisted resolution history (history.go).
//
// All SQL here is written to run unchanged on PostgreSQL as well as SQLite.
func init() {
	store.Register("resolver", 3, `
ALTER TABLE resolver_bad ADD COLUMN name TEXT NOT NULL DEFAULT '';
ALTER TABLE resolver_bad ADD COLUMN indexer TEXT NOT NULL DEFAULT '';
ALTER TABLE resolver_bad ADD COLUMN rating_key INTEGER NOT NULL DEFAULT 0;
ALTER TABLE resolver_bad ADD COLUMN title_name TEXT NOT NULL DEFAULT '';
ALTER TABLE resolver_bad ADD COLUMN source TEXT NOT NULL DEFAULT 'auto';
ALTER TABLE resolver_bad ADD COLUMN manual INTEGER NOT NULL DEFAULT 0;
ALTER TABLE resolver_bad ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0;
UPDATE resolver_bad SET updated_at = created_at;
CREATE INDEX resolver_bad_updated ON resolver_bad(updated_at);
CREATE INDEX resolver_bad_title ON resolver_bad(rating_key);
CREATE TABLE resolver_pins (
  rating_key INTEGER PRIMARY KEY,
  release_id TEXT NOT NULL,
  release_json TEXT NOT NULL,
  title_name TEXT NOT NULL DEFAULT '',
  note TEXT NOT NULL DEFAULT '',
  pinned_at INTEGER NOT NULL,
  last_status TEXT NOT NULL DEFAULT '',
  last_reason TEXT NOT NULL DEFAULT '',
  last_checked_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE resolver_history (
  id INTEGER PRIMARY KEY,
  resolved_at INTEGER NOT NULL,
  rating_key INTEGER NOT NULL,
  title_name TEXT NOT NULL DEFAULT '',
  profile TEXT NOT NULL DEFAULT '',
  release_id TEXT NOT NULL DEFAULT '',
  release_name TEXT NOT NULL DEFAULT '',
  indexer TEXT NOT NULL DEFAULT '',
  size INTEGER NOT NULL DEFAULT 0,
  error TEXT NOT NULL DEFAULT '',
  failover INTEGER NOT NULL DEFAULT 0,
  pinned INTEGER NOT NULL DEFAULT 0,
  candidates INTEGER NOT NULL DEFAULT 0,
  trace TEXT NOT NULL DEFAULT ''
);
CREATE INDEX resolver_history_at ON resolver_history(resolved_at);
CREATE INDEX resolver_history_title ON resolver_history(rating_key, resolved_at);`)
}

const (
	maxRememberedReleases = 4096
	maxHealthResults      = 1024
	defaultHistoryMax     = 5000
	defaultHistoryMaxAge  = 60 * 24 * time.Hour
	maxTraceCandidates    = 50
)

// Console errors the owner API maps to client errors.
var (
	ErrUnknownRelease = errors.New("release is not among recent search results; search again")
	ErrUnknownProfile = errors.New("no such quality profile")
	ErrPinBlocked     = errors.New("release is blocklisted; unblock it before pinning")
	ErrNotPinnable    = errors.New("only movies and episodes can be pinned")
)

// Special console profile names.
const (
	// ProfileNone lists results without profile gates: identity, client
	// and blocklist rules still apply, quality policy does not.
	ProfileNone = "none"
	// ProfileDownload is the owner's default profile reshaped for an
	// offline download, as SelectProfile does for caps.Download.
	ProfileDownload = "download"
)

type rememberedRelease struct {
	rel       core.Release
	titleKey  core.RatingKey
	titleName string
}

// consoleState holds the console's in-memory state. Pins are mirrored
// from the database; remembered releases fill blocklist metadata and let
// the owner act on a search result by id.
type consoleState struct {
	mu   sync.Mutex
	pins map[core.RatingKey]Pin
	// pinsByRelease lists the titles pinned to each release. It changes
	// with pins, under mu, through setPinLocked and deletePinLocked.
	pinsByRelease map[string][]core.RatingKey
	viewerChoices map[viewerChoiceKey]ViewerChoice
	recent        map[string]rememberedRelease
	order         []string
	checks        map[string]HealthResult
	blocks        map[string]BlockEntry // memory-only mode (no database)
	history       []HistoryRecord       // memory-only mode (no database)
	historySeq    int64
	historyMax    int
	historyAge    time.Duration
}

func (c *consoleState) init(opts Options) {
	c.pins = map[core.RatingKey]Pin{}
	c.pinsByRelease = map[string][]core.RatingKey{}
	c.viewerChoices = map[viewerChoiceKey]ViewerChoice{}
	c.recent = map[string]rememberedRelease{}
	c.checks = map[string]HealthResult{}
	c.blocks = map[string]BlockEntry{}
	c.historyMax = opts.HistoryMax
	if c.historyMax <= 0 {
		c.historyMax = defaultHistoryMax
	}
	c.historyAge = opts.HistoryMaxAge
	if c.historyAge <= 0 {
		c.historyAge = defaultHistoryMaxAge
	}
}

// rememberReleases records search results for a title so later owner
// actions and automatic blocklist marks can name the release and title.
func (s *Service) rememberReleases(t *core.Title, results []core.Release) {
	if len(results) == 0 {
		return
	}
	name := ""
	var key core.RatingKey
	if t != nil {
		name, key = consoleTitleName(t), t.Key
	}
	c := &s.con
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, rel := range results {
		if rel.ID == "" {
			continue
		}
		if _, ok := c.recent[rel.ID]; !ok {
			c.order = append(c.order, rel.ID)
		}
		c.recent[rel.ID] = rememberedRelease{rel: rel, titleKey: key, titleName: name}
	}
	if over := len(c.order) - maxRememberedReleases; over > 0 {
		for _, id := range c.order[:over] {
			delete(c.recent, id)
		}
		c.order = append([]string(nil), c.order[over:]...)
	}
}

// LookupRelease finds a release by id among recent search results and
// owner pins.
func (s *Service) LookupRelease(id string) (core.Release, bool) {
	rel, _, ok := s.LookupReleaseMeta(id)
	return rel, ok
}

// LookupReleaseMeta finds a release and its associated catalogue key in memory
// (recent search results and owner pins) without touching disk or database.
func (s *Service) LookupReleaseMeta(id string) (core.Release, core.RatingKey, bool) {
	c := &s.con
	c.mu.Lock()
	defer c.mu.Unlock()
	if r, ok := c.recent[id]; ok {
		return r.rel, r.titleKey, true
	}
	if keys := c.pinsByRelease[id]; len(keys) > 0 {
		p := c.pins[keys[0]]
		return p.Release, p.TitleKey, true
	}
	return core.Release{}, 0, false
}

// consoleTitleName is the owner-facing name of a title: "Show S01E02" for
// episodes, the title otherwise.
func consoleTitleName(t *core.Title) string {
	if t == nil {
		return ""
	}
	if t.Type == core.TypeEpisode || t.Key.Kind() == core.KindEpisode {
		show := t.ShowTitle
		if show == "" {
			show = t.Title
		}
		return fmt.Sprintf("%s S%02dE%02d", show, t.Season, t.Episode)
	}
	if t.Year > 0 {
		return fmt.Sprintf("%s (%d)", t.Title, t.Year)
	}
	return t.Title
}

// ---------------------------------------------------------------------------
// Profiles

// ConsoleProfiles lists the profiles interactive search can rank with:
// the configured profiles, plus ProfileNone and ProfileDownload. def is
// the server's Default profile.
func (s *Service) ConsoleProfiles() (def string, names []string) {
	q := s.qualityCfg()
	for _, p := range q.Profiles {
		if !slices.Contains(names, p.Name) {
			names = append(names, p.Name)
		}
	}
	if p, ok := core.FindProfile(q.Profiles, q.Default); ok {
		return p.Name, names
	}
	if len(names) > 0 {
		return names[0], names
	}
	return "", names
}

// consoleProfile resolves an interactive-search profile name. "" is the
// at-home profile of the title's library (t may be nil), else the Default.
// Profiles are not clamped to any client: the console ranks as a capable
// client would; client gates apply at play.
func (s *Service) consoleProfile(ctx context.Context, name string, t *core.Title) (core.QualityProfile, core.ClientCaps, error) {
	q := s.qualityCfg()
	home := func() core.QualityProfile {
		return evaluate(q, core.ClientCaps{}, nil, titleTarget(t, s.membershipFor(ctx, t))).choice.profile
	}
	switch name {
	case ProfileNone:
		return core.QualityProfile{Name: ProfileNone, AllowHDR: true, AllowDolbyVision: true, AllowCam: true}, core.ClientCaps{}, nil
	case ProfileDownload:
		caps := core.ClientCaps{Download: true}
		// This path bypasses SelectProfile, so snapshot the configured
		// ceiling here too, before the download reshape lowers it.
		return downloadProfile(snapshotConfiguredMaxHeight(copyProfile(home())), caps), caps, nil
	case "":
		return copyProfile(home()), core.ClientCaps{}, nil
	}
	if p, ok := core.FindProfile(q.Profiles, name); ok {
		return copyProfile(p), core.ClientCaps{}, nil
	}
	return core.QualityProfile{}, core.ClientCaps{}, fmt.Errorf("%w: %q", ErrUnknownProfile, name)
}

func copyProfile(p core.QualityProfile) core.QualityProfile {
	p.PreferredLanguages = append([]string(nil), p.PreferredLanguages...)
	p.AllowedQualities = append([]string(nil), p.AllowedQualities...)
	p.QualityOrder = config.CloneQualityOrder(p.QualityOrder)
	if p.CustomFormatScores != nil {
		m := make(map[string]int, len(p.CustomFormatScores))
		for k, v := range p.CustomFormatScores {
			m[k] = v
		}
		p.CustomFormatScores = m
	}
	return p
}

// ---------------------------------------------------------------------------
// Interactive search

// SearchOptions tune an interactive search.
type SearchOptions struct {
	// Profile names the quality profile to rank with: "" for the owner's
	// default, ProfileNone, ProfileDownload, or a configured profile.
	Profile string
	// Fresh bypasses the search cache (the fresh answer is cached).
	Fresh bool
}

// browserRelease is rel as the owner's browser may see it. NZB links carry
// the indexer's API key, magnet links can carry tracker passkeys, and an
// addon's stream URL and headers can carry the addon's (or its debrid
// account's) credentials; the console never needs any of them (pins and
// health checks look releases up by ID in the server's own results), so
// all are dropped. StreamOrigin is the owner's own addon origin and stays.
func browserRelease(rel core.Release) core.Release {
	rel.NZBURL, rel.MagnetURL = "", ""
	rel.StreamURL, rel.StreamHeaders = "", nil
	rel.AddonSubtitles = nil
	if rel.Protocol == core.ProtocolUnstated {
		rel.Protocol = ""
	}
	return rel
}

// browserPin is p with its release made safe for the browser.
func browserPin(p Pin) Pin {
	p.Release = browserRelease(p.Release)
	return p
}

// ConsoleRelease is one search result as Resolve would judge it.
type ConsoleRelease struct {
	Preferences        *releasepolicy.Result `json:"preferences,omitempty"`
	Release            core.Release          `json:"release"`
	Score              float64               `json:"score"`
	FormatScore        int                   `json:"formatScore"`
	MinimumFormatScore *int                  `json:"minimumFormatScore,omitempty"`
	CustomFormats      []FormatMatch         `json:"customFormats,omitempty"`
	Compatibility      string                `json:"compatibility,omitempty"`
	// Rejected and Reason are Resolve's verdict for this profile.
	Rejected bool   `json:"rejected"`
	Reason   string `json:"reason,omitempty"`
	// Rank is the 1-based position among accepted releases in the order
	// Resolve tries them (the pin first); 0 when rejected.
	Rank        int           `json:"rank,omitempty"`
	Winner      bool          `json:"winner,omitempty"`
	Blocked     bool          `json:"blocked,omitempty"`
	BlockReason string        `json:"blockReason,omitempty"`
	Pinned      bool          `json:"pinned,omitempty"`
	Health      *HealthResult `json:"health,omitempty"`
	// Route explains a move by source routing (routing.go).
	Route string `json:"route,omitempty"`
}

// ConsoleSearch is an interactive search answer.
type ConsoleSearch struct {
	TitleKey   core.RatingKey   `json:"titleKey,string"`
	TitleName  string           `json:"titleName"`
	Profile    string           `json:"profile"`
	Cached     bool             `json:"cached"`
	SearchedAt time.Time        `json:"searchedAt"`
	Duration   time.Duration    `json:"duration"`
	Winner     string           `json:"winner,omitempty"`  // release Resolve would try first
	Routing    string           `json:"routing,omitempty"` // source-routing decision, if any
	Pin        *Pin             `json:"pin,omitempty"`
	PinNote    string           `json:"pinNote,omitempty"`
	Releases   []ConsoleRelease `json:"releases"`
}

// SearchReleases runs the indexer search for a title (reusing candidates
// unless opts.Fresh or the previous search missed) and returns every result with the score,
// custom formats and rejection reason Resolve would give it, plus its
// blocklist, pin and last known health. It never health-checks.
func (s *Service) SearchReleases(ctx context.Context, t *core.Title, opts SearchOptions) (*ConsoleSearch, error) {
	if t == nil {
		return nil, fmt.Errorf("resolver: nil title")
	}
	if s.indexer == nil && s.vault == nil {
		return nil, fmt.Errorf("resolver: no indexer configured")
	}
	profile, caps, err := s.consoleProfile(ctx, opts.Profile, t)
	if err != nil {
		return nil, err
	}
	sreq := s.searchRequest(ctx, t)
	req := core.ResolveRequest{Title: t, Client: caps}
	library, _, _, _ := s.libraryCandidates(ctx, req, sreq, profile, "", nil, true)
	start := time.Now()
	var results []core.Release
	var cached bool
	if s.indexer != nil {
		fresh := opts.Fresh || s.searchNeedsRefresh(ctx, t, sreq)
		results, cached, err = s.searchWithNumbering(withSeasonSplit(ctx, wantedAudio(profile, nil, s.catalogLanguage()), t), &sreq, fresh)
		if err != nil && len(library) == 0 {
			return nil, err
		}
	}
	out := &ConsoleSearch{TitleKey: t.Key, TitleName: consoleTitleName(t), Profile: profile.Name,
		Cached: cached, SearchedAt: s.now(), Duration: time.Since(start), Releases: []ConsoleRelease{}}
	if err == nil && s.searchObserved != nil && len(results) > 0 {
		s.searchObserved(ctx, t, results)
	}
	for _, r := range library {
		results = withRelease(results, r)
	}
	s.rememberReleases(t, results)
	pinID := ""
	if p, ok := s.PinFor(t.Key); ok {
		out.Pin = &p
	}
	pin, note := s.pinForResolve(req)
	out.PinNote = note
	if pin != nil {
		if !pin.Fallback || s.preferenceEligible(t.Key, pin.Release) {
			pinID = pin.Release.ID
		}
		results = withRelease(results, pin.Release)
	}
	var trace Trace
	cands, _, err := s.rankCandidates(ctx, req, sreq, profile, results, &trace, pinID)
	if err != nil {
		return nil, err
	}
	cands = pinFirst(cands, pinID)
	rank := map[string]int{}
	for i, c := range cands {
		rank[c.rel.ID] = i + 1
	}
	if len(cands) > 0 {
		out.Winner = cands[0].rel.ID
		// New candidates revoke an old negative verdict; they are not yet
		// health-verified. Let the next Play validate them normally instead
		// of returning the earlier failure for the rest of its cooloff.
		if e, known := s.getAvailability(ctx, int64(t.Key)); known && !e.available {
			if err := s.forgetAvailability(ctx, t.Key); err != nil {
				s.log.Warn("resolver: clearing stale unavailability failed", "title", t.Key, "err", err)
			}
		}
	}
	out.Routing = trace.Routing
	// rankCandidates writes one trace row per result, in result order.
	for i, ct := range trace.Candidates {
		rel := results[i]
		cr := ConsoleRelease{Preferences: ct.Preferences, Release: browserRelease(rel), Score: ct.Score, CustomFormats: ct.CustomFormats,
			Compatibility: ct.CompatibilityReason, Rejected: ct.Rejected, Reason: ct.Reason,
			MinimumFormatScore: ct.MinimumFormatScore, Rank: rank[rel.ID], Winner: rel.ID == out.Winner && !ct.Rejected, Pinned: ct.Pinned, Route: ct.Route}
		// Rejected releases are scored too, so the owner can compare.
		pol := releasepolicy.Result{}
		if ct.Preferences != nil {
			pol = *ct.Preferences
		}
		if sc, err := s.scoreRelease(rel, profile, caps, t, pol, formatFacts{}); err == nil {
			cr.FormatScore = sc.counted
			if ct.Rejected {
				cr.Score, cr.CustomFormats = float64(sc.total), sc.matches
			}
		}
		cr.Release.Score = cr.Score
		reason, bad := s.badReasonRelease(rel)
		cr.Blocked, cr.BlockReason = bad, reason
		if h, ok := s.lastHealthRelease(ctx, rel); ok {
			cr.Health = &h
		}
		out.Releases = append(out.Releases, cr)
	}
	sort.SliceStable(out.Releases, func(i, j int) bool {
		a, b := out.Releases[i], out.Releases[j]
		if (a.Rank > 0) != (b.Rank > 0) {
			return a.Rank > 0
		}
		if a.Rank > 0 {
			return a.Rank < b.Rank
		}
		return a.Score > b.Score
	})
	return out, nil
}

const seasonSearchParallel = 4

// ConsoleSeasonPack is a season pack whose targeted episode files can be pinned
// across a season in one action.
type ConsoleSeasonPack struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	Indexer         string            `json:"indexer"`
	Size            int64             `json:"size"`
	Info            core.ReleaseInfo  `json:"info"`
	Score           float64           `json:"score"`
	FormatScore     int               `json:"formatScore"`
	EpisodeReleases map[string]string `json:"episodeReleases"`
}

// ConsoleSeasonEpisode is one episode's accepted candidates for bulk pinning.
type ConsoleSeasonEpisode struct {
	Key      core.RatingKey   `json:"key,string"`
	Season   int              `json:"season"`
	Episode  int              `json:"episode"`
	Title    string           `json:"title"`
	Aired    string           `json:"aired,omitempty"`
	Winner   string           `json:"winner,omitempty"`
	Pin      *Pin             `json:"pin,omitempty"`
	Releases []ConsoleRelease `json:"releases"`
}

// ConsoleSeasonSearch is an interactive search answer across a season's episodes.
type ConsoleSeasonSearch struct {
	SeasonKey  core.RatingKey         `json:"seasonKey,string"`
	ShowKey    core.RatingKey         `json:"showKey,string,omitempty"`
	TitleName  string                 `json:"titleName"`
	Season     int                    `json:"season"`
	Profile    string                 `json:"profile"`
	SearchedAt time.Time              `json:"searchedAt"`
	Duration   time.Duration          `json:"duration"`
	Packs      []ConsoleSeasonPack    `json:"packs"`
	Episodes   []ConsoleSeasonEpisode `json:"episodes"`
}

func consoleSeasonTitleName(season *core.Title, episodes []core.Title) string {
	show := ""
	num := 0
	label := ""
	if season != nil {
		show = season.ShowTitle
		if show == "" && season.Type == core.TypeShow {
			show = season.Title
		}
		num = season.Season
		if season.Type == core.TypeSeason {
			label = season.Title
		}
	}
	if show == "" && len(episodes) > 0 {
		show = episodes[0].ShowTitle
		if num == 0 {
			num = episodes[0].Season
		}
	}
	if label == "" {
		if num == 0 {
			label = "Specials"
		} else {
			label = fmt.Sprintf("Season %d", num)
		}
	}
	if show != "" {
		return show + " · " + label
	}
	return label
}

// SeasonReleases searches and ranks candidates for every aired episode in a
// season, plus any discovered season packs targeted per episode, and remembers
// every candidate so the owner can pin the season in one action.
func (s *Service) SeasonReleases(ctx context.Context, season *core.Title, episodes []core.Title, opts SearchOptions) (*ConsoleSeasonSearch, error) {
	ctx = withAlternateTVDBLookupBudget(ctx)
	if s.indexer == nil {
		return nil, fmt.Errorf("resolver: no indexer configured")
	}
	profile, caps, err := s.consoleProfile(ctx, opts.Profile, season)
	if err != nil {
		return nil, err
	}
	var seasonKey, showKey core.RatingKey
	seasonNum := 0
	if season != nil {
		seasonKey = season.Key
		showKey = season.ShowKey
		seasonNum = season.Season
	}
	// A source that answers whole seasons is asked once for this view.
	ctx = core.WithSeasonLookup(ctx)
	start := time.Now()
	cutoff := s.now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	eps := make([]core.Title, 0, len(episodes))
	for _, ep := range episodes {
		if ep.Key.Kind() != core.KindEpisode {
			continue
		}
		if !ep.Released.IsZero() && ep.Released.After(cutoff) {
			continue
		}
		eps = append(eps, ep)
	}
	sort.Slice(eps, func(i, j int) bool {
		if eps[i].Season != eps[j].Season {
			return eps[i].Season < eps[j].Season
		}
		if eps[i].Episode != eps[j].Episode {
			return eps[i].Episode < eps[j].Episode
		}
		return eps[i].Key < eps[j].Key
	})
	if seasonNum == 0 && len(eps) > 0 {
		seasonNum = eps[0].Season
	}
	if seasonKey == 0 && len(eps) > 0 {
		seasonKey = eps[0].Key.Parent()
	}
	if showKey == 0 && seasonKey.Kind() == core.KindSeason {
		showKey = seasonKey.Parent()
	}
	out := &ConsoleSeasonSearch{
		SeasonKey:  seasonKey,
		ShowKey:    showKey,
		TitleName:  consoleSeasonTitleName(season, eps),
		Season:     seasonNum,
		Profile:    profile.Name,
		SearchedAt: s.now(),
		Packs:      []ConsoleSeasonPack{},
		Episodes:   make([]ConsoleSeasonEpisode, 0, len(eps)),
	}
	if len(eps) == 0 {
		out.Duration = time.Since(start)
		return out, nil
	}

	sreqs := make([]core.SearchRequest, len(eps))
	for i := range eps {
		sreqs[i] = s.searchRequest(ctx, &eps[i])
	}

	type epFetch struct {
		results []core.Release
		err     error
	}
	fetched := make([]epFetch, len(eps))
	var rescuePacks []core.Release
	var wg sync.WaitGroup
	sem := make(chan struct{}, seasonSearchParallel)

	// The pack search gets its own copy: episode searches rewrite their
	// request in place (searchWithNumbering) while this one runs.
	packReq := sreqs[0]
	wg.Add(1)
	go func() {
		defer wg.Done()
		rescuePacks = s.searchSeasonPacks(ctx, packReq, opts.Fresh)
	}()

	for i := range eps {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				fetched[i].err = ctx.Err()
				return
			}
			defer func() { <-sem }()
			fetched[i].results, _, fetched[i].err = s.searchWithNumbering(ctx, &sreqs[i], opts.Fresh)
		}()
	}
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var rawPacks []core.Release
	seenPack := map[string]bool{}
	collectPack := func(rel core.Release) {
		if !rel.Info.FullSeason {
			return
		}
		pk := packIdentity(rel)
		if pk == "" || seenPack[pk] {
			return
		}
		seenPack[pk] = true
		rawPacks = append(rawPacks, rel)
	}
	for _, rel := range rescuePacks {
		collectPack(rel)
	}
	for _, f := range fetched {
		for _, rel := range f.results {
			collectPack(rel)
		}
	}

	// A failed episode lookup can still be covered by a pack or coexist
	// with results for other episodes. Report an error only if no lookup
	// supplied anything the drawer can show.
	if len(rawPacks) == 0 && !slices.ContainsFunc(fetched, func(f epFetch) bool { return len(f.results) > 0 }) {
		for _, f := range fetched {
			if f.err != nil {
				return nil, f.err
			}
		}
	}

	packMap := map[string]*ConsoleSeasonPack{}
	var packOrder []string

	for i := range eps {
		ep := &eps[i]
		results := append([]core.Release(nil), fetched[i].results...)
		for _, raw := range rawPacks {
			results = withRelease(results, retargetPack(raw, sreqs[i]))
		}
		s.rememberReleases(ep, results)
		if s.searchObserved != nil {
			// A release placed from a season answer is not what this
			// episode's own lookup returned, so it is not recorded for Play.
			lookup := core.SeasonLookupFrom(ctx)
			s.searchObserved(ctx, ep, slices.DeleteFunc(slices.Clone(results), func(r core.Release) bool { return lookup.Derived(r.GUID) }))
		}
		req := core.ResolveRequest{Title: ep, Client: caps}
		epOut := ConsoleSeasonEpisode{
			Key:      ep.Key,
			Season:   ep.Season,
			Episode:  ep.Episode,
			Title:    ep.Title,
			Releases: []ConsoleRelease{},
		}
		if !ep.Released.IsZero() {
			epOut.Aired = ep.Released.Format("2006-01-02")
		}
		if p, ok := s.PinFor(ep.Key); ok {
			bp := browserPin(p)
			epOut.Pin = &bp
		}
		pinID := ""
		if pin, _ := s.pinForResolve(req); pin != nil {
			if !pin.Fallback || s.preferenceEligible(ep.Key, pin.Release) {
				pinID = pin.Release.ID
			}
			results = withRelease(results, pin.Release)
		}
		var trace Trace
		cands, _, err := s.rankCandidatesLocal(ctx, req, sreqs[i], profile, results, &trace, pinID, true)
		if err != nil {
			return nil, err
		}
		cands = pinFirst(cands, pinID)
		rank := map[string]int{}
		for idx, c := range cands {
			rank[c.rel.ID] = idx + 1
		}
		if len(cands) > 0 {
			epOut.Winner = cands[0].rel.ID
			if e, known := s.getAvailability(ctx, int64(ep.Key)); known && !e.available {
				_ = s.forgetAvailability(ctx, ep.Key)
			}
		}
		for ri, ct := range trace.Candidates {
			rel := results[ri]
			if ct.Rejected && !ct.Pinned {
				continue
			}
			cr := ConsoleRelease{
				Preferences:        ct.Preferences,
				Release:            browserRelease(rel),
				Score:              ct.Score,
				CustomFormats:      ct.CustomFormats,
				Compatibility:      ct.CompatibilityReason,
				Rejected:           ct.Rejected,
				Reason:             ct.Reason,
				MinimumFormatScore: ct.MinimumFormatScore,
				Rank:               rank[rel.ID],
				Winner:             rel.ID == epOut.Winner && !ct.Rejected,
				Pinned:             ct.Pinned,
				Route:              ct.Route,
			}
			pol := releasepolicy.Result{}
			if ct.Preferences != nil {
				pol = *ct.Preferences
			}
			if sc, err := s.scoreRelease(rel, profile, caps, ep, pol, formatFacts{}); err == nil {
				cr.FormatScore = sc.counted
				if ct.Rejected {
					cr.Score, cr.CustomFormats = float64(sc.total), sc.matches
				}
			}
			cr.Release.Score = cr.Score
			reason, bad := s.badReasonRelease(rel)
			cr.Blocked, cr.BlockReason = bad, reason
			if h, ok := s.lastHealthRelease(ctx, rel); ok {
				cr.Health = &h
			}
			epOut.Releases = append(epOut.Releases, cr)
			if !ct.Rejected && rel.Info.FullSeason {
				pk := packIdentity(rel)
				entry, exists := packMap[pk]
				if !exists {
					entry = &ConsoleSeasonPack{
						ID:              pk,
						Name:            rel.Name,
						Indexer:         rel.Indexer,
						Size:            rel.Size,
						Info:            rel.Info,
						Score:           cr.Score,
						FormatScore:     cr.FormatScore,
						EpisodeReleases: map[string]string{},
					}
					packMap[pk] = entry
					packOrder = append(packOrder, pk)
				} else if cr.Score > entry.Score {
					entry.Score = cr.Score
					entry.FormatScore = cr.FormatScore
				}
				entry.EpisodeReleases[ep.Key.String()] = rel.ID
			}
		}
		sort.SliceStable(epOut.Releases, func(aIdx, bIdx int) bool {
			a, b := epOut.Releases[aIdx], epOut.Releases[bIdx]
			if (a.Rank > 0) != (b.Rank > 0) {
				return a.Rank > 0
			}
			if a.Rank > 0 {
				return a.Rank < b.Rank
			}
			return a.Score > b.Score
		})
		out.Episodes = append(out.Episodes, epOut)
	}

	for _, pk := range packOrder {
		if p := packMap[pk]; len(p.EpisodeReleases) > 0 {
			out.Packs = append(out.Packs, *p)
		}
	}
	sort.SliceStable(out.Packs, func(i, j int) bool {
		if len(out.Packs[i].EpisodeReleases) != len(out.Packs[j].EpisodeReleases) {
			return len(out.Packs[i].EpisodeReleases) > len(out.Packs[j].EpisodeReleases)
		}
		return out.Packs[i].Score > out.Packs[j].Score
	})
	out.Duration = time.Since(start)
	return out, nil
}

// ---------------------------------------------------------------------------
// Health

// HealthResult is the last known health of a release.
type HealthResult struct {
	ReleaseID string        `json:"releaseId"`
	CheckedAt time.Time     `json:"checkedAt"`
	Healthy   bool          `json:"healthy"`
	Reason    string        `json:"reason,omitempty"`
	Duration  time.Duration `json:"duration,omitempty"`
	// Source is "check" (an owner check), "verified" (passed a check
	// during resolution, still trusted) or "blocked" (on the blocklist).
	Source string `json:"source"`
	// Blocked reports the check put the release on the blocklist.
	Blocked bool `json:"blocked,omitempty"`
}

// lastHealthRelease reports what is known about a release's health without
// checking it.
func (s *Service) lastHealthRelease(ctx context.Context, rel core.Release) (HealthResult, bool) {
	id := rel.ID
	s.con.mu.Lock()
	h, ok := s.con.checks[id]
	s.con.mu.Unlock()
	if ok {
		return h, true
	}
	reason, bad := s.badReasonRelease(rel)
	if bad {
		return HealthResult{ReleaseID: id, Reason: reason, Source: "blocked"}, true
	}
	if at, ok := s.verifiedAtRelease(ctx, rel); ok {
		return HealthResult{ReleaseID: id, CheckedAt: at, Healthy: true, Source: "verified"}, true
	}
	return HealthResult{}, false
}

// verifiedAt is the time of a release's last passed health check while it
// is still trusted (healthTTL).
func (s *Service) verifiedAt(ctx context.Context, id string) (time.Time, bool) {
	if !s.recentlyVerified(ctx, id) {
		return time.Time{}, false
	}
	s.mu.RLock()
	at, ok := s.verified[id]
	s.mu.RUnlock()
	return at, ok
}

// CheckRelease health-checks one release on demand (a fresh check, never
// the verified cache): FetchNZB plus the health checker, exactly as
// resolution validates a candidate. A pass refreshes the verified cache;
// a definitive failure (missing or corrupt articles, a rejected release)
// is blocklisted automatically like a failed optimistic check. Transient
// failures are reported but change nothing. titleKey, when known, names
// the title for the blocklist.
func (s *Service) CheckRelease(ctx context.Context, releaseID string, titleKey core.RatingKey) (HealthResult, error) {
	// A release ID can be shared by pins targeting different files.
	// Without a title, only a single matching pin is unambiguous.
	s.con.mu.Lock()
	if keys := s.con.pinsByRelease[releaseID]; titleKey == 0 && len(keys) == 1 {
		titleKey = keys[0]
	}
	pin, hasPin := s.con.pins[titleKey]
	s.con.mu.Unlock()
	rel, ok := s.LookupRelease(releaseID)
	if hasPin && pin.Release.ID == releaseID {
		rel, ok = pin.Release, true
	}
	if !ok {
		return HealthResult{}, ErrUnknownRelease
	}
	vkey := vault.KeyOf(rel)
	if s.indexer == nil && (vkey == "" || s.vault == nil || rel.Protocol == core.ProtocolTorrent) {
		return HealthResult{}, fmt.Errorf("resolver: no indexer configured")
	}
	start := time.Now()
	res := HealthResult{ReleaseID: releaseID, Source: "check"}
	definitive := false
	var nzb []byte
	var vaultRec *vault.Record
	var err error
	if vkey != "" && s.vault != nil && rel.Protocol != core.ProtocolTorrent {
		vaultRec, err = s.vault.Get(ctx, vkey)
		if err == nil && vaultRec != nil && vaultRec.Kind == vault.KindUsenet && len(vaultRec.XML) > 0 {
			nzb = vaultRec.XML
		} else if s.indexer != nil {
			vaultRec = nil
			nzb, err = s.indexer.FetchNZB(ctx, rel)
		} else if err == nil {
			err = vault.ErrPayloadMissing
		}
	} else {
		nzb, err = s.indexer.FetchNZB(ctx, rel)
	}
	var extraKeys []string
	if err == nil {
		rel, extraKeys = s.learnReleaseContent(ctx, titleKey, rel, nzb)
	}
	switch {
	case err != nil:
		res.Reason = "nzb fetch: " + err.Error()
		definitive = permanentGrabFailure(err)
	case s.health == nil && vkey != "" && vaultRec != nil && s.verifier != nil:
		healthy, verr := vault.VerifyRecord(ctx, vaultRec, s.verifier)
		switch {
		case healthy && verr == nil:
			res.Healthy = true
			s.markVerifiedKeys(ctx, s.allVerificationKeys(rel, extraKeys...))
		case verr == nil:
			res.Reason, definitive = "health: missing articles", true
		default:
			res.Reason, definitive = verr.Error(), permanentFailure(verr)
		}
	case s.health == nil:
		res.Healthy = true
		res.Reason = "no health checker configured"
	default:
		healthy, herr := core.CheckReleaseHealth(ctx, s.health, releaseID, nzb)
		switch {
		case healthy && herr == nil:
			res.Healthy = true
			keys := s.allVerificationKeys(rel, extraKeys...)
			s.markVerifiedKeys(ctx, keys)
			if pin, ok := s.PinFor(titleKey); ok && pin.Fallback && pin.Release.ID == releaseID {
				// Let the next Auto try the checked preference, even after a restart.
				s.forgetFailedGrabs(ctx, keys)
				if urlKey, nzbHash, contentID := s.usenetVerdictKeys(rel, nzb); urlKey != "" || nzbHash != "" || contentID != "" {
					s.usenetVerdicts.Delete(urlKey, nzbHash, contentID)
				}
			}
		case herr == nil:
			res.Reason, definitive = "health: unhealthy", true
		default:
			res.Reason, definitive = herr.Error(), permanentFailure(herr)
		}
	}
	if ctx.Err() != nil {
		return HealthResult{}, ctx.Err()
	}
	res.CheckedAt, res.Duration = s.now(), time.Since(start)
	if res.Healthy || definitive {
		s.recordReputation(ctx, rel.Indexer, res.Healthy)
	}
	if vkey != "" && s.vault != nil {
		if res.Healthy {
			_ = s.vault.MarkHealth(ctx, vkey, vault.HealthOK)
		} else if definitive {
			_ = s.vault.MarkHealth(ctx, vkey, vault.HealthDead)
		}
	}
	if definitive {
		s.rememberTitleFor(rel, titleKey)
		if err := s.MarkBad(ctx, releaseID, "owner health check: "+res.Reason); err != nil {
			return HealthResult{}, err
		}
		res.Blocked = true
	}
	s.con.mu.Lock()
	if len(s.con.checks) >= maxHealthResults {
		oldest := ""
		var at time.Time
		for id, h := range s.con.checks {
			if oldest == "" || h.CheckedAt.Before(at) {
				oldest, at = id, h.CheckedAt
			}
		}
		delete(s.con.checks, oldest)
	}
	s.con.checks[releaseID] = res
	pinned := []core.RatingKey{}
	for k, p := range s.con.pins {
		if p.Release.ID == releaseID {
			pinned = append(pinned, k)
		}
	}
	s.con.mu.Unlock()
	status, reason := PinHealthy, ""
	switch {
	case definitive:
		status, reason = PinUnhealthy, res.Reason
	case !res.Healthy:
		status, reason = PinUnavailable, res.Reason
	}
	for _, k := range pinned {
		s.notePin(ctx, k, releaseID, status, reason)
	}
	return res, nil
}

// rememberTitleFor attaches a title to a remembered release that has none.
func (s *Service) rememberTitleFor(rel core.Release, key core.RatingKey) {
	if key == 0 {
		return
	}
	s.con.mu.Lock()
	defer s.con.mu.Unlock()
	if r, ok := s.con.recent[rel.ID]; ok && r.titleKey == 0 {
		r.titleKey = key
		s.con.recent[rel.ID] = r
	}
}

// ---------------------------------------------------------------------------
// Forget

// Forget clears what the resolver remembers about a title's search: its
// availability answer (and cool-off) and its cached search results, so
// the next play or search asks the indexers afresh.
func (s *Service) Forget(ctx context.Context, t *core.Title) error {
	if t == nil {
		return fmt.Errorf("resolver: nil title")
	}
	key := searchCacheKey(searchRequestFor(t))
	s.mu.Lock()
	for k := range s.recentWarmPicks {
		if k.title == t.Key {
			delete(s.recentWarmPicks, k)
		}
	}
	if s.vault != nil {
		boundMap(s.searchCache, maxSearchCache, func(e searchCacheEntry) bool { return !s.now().Before(e.expires) })
		s.searchCache[key] = searchCacheEntry{forgotten: true}
	} else {
		delete(s.searchCache, key)
	}
	delete(s.avail, int64(t.Key))
	s.mu.Unlock()
	s.InvalidateDetailVariants()
	return s.forgetAvailability(ctx, t.Key)
}

func (s *Service) forgetAvailability(ctx context.Context, key core.RatingKey) error {
	s.availPersistMu.Lock()
	defer s.availPersistMu.Unlock()
	s.mu.Lock()
	s.forgetAvailabilityEpochLocked(int64(key))
	delete(s.avail, int64(key))
	s.mu.Unlock()
	if s.db != nil {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM resolver_availability WHERE rating_key=?`, int64(key)); err != nil {
			return err
		}
	}
	s.notify("avail:" + key.String())
	return nil
}

// likePattern escapes a substring for LIKE ... ESCAPE '\' and lowercases
// it; callers compare against LOWER(column) (LIKE's case sensitivity
// differs between SQLite and PostgreSQL).
func likePattern(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(strings.ToLower(q)) + "%"
}
