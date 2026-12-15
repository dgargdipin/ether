// Package markers supplies release-duration-specific skip ranges. Remote
// lookups are opt-in and cached; no submissions are ever sent.
package markers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("markers", 1, `CREATE TABLE markers_cache(rating_key INTEGER NOT NULL,runtime_ms INTEGER NOT NULL,ranges TEXT NOT NULL,expires_at INTEGER NOT NULL,PRIMARY KEY(rating_key,runtime_ms));`)
	// Older rows cannot distinguish an explicit whole-title range from empty endpoints.
	store.Register("markers", 5, `DELETE FROM markers_cache;`)
}

type Marker = frontend.MarkerRange

// Lookup is the live skip-marker configuration.
// IntroOff and CreditsOff hide those buttons. The zero value offers both.
type Lookup struct {
	Enabled     bool
	APIKey      string
	IntroOff    bool
	CreditsOff  bool
	SourceOrder []string
	// SkipDB turns the built-in SkipDB source on. Reads are open, so it has
	// no key requirement; results are cached like a plugin source.
	SkipDB       bool
	SkipDBAPIKey string
}

type Options struct {
	Config func() Lookup // current IntroDB lookup and which skip buttons are offered

	Logger     *slog.Logger
	DB         *sql.DB
	Enabled    bool
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
	TTL        time.Duration
	Now        func() time.Time

	// Aligner, when set, shifts TheIntroDB markers from the reference
	// runtime they were submitted against into the played release's
	// timeline (dialogue-based, no video downloaded).
	Aligner core.TimelineAligner
	// AlignTimeout bounds one marker-shifting alignment (default 10s);
	// on failure the unshifted markers are kept.
	AlignTimeout time.Duration
	// Dialogue supplies already-available subtitle cue times for the
	// played release (cached sidecars), used for stinger detection.
	Dialogue func(ctx context.Context, key core.RatingKey, info core.MediaInfo) ([]DialogueCue, bool)
}

const (
	maxConcurrentWarms = 4
	defaultWarmTimeout = 15 * time.Second
	maxLoggedEntries   = 2048
)

type markerCacheKey struct {
	key       core.RatingKey
	runtimeMS int64
}

type markerWarmKey struct {
	markerCacheKey
	source string
}

type markerLogKey struct {
	key    core.RatingKey
	reason string
}

type Service struct {
	o Options

	fetchFlight flight.Group[markerCacheKey, []Marker]

	warmMu     sync.Mutex
	warming    map[markerWarmKey]chan struct{}
	warmWG     sync.WaitGroup
	warmCtx    context.Context
	warmCancel context.CancelFunc
	warmClosed bool

	logMu  sync.Mutex
	logged map[markerLogKey]struct{}
}

func New(o Options) *Service {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.BaseURL == "" {
		o.BaseURL = "https://api.theintrodb.org/v4"
	}
	if o.HTTPClient == nil {
		o.HTTPClient = egress.Client(egress.CapMetadata, 2*time.Second)
	}
	if o.TTL <= 0 {
		o.TTL = 7 * 24 * time.Hour
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	warmCtx, warmCancel := context.WithCancel(context.Background())
	return &Service{
		o:          o,
		warming:    map[markerWarmKey]chan struct{}{},
		warmCtx:    warmCtx,
		warmCancel: warmCancel,
		logged:     map[markerLogKey]struct{}{},
	}
}

func (s *Service) logOnce(level slog.Level, key core.RatingKey, reason, msg string, args ...any) {
	if s == nil {
		return
	}
	log := s.o.Logger
	if log == nil {
		log = slog.Default()
	}
	lk := markerLogKey{key: key, reason: reason}
	s.logMu.Lock()
	if s.logged == nil {
		s.logged = map[markerLogKey]struct{}{}
	}
	if _, seen := s.logged[lk]; seen {
		s.logMu.Unlock()
		return
	}
	if len(s.logged) >= maxLoggedEntries {
		clear(s.logged)
	}
	s.logged[lk] = struct{}{}
	s.logMu.Unlock()
	log.Log(context.Background(), level, msg, args...)
}

// Warm fetches and caches remote markers for a single playing release off the
// caller's request path. Concurrent requests for the same (key, duration) share
// one fetch, and total in-flight background warms are bounded.
func (s *Service) Warm(key core.RatingKey, info core.MediaInfo) <-chan struct{} {
	if s == nil || info.UnmappedEpisodeTimeline || info.Estimated || info.Duration <= 0 || (key.Kind() != core.KindEpisode && key.Kind() != core.KindMovie) {
		return completedWarm()
	}
	enabled, _, _, _ := s.lookup()
	if !enabled {
		return completedWarm()
	}
	return s.warmIntroDB(key, info, introDBTargetForKey(key))
}

func (s *Service) warmIntroDB(key core.RatingKey, info core.MediaInfo, target introDBTarget) <-chan struct{} {
	return s.warm(key, info.Duration, "theintrodb", func(ctx context.Context) {
		_, _ = s.introDBMarkers(ctx, key, info, target)
	})
}

func completedWarm() <-chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}

func (s *Service) warm(key core.RatingKey, duration time.Duration, source string, run func(context.Context)) <-chan struct{} {
	ck := markerWarmKey{markerCacheKey: markerCacheKey{key: key, runtimeMS: duration.Milliseconds()}, source: source}
	s.warmMu.Lock()
	if s.warmClosed {
		s.warmMu.Unlock()
		return completedWarm()
	}
	if s.warming == nil {
		s.warming = map[markerWarmKey]chan struct{}{}
	}
	if ch, ok := s.warming[ck]; ok {
		s.warmMu.Unlock()
		return ch
	}
	active := 0
	for running := range s.warming {
		if running.source == source {
			active++
		}
	}
	if active >= maxConcurrentWarms {
		s.warmMu.Unlock()
		s.logOnce(slog.LevelDebug, key, "warm-busy", "marker warm skipped: concurrency limit reached", "key", key, "duration_ms", ck.runtimeMS, "source", source)
		return completedWarm()
	}
	baseCtx := s.warmCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	done := make(chan struct{})
	s.warming[ck] = done
	s.warmWG.Add(1)
	s.warmMu.Unlock()

	timeout := defaultWarmTimeout
	if s.o.AlignTimeout > 0 && s.o.AlignTimeout+5*time.Second > timeout {
		timeout = s.o.AlignTimeout + 5*time.Second
	}
	go func() {
		defer func() {
			s.warmMu.Lock()
			delete(s.warming, ck)
			s.warmMu.Unlock()
			close(done)
			s.warmWG.Done()
		}()
		wctx, cancel := context.WithTimeout(baseCtx, timeout)
		defer cancel()
		run(wctx)
	}()
	return done
}

// Close cancels any in-flight background marker warms and waits for them to exit.
func (s *Service) Close() {
	if s == nil {
		return
	}
	s.warmMu.Lock()
	s.warmClosed = true
	cancel := s.warmCancel
	s.warmMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.warmWG.Wait()
}

func (s *Service) lookup() (enabled bool, apiKey string, intro, credits bool) {
	intro, credits = true, true
	enabled, apiKey = s.o.Enabled, s.o.APIKey
	if s.o.Config == nil {
		return
	}
	cfg := s.o.Config()
	return cfg.Enabled, cfg.APIKey, !cfg.IntroOff, !cfg.CreditsOff
}

// skipDBEnabled reports whether the built-in SkipDB source is switched on.
func (s *Service) skipDBEnabled() bool {
	return s.o.Config != nil && s.o.Config().SkipDB
}

func offer(in []Marker, intro, credits bool) []Marker {
	if (intro && credits) || len(in) == 0 {
		return in
	}
	out := make([]Marker, 0, len(in))
	for _, m := range in {
		switch m.Type {
		case "intro", "recap":
			if intro {
				out = append(out, m)
			}
		case "credits":
			if credits {
				out = append(out, m)
			}
		default:
			out = append(out, m)
		}
	}
	return out
}

// dropMovieBumpers removes an intro that only covers the studio cards at
// the head of a movie. TheIntroDB's row for The Matrix is one submission
// from the start of the file to 40s; the film has no title sequence, and
// Plex was offering Skip Intro at 0:23.
func dropMovieBumpers(key core.RatingKey, in []Marker) []Marker {
	if key.Kind() != core.KindMovie {
		return in
	}
	out := make([]Marker, 0, len(in))
	for _, m := range in {
		if m.Type == "intro" && m.StartMS <= 1000 && m.EndMS-m.StartMS <= 90_000 {
			continue
		}
		out = append(out, m)
	}
	return out
}

func valid(m Marker, d time.Duration) bool {
	return (m.Type == "intro" || m.Type == "credits" || m.Type == "recap" || m.Type == "preview") && m.StartMS >= 0 && m.EndMS > m.StartMS && m.EndMS <= d.Milliseconds()
}

// FromChapters returns the chapter-only skip timeline when no marker
// service is available.
func FromChapters(info core.MediaInfo) []Marker {
	return ApplyStingers(chapterMarkers(info), StingersFromChapters(info), info.Duration)
}

// chapterMarkers collects explicit chapter ranges for source selection.
func chapterMarkers(info core.MediaInfo) []Marker {
	var out []Marker
	for _, chapter := range info.Chapters {
		c, ok := chapter.OnTimeline(info.Duration)
		if !ok {
			continue
		}
		m := Marker{
			Type: chapterKind(c.Title), StartMS: c.Start.Milliseconds(),
			EndMS: c.End.Milliseconds(), Source: "chapter",
		}
		if valid(m, info.Duration) {
			out = append(out, m)
		}
	}
	return out
}

var errPartialIntroDB = errors.New("theintrodb cache has incomplete ranges")

// Partial responses keep their usable ranges for cached readers while allowing
// live lookups to retry. Complete responses retain the plain array format.
type partialIntroDBCache struct {
	Ranges []Marker `json:"partial"`
}

func decodeIntroDBCache(raw string) ([]Marker, error) {
	if strings.HasPrefix(strings.TrimSpace(raw), "{") {
		var row partialIntroDBCache
		if err := json.Unmarshal([]byte(raw), &row); err != nil {
			return nil, err
		}
		if len(row.Ranges) == 0 {
			return nil, errors.New("invalid partial theintrodb cache row")
		}
		return row.Ranges, errPartialIntroDB
	}
	var ranges []Marker
	if err := json.Unmarshal([]byte(raw), &ranges); err != nil {
		return nil, err
	}
	return ranges, nil
}

func (s *Service) cached(ctx context.Context, key core.RatingKey, d time.Duration) ([]Marker, bool, error) {
	if s.o.DB == nil {
		return nil, false, nil
	}
	var raw string
	var exp int64
	err := s.o.DB.QueryRowContext(ctx, `SELECT ranges,expires_at FROM markers_cache WHERE rating_key=? AND runtime_ms=?`, int64(key), d.Milliseconds()).Scan(&raw, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if exp <= s.o.Now().Unix() {
		return nil, false, nil
	}
	out, err := decodeIntroDBCache(raw)
	return out, err == nil, err
}
func (s *Service) Put(ctx context.Context, key core.RatingKey, d time.Duration, ranges []Marker) error {
	return s.putIntroDB(ctx, key, d, ranges, false)
}

func (s *Service) putIntroDB(ctx context.Context, key core.RatingKey, d time.Duration, ranges []Marker, partial bool) error {
	if s.o.DB == nil {
		return errors.New("marker cache requires database")
	}
	for _, m := range ranges {
		if !valid(m, d) {
			return errors.New("invalid marker range")
		}
	}
	var payload any = ranges
	if partial {
		payload = partialIntroDBCache{Ranges: ranges}
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = s.o.DB.ExecContext(ctx, `INSERT INTO markers_cache VALUES(?,?,?,?) ON CONFLICT(rating_key,runtime_ms) DO UPDATE SET ranges=excluded.ranges,expires_at=excluded.expires_at`, int64(key), d.Milliseconds(), string(b), s.o.Now().Add(s.o.TTL).Unix())
	return err
}

// Markers returns the skip ranges for one probed release: chapter and
// remote markers (shifted into this release's timeline when they were
// submitted against a different cut), with stinger scenes cut out of the
// credits ranges.
func (s *Service) Markers(ctx context.Context, key core.RatingKey, info core.MediaInfo) ([]Marker, error) {
	if info.UnmappedEpisodeTimeline || info.Estimated || info.Duration <= 0 {
		return nil, nil
	}
	remote, err := s.introDBMarkers(ctx, key, info, introDBTargetForKey(key))
	return s.reduceMarkers(ctx, key, info, remote, err)
}

// CachedMarkers uses chapters and locally cached ranges only. It never fetches
// or aligns remote markers, making it safe for non-resolving detail pages.
func (s *Service) CachedMarkers(ctx context.Context, key core.RatingKey, info core.MediaInfo) ([]Marker, error) {
	if info.UnmappedEpisodeTimeline || info.Estimated || info.Duration <= 0 {
		return nil, nil
	}
	var remote []Marker
	var err error
	if enabled, _, _, _ := s.lookup(); enabled {
		remote, _, err = s.cached(ctx, key, info.Duration)
	}
	return s.reduceMarkers(ctx, key, info, remote, err)
}

func (s *Service) reduceMarkers(ctx context.Context, key core.RatingKey, info core.MediaInfo, remote []Marker, remoteErr error) ([]Marker, error) {
	out, err := s.mergeSources(ctx, key, info.Duration, chapterMarkers(info), remote)
	_, _, intro, credits := s.lookup()
	return offer(s.applyStingers(ctx, key, info, out), intro, credits), errors.Join(remoteErr, err)
}

// applyStingers detects mid-/post-credits scenes (chapters first, then
// resumed dialogue from already-available subtitle text) and cuts them
// out of the credits markers.
func (s *Service) applyStingers(ctx context.Context, key core.RatingKey, info core.MediaInfo, out []Marker) []Marker {
	if len(out) == 0 || info.Duration <= 0 {
		return out
	}
	stingers := StingersFromChapters(info)
	if s.o.Dialogue != nil {
		creditsStart, hasCredits := time.Duration(0), false
		for _, m := range out {
			if m.Type == "credits" && (!hasCredits || time.Duration(m.StartMS)*time.Millisecond < creditsStart) {
				creditsStart, hasCredits = time.Duration(m.StartMS)*time.Millisecond, true
			}
		}
		if hasCredits {
			if cues, ok := s.o.Dialogue(ctx, key, info); ok {
				stingers = append(stingers, StingersFromDialogue(cues, creditsStart, info.Duration)...)
			}
		}
	}
	return ApplyStingers(out, stingers, info.Duration)
}

func (s *Service) introDBMarkers(ctx context.Context, key core.RatingKey, info core.MediaInfo, target introDBTarget) ([]Marker, error) {
	enabled, apiKey, _, _ := s.lookup()
	if !enabled || (key.Kind() != core.KindEpisode && key.Kind() != core.KindMovie) {
		return nil, nil
	}
	cached, ok, err := s.cached(ctx, key, info.Duration)
	if ok || (err != nil && !errors.Is(err, errPartialIntroDB)) || target.tmdb <= 0 {
		return cached, err
	}
	ck := markerCacheKey{key: key, runtimeMS: info.Duration.Milliseconds()}
	remote, err := s.fetchFlight.Do(ctx, ck, func(fctx context.Context) ([]Marker, error) {
		previous, ok, cerr := s.cached(fctx, key, info.Duration)
		if ok || (cerr != nil && !errors.Is(cerr, errPartialIntroDB)) {
			return previous, cerr
		}
		fetched, refDuration, ferr := s.fetch(fctx, target, info.Duration, apiKey)
		fetched = s.shiftToPlayed(fctx, key, fetched, refDuration, info.Duration)
		if ferr != nil {
			s.logOnce(slog.LevelInfo, key, "theintrodb-err", "theintrodb marker fetch failed", "key", key, "tmdb_id", key.TMDB(), "duration_ms", ck.runtimeMS, "err", ferr)
			if len(fetched) == 0 {
				return previous, ferr
			}
		} else if len(fetched) == 0 {
			s.logOnce(slog.LevelDebug, key, "theintrodb-empty", "theintrodb returned no markers", "key", key, "tmdb_id", key.TMDB(), "duration_ms", ck.runtimeMS)
		} else if s.o.Logger != nil {
			s.o.Logger.Debug("theintrodb markers fetched", "key", key, "tmdb_id", key.TMDB(), "duration_ms", ck.runtimeMS, "count", len(fetched))
		}
		if s.o.DB != nil {
			if perr := s.putIntroDB(fctx, key, info.Duration, fetched, ferr != nil); perr != nil {
				s.logOnce(slog.LevelWarn, key, "cache-put-err", "marker cache write failed", "key", key, "duration_ms", ck.runtimeMS, "err", perr)
				return fetched, errors.Join(ferr, perr)
			}
		}
		return fetched, ferr
	})
	if err != nil && len(remote) == 0 {
		return cached, err
	}
	return remote, err
}

// fetch reads TheIntroDB markers. The second result is the reference
// runtime the returned timestamps were submitted against
// (group_duration_ms, present with details=true), or 0 when the API does
// not say; markers are validated against it when known.
func (s *Service) fetch(ctx context.Context, target introDBTarget, d time.Duration, apiKey string) ([]Marker, time.Duration, error) {
	q := url.Values{"tmdb_id": {strconv.FormatInt(target.tmdb, 10)}, "duration_ms": {strconv.FormatInt(d.Milliseconds(), 10)}, "merge_unknown": {"false"}, "details": {"true"}}
	if target.episode > 0 {
		q.Set("season", strconv.Itoa(target.season))
		q.Set("episode", strconv.Itoa(target.episode))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(s.o.BaseURL, "/")+"/media?"+q.Encode(), nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", httpclient.UserAgent())
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := s.o.HTTPClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return nil, 0, nil
	}
	if resp.StatusCode != 200 {
		return nil, 0, fmt.Errorf("theintrodb: HTTP %d", resp.StatusCode)
	}
	var body map[string]json.RawMessage
	if err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return nil, 0, err
	}
	ref := d
	for _, field := range []string{"group_duration_ms", "groupDurationMs"} {
		var ms *int64
		if raw := body[field]; len(raw) > 0 && json.Unmarshal(raw, &ms) == nil && ms != nil && *ms > 0 {
			ref = time.Duration(*ms) * time.Millisecond
			break
		}
	}
	var out []Marker
	var problems []error
	for _, kind := range []string{"intro", "credits", "recap"} {
		raw := body[kind]
		if len(raw) == 0 {
			continue
		}
		var ranges []struct {
			Start *int64 `json:"start_ms"`
			End   *int64 `json:"end_ms"`
		}
		if err = json.Unmarshal(raw, &ranges); err != nil {
			problems = append(problems, fmt.Errorf("theintrodb: invalid %s ranges: %w", kind, err))
			continue
		}
		for _, r := range ranges {
			if r.Start == nil && r.End == nil {
				continue
			}
			start, end := int64(0), ref.Milliseconds()
			if r.Start != nil {
				start = *r.Start
			}
			if r.End != nil {
				end = *r.End
			}
			m := Marker{Type: kind, StartMS: start, EndMS: end, Final: kind == "credits" && end == ref.Milliseconds(), Source: "theintrodb"}
			if valid(m, ref) {
				out = append(out, m)
			}
		}
	}
	if ref == d {
		ref = 0 // no distinct reference runtime reported
	}
	return out, ref, errors.Join(problems...)
}

// shiftToPlayed maps remote markers from their reference runtime into the
// played release's timeline via dialogue alignment. When the runtimes
// agree, no aligner is configured, or alignment is not confident, the
// markers are kept as-is (validated against the played runtime, exactly
// the previous behaviour).
func (s *Service) shiftToPlayed(ctx context.Context, key core.RatingKey, remote []Marker, ref, played time.Duration) []Marker {
	clamp := func(in []Marker) []Marker {
		out := in[:0]
		for _, m := range in {
			// A marker that runs to the reference tail (an open-ended
			// credits range) runs to ours: unshifted, it would end past a
			// shorter played release and be dropped, or stop short of a
			// longer one's end and lose final.
			if ref > 0 && m.EndMS >= ref.Milliseconds()-500 && m.StartMS < played.Milliseconds() {
				m.EndMS = played.Milliseconds()
				m.Final = m.Type == "credits"
			}
			if valid(m, played) {
				out = append(out, m)
			}
		}
		return out
	}
	if len(remote) == 0 || ref <= 0 || s.o.Aligner == nil {
		return clamp(remote)
	}
	if diff := ref - played; diff < 1500*time.Millisecond && diff > -1500*time.Millisecond {
		return clamp(remote)
	}
	timeout := s.o.AlignTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req := core.AlignRequest{Key: key, FromDuration: ref, ToDuration: played}
	shifted := make([]Marker, 0, len(remote))
	for _, m := range remote {
		start, ok := s.o.Aligner.AlignTime(ctx, req, time.Duration(m.StartMS)*time.Millisecond)
		if !ok {
			return clamp(remote)
		}
		end := played // a marker running to the reference tail runs to ours
		if m.EndMS < ref.Milliseconds()-500 {
			mapped, ok := s.o.Aligner.AlignTime(ctx, req, time.Duration(m.EndMS)*time.Millisecond)
			if !ok {
				return clamp(remote)
			}
			end = mapped
		}
		nm := Marker{Type: m.Type, StartMS: start.Milliseconds(), EndMS: end.Milliseconds(),
			Final: m.Type == "credits" && end >= played-1500*time.Millisecond, Source: m.Source + "+aligned"}
		if valid(nm, played) {
			shifted = append(shifted, nm)
		}
	}
	if len(shifted) == 0 {
		return clamp(remote)
	}
	return shifted
}
