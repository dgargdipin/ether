package availability

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

type FeedStatus struct {
	core.ReleaseFeed
	Selected    bool    `json:"selected"`
	LastAttempt int64   `json:"lastAttempt"`
	LastSync    int64   `json:"lastSync"`
	Gap         bool    `json:"gap"`
	Message     string  `json:"message"`
	Matched     int     `json:"matched"`
	Queued      bool    `json:"queued"`
	Progress    float64 `json:"progress,omitempty"`
	ETASeconds  int64   `json:"etaSeconds,omitempty"`
}
type Observation struct {
	Key           core.RatingKey `json:"key"`
	Title         string         `json:"title"`
	Release       string         `json:"release"`
	Protocol      string         `json:"protocol"`
	State         string         `json:"state"`
	Reason        string         `json:"reason"`
	FirstSeen     int64          `json:"firstSeen"`
	FirstVerified int64          `json:"firstVerified"`
	VerifiedAt    int64          `json:"verifiedAt"`
	NextCheck     int64          `json:"nextCheck"`
}
type Status struct {
	Mode                  string           `json:"mode"`
	Message               string           `json:"message"`
	Feeds                 []FeedStatus     `json:"feeds"`
	Usage                 map[string]int64 `json:"usage"`
	Counts                map[string]int   `json:"counts"`
	Recent                []Observation    `json:"recent"`
	Day                   string           `json:"day"`
	Ceilings              map[string]int64 `json:"ceilings,omitempty"`
	Effort                string           `json:"effort"`
	EffectiveFeedRequests int              `json:"effectiveFeedRequests"`
	EffectivePollMinutes  int              `json:"effectivePollMinutes"`
	EffectiveMaxPages     int              `json:"effectiveMaxPages"`
	OverAllowance         bool             `json:"overAllowance"`
}

func hasHTTPPlaybackSource(c config.Config) bool {
	for _, ix := range c.Indexers {
		if ix.Enabled && (ix.IsStremio() || ix.IsAddon() || ix.Protocol == core.ProtocolHTTP) {
			return true
		}
	}
	return false
}

func (s *Service) Status(ctx context.Context) (Status, error) {
	c := s.cfg().Availability
	live := s.budgets()
	out := Status{Mode: "off", Message: "Background monitoring and checks are off.", Feeds: []FeedStatus{}, Usage: map[string]int64{}, Ceilings: map[string]int64{}, Counts: map[string]int{}, Recent: []Observation{}, Day: s.now().UTC().Format("2006-01-02"), Effort: live.Effort, EffectiveFeedRequests: live.FeedRequests, EffectivePollMinutes: live.PollMinutes, EffectiveMaxPages: live.MaxPages}
	if c.Monitor {
		out.Mode = "monitoring"
		out.Message = "Watching configured indexers for eligible releases."
	}
	if c.Verify {
		out.Mode = "checking"
		out.Message = "Checking discovered releases within the background allowance."
	}
	if !s.usable("") && !s.usable(core.ProtocolTorrent) && !hasHTTPPlaybackSource(s.cfg()) {
		out.Message = "No playback provider is enabled."
	}
	feeds := s.feedSources()
	feedRows, err := s.consoleFeedRows(ctx, feeds)
	if err != nil {
		return out, err
	}
	for _, f := range feeds {
		row := feedRows[[2]string{f.ID, f.Generation}]
		x := FeedStatus{ReleaseFeed: f, Selected: selected(c.IndexerIDs, f.ID),
			LastAttempt: row.checked, LastSync: row.synced, Gap: row.gap != 0, Message: row.message, Matched: row.discovered}
		oldest, started := row.oldest, row.started
		x.Queued = x.Message == "Sync queued"
		if x.Gap && oldest > 0 {
			window := time.Duration(c.EffectiveMovieEvidenceDays()) * 24 * time.Hour
			covered := s.now().Sub(time.Unix(oldest, 0))
			if covered < 0 {
				covered = 0
			}
			if covered > window {
				covered = window
			}
			x.Progress = float64(covered) / float64(window)
			if started > 0 && x.Progress > 0.02 {
				elapsed := s.now().Sub(time.Unix(started, 0))
				x.ETASeconds = int64(max(0, elapsed.Seconds()) * (1 - x.Progress) / x.Progress)
			}
		}
		out.Feeds = append(out.Feeds, x)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT resource,used,ceiling FROM availability_budget WHERE day=?`, out.Day)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var k string
		var n, ceiling int64
		if err = rows.Scan(&k, &n, &ceiling); err != nil {
			rows.Close()
			return out, err
		}
		out.Usage[k] = n
		out.Ceilings[k] = ceiling
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	if used := out.Usage["feedRequests"]; (live.FeedRequests > 0 || live.CustomBudgets()) && used > int64(live.FeedRequests) && out.Ceilings["feedRequests"] >= used {
		out.OverAllowance = true
	}
	cutoff, policy := s.now().Add(-6*time.Hour).Unix(), s.policy()
	rows, err = s.db.QueryContext(ctx, `SELECT state,COUNT(*),0 FROM availability_releases GROUP BY state
		UNION ALL SELECT 'verified',COUNT(*),1 FROM availability_releases WHERE state='verified' AND policy=? AND verified_at>=?`, policy, cutoff)
	if err != nil {
		return out, err
	}
	var current int
	for rows.Next() {
		var k string
		var n, freshnessCount int
		if err = rows.Scan(&k, &n, &freshnessCount); err != nil {
			rows.Close()
			return out, err
		}
		if freshnessCount != 0 {
			current = n
		} else {
			out.Counts[k] = n
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	if stale := out.Counts["verified"] - current; stale > 0 {
		out.Counts["stale"] += stale
	}
	if current == 0 {
		delete(out.Counts, "verified")
	} else {
		out.Counts["verified"] = current
	}
	rows, err = s.db.QueryContext(ctx, `SELECT rating_key,title,name,protocol,state,reason,first_seen,first_verified,verified_at,next_check,policy FROM availability_releases ORDER BY last_seen DESC LIMIT 60`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var r Observation
		var p string
		if err = rows.Scan(&r.Key, &r.Title, &r.Release, &r.Protocol, &r.State, &r.Reason, &r.FirstSeen, &r.FirstVerified, &r.VerifiedAt, &r.NextCheck, &p); err != nil {
			return out, err
		}
		if r.State == "verified" && (p != policy || r.VerifiedAt < cutoff) {
			r.State = "stale"
			r.Reason = "Earlier verification needs refreshing"
		}
		out.Recent = append(out.Recent, r)
	}
	return out, rows.Err()
}

// Handler is mounted only inside the authenticated owner API.
func (s *Service) Handler() http.Handler {
	mux := &route.Mux{}
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.Status(r.Context())
		if err != nil {
			http.Error(w, "Availability status could not be loaded", 503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	})
	mux.HandleFunc("GET /summary", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.Summary(r.Context())
		if err != nil {
			http.Error(w, "Availability summary could not be loaded", 503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	})
	mux.HandleFunc("GET /titles", func(w http.ResponseWriter, r *http.Request) {
		rows, err := s.NewReleases(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rows)
	})
	mux.HandleFunc("GET /title/{key}", func(w http.ResponseWriter, r *http.Request) {
		key, err := core.ParseRatingKey(r.PathValue("key"))
		if err != nil {
			http.Error(w, "no such title", http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("view") == "spending" {
			before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
			v, err := s.titleSpending(r.Context(), key, before, r.URL.Query().Get("beforeId"))
			if err != nil {
				http.Error(w, "Spending history could not be loaded", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(v)
			return
		}
		v, err := s.explain(r.Context(), key, r.URL.Query().Get("includeRejections") == "1")
		if err != nil {
			http.Error(w, "Availability for this title could not be loaded", 503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	})
	mux.HandleFunc("POST /sync", func(w http.ResponseWriter, r *http.Request) {
		if !s.cfg().Availability.Monitor {
			http.Error(w, "Enable release monitoring first", 409)
			return
		}
		// Durable request: the cluster leader sees it on its next scheduler tick.
		if _, err := s.db.ExecContext(r.Context(), `UPDATE availability_feeds SET checked_at=0, polled_at=0, message=?`, "Sync queued"); err != nil {
			http.Error(w, "Could not schedule feed sync", 503)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	return mux
}
func (s *Service) verifiedKeys(ctx context.Context) []core.RatingKey {
	return s.loadVerifiedKeys(ctx, s.now(), s.policy(), nil, false)
}

// HomeRowsRevision tracks the evidence that feeds Newly Available shelves
// and moves verified titles forward in discovery rows.
func (s *Service) HomeRowsRevision(ctx context.Context, windows func() []HomeWindow) string {
	input := s.discoverySnapshot()
	genreShelf := frontend.OmitHomeAvailabilityRevision(ctx)
	newlyAvailable := input.availability.NewlyAvailable && !genreShelf
	if !newlyAvailable && !input.availability.PreferVerified {
		return ""
	}
	hash := sha256.New()
	writeKeys := func(keys []core.RatingKey) {
		var buf [8]byte
		for _, key := range keys {
			binary.BigEndian.PutUint64(buf[:], uint64(key))
			hash.Write(buf[:])
		}
		hash.Write(make([]byte, 8))
	}
	if input.availability.PreferVerified {
		// Prioritize only consults membership in this set. Verification can
		// reorder its candidates without changing any prioritized row.
		keys := s.verifiedKeysSnapshot(ctx, input.now, input.policy)
		slices.Sort(keys)
		writeKeys(keys)
	}
	if genreShelf {
		return fmt.Sprintf("verified.%x", hash.Sum(nil))
	}
	if newlyAvailable {
		for _, window := range windows() {
			writeKeys(s.homeKeys(ctx, input, window))
		}
	}
	return fmt.Sprintf("%t.%t.%x", newlyAvailable, input.availability.PreferVerified, hash.Sum(nil))
}

// verifiedKeysSnapshot is read once per request: Home prioritizes every
// row with it using the recent verified releases.
func (s *Service) verifiedKeysSnapshot(ctx context.Context, now time.Time, policy string) []core.RatingKey {
	keys, _ := reqmemo.Do(ctx, fmt.Sprintf("availability:verified:%p:%s", s, policy), func() ([]core.RatingKey, error) {
		return s.loadVerifiedKeys(ctx, now, policy, nil, true), nil
	})
	return slices.Clone(keys)
}

func (s *Service) loadVerifiedKeys(ctx context.Context, now time.Time, policy string, page []core.RatingKey, home bool) []core.RatingKey {
	cutoff := now.Add(-6 * time.Hour).Unix()
	// Read only the releases verified inside the window, by
	// availability_releases_verified_home (policy, verified_at, ...). A
	// recheck refreshes verified_at but keeps the release's original
	// first_verified, so a first_verified walk bounded by the oldest recent
	// verification can read the policy's whole verified history. The window
	// holds what was verified in the last six hours, whatever the library size.
	feed, fence := "availability_releases a", " OFFSET 0"
	if store.DialectOf(s.db) == store.SQLite {
		feed, fence = feed+" INDEXED BY availability_releases_verified_home", ""
	}
	// Keep the latest first_verified for each title, with a deterministic
	// release tie-break, then order the few recent titles.
	policyKeys := func(stamp string) string {
		return `SELECT v.rating_key,v.first_verified FROM (
		SELECT a.rating_key,a.first_verified FROM ` + feed + `
		WHERE a.policy=` + stamp + ` AND a.state='verified' AND a.verified_at>=?
		AND NOT EXISTS (SELECT 1 FROM availability_releases b
			WHERE b.policy=a.policy AND b.rating_key=a.rating_key AND b.state='verified' AND b.verified_at>=?
			AND (b.first_verified,b.id,b.source_id)>(a.first_verified,a.id,a.source_id) LIMIT 1 OFFSET 0)` + fence + `
		) v ORDER BY v.first_verified DESC,v.rating_key LIMIT 1000`
	}
	query := policyKeys("?")
	args := []any{policy, cutoff, cutoff}
	if home {
		query = homeEvidenceKeysSQL(policy, policyKeys)
		args = append(args, args...)
	}
	if page != nil {
		// Keep the existing verification order and selection. Only the
		// preferred titles on this shelf can affect its item order.
		source, bound := store.IntegerKeyRows(store.DialectOf(s.db), page)
		query = "SELECT * FROM (" + query + ") preferred WHERE rating_key IN (" + source + ")"
		args = append(args, bound)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []core.RatingKey
	for rows.Next() {
		var k core.RatingKey
		var verified int64
		if rows.Scan(&k, &verified) == nil {
			out = append(out, k)
		}
	}
	if err := rows.Err(); err != nil {
		s.log.Warn("availability verified keys not fully loaded", "err", err)
	}
	return out
}
func (s *Service) Prioritize(ctx context.Context, items []core.Title) []core.Title {
	input := s.discoverySnapshot()
	items = s.filterDiscoverySnapshot(ctx, items, input)
	if !input.availability.PreferVerified || len(items) == 0 {
		return items
	}
	var keys []core.RatingKey
	if frontend.OmitHomeAvailabilityRevision(ctx) {
		page := make([]core.RatingKey, len(items))
		for i, item := range items {
			page[i] = item.Key
		}
		keys = s.loadVerifiedKeys(ctx, input.now, input.policy, page, true)
	} else {
		keys = s.verifiedKeysSnapshot(ctx, input.now, input.policy)
	}
	known := map[core.RatingKey]bool{}
	for _, k := range keys {
		known[k] = true
	}
	out := append([]core.Title(nil), items...)
	sort.SliceStable(out, func(i, j int) bool { return known[out[i].Key] && !known[out[j].Key] })
	return out
}

// HomeWindow selects a Home shelf's media and lookback. The first row of
// each media type keeps its existing hub ID, including for clients' More links.
type HomeWindow struct {
	Media  core.MediaType
	Window string
	RowID  string
	Filter func([]core.Title) []core.Title
}

func (w HomeWindow) cutoff(now time.Time) time.Time {
	// Use rolling durations so the row ages out consistently across time zones.
	days := 60
	switch w.Window {
	case "2-weeks":
		days = 14
	case "1-month":
		days = 30
	case "3-months":
		days = 90
	}
	return now.Add(-time.Duration(days) * 24 * time.Hour)
}

// A follower can still use the previous policy after its peer commits the
// relabel. Read only the exact policy pair recorded at cutover, with a
// bounded index scan for each stamp before deduplicating titles.
func homeEvidenceKeysSQL(policy string, policyKeys func(string) string) string {
	paired := "(SELECT previous_policy FROM availability_home_policy_aliases WHERE current_policy=?)"
	if !strings.HasPrefix(policy, store.AvailabilityPolicyPrefix) {
		paired = "(SELECT current_policy FROM availability_home_policy_aliases WHERE previous_policy=? ORDER BY current_policy LIMIT 1)"
	}
	return `WITH active_keys AS (` + policyKeys("?") + `),
 paired_keys AS (` + policyKeys(paired) + `)
 SELECT rating_key,MAX(first_verified) AS first_verified FROM (
  SELECT rating_key,first_verified FROM active_keys
  UNION ALL
  SELECT rating_key,first_verified FROM paired_keys
 ) home_keys
 GROUP BY rating_key ORDER BY first_verified DESC,rating_key LIMIT 1000`
}

func (s *Service) homeKeys(ctx context.Context, input discoverySnapshot, window HomeWindow) []core.RatingKey {
	keys, _ := reqmemo.Do(ctx, fmt.Sprintf("availability:home:%p:%s:%s:%s", s, input.policy, window.Media, window.Window), func() ([]core.RatingKey, error) {
		lo, hi := core.MovieKey(0), core.ShowKey(0)
		var extraLo, extraHi core.RatingKey
		if window.Media == core.TypeEpisode {
			lo, hi = core.EpisodeKey(0, 0, 0), core.CollectionKey(0)
			extraLo = core.RatingKey(core.AllocatedEpisodeBase + 1)
			extraHi = core.RatingKey(core.AllocatedEpisodeBase + core.AllocatedKeyMaxSeq)
		}
		// Walk the feed in display order and keep only the most recent row
		// per title. An indexed point probe also breaks ties between multiple
		// releases verified in the same second, so the LIMIT counts titles.
		from := "availability_releases a"
		db := store.CatalogueReader(ctx, s.db)
		if store.DialectOf(s.db) == store.SQLite {
			from += " INDEXED BY availability_releases_home_order"
		}
		now := input.now.Unix()
		policyKeys := func(policy string) string {
			return `SELECT a.rating_key,a.first_verified FROM ` + from + `
 WHERE a.state='verified' AND a.policy=` + policy + ` AND a.first_verified BETWEEN ? AND ?
 AND ((a.rating_key>=? AND a.rating_key<?) OR (a.rating_key>=? AND a.rating_key<?))
 AND NOT EXISTS (SELECT 1 FROM availability_releases b
  WHERE b.state='verified' AND b.policy=a.policy AND b.rating_key=a.rating_key
  AND b.first_verified<=? AND (b.first_verified,b.id,b.source_id)>(a.first_verified,a.id,a.source_id)
  LIMIT 1 OFFSET 0)
 ORDER BY a.first_verified DESC,a.rating_key LIMIT 1000`
		}
		query := homeEvidenceKeysSQL(input.policy, policyKeys)
		args := []any{input.policy, window.cutoff(input.now).Unix(), now, lo, hi, extraLo, extraHi, now}
		rows, err := store.QueryRead(ctx, db, query, append(args, args...)...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var keys []core.RatingKey
		for rows.Next() {
			var key core.RatingKey
			var verified int64
			if err := rows.Scan(&key, &verified); err != nil {
				return nil, err
			}
			keys = append(keys, key)
		}
		return keys, rows.Err()
	})
	// The catalogue may compact the input when it deduplicates keys.
	return slices.Clone(keys)
}

func (s *Service) Hubs(ctx context.Context, limit int, windows []HomeWindow) []core.Hub {
	return s.ScopedHubs(ctx, limit, windows, nil)
}

// ScopedHubs applies library membership before taking the requested prefix.
func (s *Service) ScopedHubs(ctx context.Context, limit int, windows []HomeWindow, scope func([]core.Title) []core.Title) []core.Hub {
	// Coalesce discovery requests until the next leader cycle. Feed polling
	// and queued watchlist checks keep their own schedules.
	s.noteDiscoveryDemand()
	input := s.discoverySnapshot()
	if !input.availability.NewlyAvailable {
		return nil
	}
	limit = min(200, max(1, limit))
	var out []core.Hub
	for _, window := range windows {
		keys := s.homeKeys(ctx, input, window)
		if len(keys) == 0 {
			continue
		}
		items, err := s.d.Catalog.CachedTitles(ctx, keys)
		if err != nil {
			continue
		}
		items = s.filterDiscoverySnapshot(ctx, items, input)
		if scope != nil {
			items = scope(items)
		}
		if window.Filter != nil {
			items = window.Filter(items)
		}
		hub := core.Hub{ID: "availability.movies", Title: "Newly available movies", Type: window.Media}
		if window.Media == core.TypeEpisode {
			hub.ID, hub.Title = "availability.episodes", "Newly available episodes"
		}
		if window.RowID != "" {
			hub.ID += "." + window.RowID
		}
		for _, title := range items {
			if title.Type == window.Media && title.IsReleased(input.now) {
				hub.Items = append(hub.Items, title)
				if len(hub.Items) == limit {
					break
				}
			}
		}
		if len(hub.Items) > 0 {
			out = append(out, hub)
		}
	}
	return out
}
