package availability

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// EvidenceWindow is a proof window, not a delay: an eligible release unlocks a
// title immediately. Older catalogue entries do not need a scan.
func EvidenceWindow(t core.Title, now time.Time) bool {
	return evidenceWindow(t, now, config.Availability{})
}

func evidenceWindow(t core.Title, now time.Time, cfg config.Availability) bool {
	if t.ManualType != "" || t.Released.IsZero() || t.Key.Kind() == core.KindLocal {
		return false
	}
	age := now.Sub(t.Released)
	switch t.Type {
	case core.TypeMovie:
		switch cfg.ModeFor(hiddenMovies) {
		case config.ModeImmediate:
			return false
		case config.ModeDigital:
			adm := catalog.HomeReleaseAdmission(t.HomeReleased, cfg.HomeReleaseOffsetDays)
			return adm.IsZero() || now.Sub(adm) < time.Duration(cfg.EffectiveMovieEvidenceDays())*24*time.Hour
		default:
			return !cfg.DisableMovieEvidenceGate && !catalog.HomeReleaseAgeAdmitted(&t, now) &&
				age < time.Duration(cfg.EffectiveMovieEvidenceDays())*24*time.Hour
		}
	case core.TypeEpisode:
		return cfg.ModeFor(hiddenShows) == config.ModePlayable && t.Released.After(initialEpisodeGateCutoff(now))
	case core.TypeShow:
		if cfg.ModeFor(hiddenShows) != config.ModePlayable {
			return false
		}
		return age < showEvidence
	}
	return false
}

// showEvidence is how long a newly premiered series container needs a
// playable child. Episodes have their own persistent cutoff.
const showEvidence = 24 * time.Hour

func initialEpisodeGateCutoff(now time.Time) time.Time {
	// Include yesterday's date-only metadata on the first run. A midnight
	// UTC timestamp can be more than a day old by the local air time.
	return now.UTC().Truncate(24 * time.Hour).Add(-24*time.Hour - time.Second)
}

func (input discoverySnapshot) needsEvidence(t core.Title) bool {
	if t.Type == core.TypeShow && input.usesReleaseDate(core.TypeEpisode) {
		return t.Key.Kind() == core.KindShow && t.ManualType == ""
	}
	return !input.usesReleaseDate(t.Type) && input.evidenceEligible(t)
}

func (input discoverySnapshot) evidenceEligible(t core.Title) bool {
	if t.Type == core.TypeEpisode && !input.episodeGateCutoff.IsZero() {
		return input.availability.ModeFor(hiddenShows) == config.ModePlayable &&
			t.ManualType == "" && t.Key.Kind() != core.KindLocal && t.Released.After(input.episodeGateCutoff)
	}
	return evidenceWindow(t, input.now, input.availability)
}

// EpisodesSettledBefore is the release time at or before which
// FilterDiscovery keeps an episode without looking for evidence, at the
// clock the request's later FilterDiscovery calls use.
func (s *Service) EpisodesSettledBefore(ctx context.Context) time.Time {
	snap := s.snapshotFor(ctx)
	if snap.usesReleaseDate(core.TypeEpisode) || snap.availability.ModeFor(hiddenShows) != config.ModePlayable {
		return snap.now
	}
	return snap.episodeGateCutoff
}

// filterReleaseDiscovery checks sticky availability_gate state (plus digital
// dates when configured) for in-window movies and episodes, matching any
// newly arrived retained feed items on ungated titles without rescanning
// already-opened titles.
func (s *Service) filterReleaseDiscovery(ctx context.Context, items []core.Title, input discoverySnapshot, publishedEvidence map[core.RatingKey]core.PublishedDiscoveryEvidence) []core.Title {
	titles := map[core.RatingKey]*core.Title{}
	var keys []core.RatingKey
	for i := range items {
		t := &items[i]
		if !input.upcomingMovie(*t) && input.needsEvidence(*t) && titles[t.Key] == nil {
			keys = append(keys, t.Key)
			titles[t.Key] = t
		}
	}
	if len(keys) == 0 {
		return items
	}
	if !s.hasGateTable {
		return s.filterLegacyReleaseEvidence(ctx, items, titles, keys, input)
	}

	if publishedEvidence != nil {
		out := make([]core.Title, 0, len(items))
		for _, t := range items {
			if titles[t.Key] == nil || (!t.IsFutureRelease(input.now) && input.admitsPublishedRelease(*titles[t.Key], publishedEvidence[t.Key])) {
				out = append(out, t)
			}
		}
		return out
	}

	calendar := frontend.CalendarArtwork(ctx)
	// Calendar cards consume the published gate and its existing seed fallback.
	// The calendar request does not start a seed or rejudge retained releases.
	seeding := calendar || s.requestGateSeed(input)
	movieMode := input.availability.ModeFor(hiddenMovies)
	acceptable := map[core.RatingKey]bool{}
	var digitalMovies []core.RatingKey
	var playableKeys []core.RatingKey
	for _, k := range keys {
		t := titles[k]
		if t.Type == core.TypeMovie && movieMode == config.ModeDigital {
			digitalMovies = append(digitalMovies, k)
			continue
		}
		playableKeys = append(playableKeys, k)
	}

	s.acceptDigitalMovies(ctx, digitalMovies, titles, input, acceptable)

	if len(playableKeys) > 0 {
		published := calendar || core.PublishedAvailability(ctx)
		var open, rejected map[core.RatingKey]bool
		if published {
			open = s.visibleGateKeys(ctx, input.gatePolicy, playableKeys)
		} else {
			open, rejected = s.discoveryGateKeys(ctx, input, playableKeys, titles)
		}
		for k := range open {
			acceptable[k] = true
		}
		if input.availability.DigitalDateEvidence {
			var moviePlayable []core.RatingKey
			for _, k := range playableKeys {
				if !acceptable[k] && titles[k].Type == core.TypeMovie {
					moviePlayable = append(moviePlayable, k)
				}
			}
			if len(moviePlayable) > 0 {
				s.acceptDigitalReleases(ctx, moviePlayable, input.now, input.availability.HomeReleaseOffsetDays, acceptable)
			}
		}
		ungated := map[core.RatingKey]*core.Title{}
		for _, k := range playableKeys {
			if !acceptable[k] {
				ungated[k] = titles[k]
			}
		}
		if published {
			if seeding {
				s.provisionalGateKeys(ctx, ungated, input, acceptable)
			}
		} else if len(ungated) > 0 {
			feeds := input.sources.byID
			_ = s.reopenRetainedGates(ctx, ungated, feeds, input, acceptable)
			for k := range ungated {
				if acceptable[k] {
					delete(ungated, k)
				}
			}
			s.matchRetainedAndOpenGate(ctx, ungated, feeds, input, acceptable)
			if seeding {
				for k := range rejected {
					delete(ungated, k)
				}
				s.provisionalGateKeys(ctx, ungated, input, acceptable)
			}
		}
	}

	out := make([]core.Title, 0, len(items))
	for _, t := range items {
		if titles[t.Key] == nil || (!t.IsFutureRelease(input.now) && acceptable[t.Key]) {
			out = append(out, t)
		}
	}
	return out
}

func (input discoverySnapshot) admitsPublishedRelease(t core.Title, evidence core.PublishedDiscoveryEvidence) bool {
	digital := t.Type == core.TypeMovie && input.availability.ModeFor(hiddenMovies) == config.ModeDigital
	if !digital && evidence.Admitted {
		return true
	}
	home := evidence.HomeReleased
	if digital {
		// The catalogue's own rule, as in acceptDigitalMovies.
		if evidence.HomeObserved {
			return true
		}
		if !evidence.HomeChecked {
			home = time.Time{}
			if t.HomeReleaseChecked {
				home = t.HomeReleased
			}
		}
		return catalog.MovieHomeReleaseAdmitted(&t, home, input.now, input.availability.HomeReleaseOffsetDays)
	}
	return t.Type == core.TypeMovie && input.availability.DigitalDateEvidence && !home.IsZero() &&
		!catalog.HomeReleaseAdmission(home, input.availability.HomeReleaseOffsetDays).After(input.now)
}

// filterLegacyReleaseEvidence supports read-only databases opened before the
// availability_gate migration without issuing writes.
func (s *Service) filterLegacyReleaseEvidence(ctx context.Context, items []core.Title, titles map[core.RatingKey]*core.Title, keys []core.RatingKey, input discoverySnapshot) []core.Title {
	feeds := input.sources.byID
	acceptable := map[core.RatingKey]bool{}
	digital := input.availability.ModeFor(hiddenMovies) == config.ModeDigital
	if digital {
		var movies []core.RatingKey
		for _, key := range keys {
			if titles[key].Type == core.TypeMovie {
				movies = append(movies, key)
			}
		}
		s.acceptDigitalMovies(ctx, movies, titles, input, acceptable)
	} else if input.availability.DigitalDateEvidence {
		s.acceptDigitalReleases(ctx, keys, input.now, input.availability.HomeReleaseOffsetDays, acceptable)
	}
	var pairs []feedPair
	for start := 0; start < len(keys); start += 500 {
		batch := keys[start:min(start+500, len(keys))]
		marks := make([]string, len(batch))
		args := make([]any, 0, len(batch)+1)
		for i, k := range batch {
			marks[i] = "?"
			args = append(args, k)
		}
		args = append(args, input.retentionCutoff().Unix())
		rows, err := s.db.QueryContext(ctx, `SELECT rating_key,source_id,generation,payload FROM availability_releases WHERE rating_key IN (`+strings.Join(marks, ",")+`) AND last_seen>=? AND state='verified'`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var key core.RatingKey
			var src, gen, payload string
			if rows.Scan(&key, &src, &gen, &payload) != nil || acceptable[key] {
				continue
			}
			f, ok := feeds[src]
			if src != "probe" && (!ok || f.Generation != gen) {
				continue
			}
			r, err := s.decode(payload)
			if err != nil {
				continue
			}
			if r.Protocol == "" {
				r.Protocol = f.Protocol
			}
			if !input.usable(r.Protocol) {
				continue
			}
			r.Info = releaseparse.Parse(r.Name)
			pairs = append(pairs, feedPair{t: titles[key], r: r})
		}
		rows.Close()
	}
	for i, ok := range s.judge(ctx, pairs, true) {
		if ok {
			acceptable[pairs[i].t.Key] = true
		}
	}
	out := make([]core.Title, 0, len(items))
	for _, t := range items {
		if titles[t.Key] == nil || (!t.IsFutureRelease(input.now) && acceptable[t.Key]) {
			out = append(out, t)
		}
	}
	return out
}

// HiddenMovies reports currently gated recent movies for the owner console.
// Viewer browse/rows/search evaluate availability_gate directly in SQL.
func (s *Service) HiddenMovies(ctx context.Context) []core.RatingKey {
	input := s.snapshotFor(ctx)
	if input.usesReleaseDate(core.TypeMovie) || input.availability.DisableMovieEvidenceGate || input.availability.ModeFor(hiddenMovies) == config.ModeImmediate {
		return nil
	}
	return s.hidden(ctx, hiddenMovies, input)
}

// DigitalDiscovery reports the discovery policy for the current request.
func (s *Service) DigitalDiscovery(ctx context.Context) (bool, bool) {
	a := s.snapshotFor(ctx).availability
	return a.ModeFor(hiddenMovies) == config.ModeDigital, a.DigitalDateEvidence
}

// HiddenShows reports currently gated first-day series.
func (s *Service) HiddenShows(ctx context.Context) []core.RatingKey {
	return s.hidden(ctx, hiddenShows, s.snapshotFor(ctx))
}

// HiddenEpisodes reports currently gated first-day episodes.
func (s *Service) HiddenEpisodes(ctx context.Context) []core.RatingKey {
	return s.hidden(ctx, hiddenEpisodes, s.snapshotFor(ctx))
}

const (
	hiddenMovies   = "movie"
	hiddenShows    = "show"
	hiddenEpisodes = "episode"
)

func (s *Service) recent(ctx context.Context, kind string, input discoverySnapshot) ([]core.Title, bool, error) {
	switch kind {
	case hiddenMovies:
		if input.availability.ModeFor(hiddenMovies) == config.ModeDigital {
			if c, ok := s.d.Catalog.(interface {
				DigitalEvidenceMovies(context.Context, time.Time) ([]core.Title, error)
			}); ok {
				since := input.now.Add(-time.Duration(input.availability.EffectiveMovieEvidenceDays()) * 24 * time.Hour)
				since = since.Add(-time.Duration(input.availability.HomeReleaseOffsetDays) * 24 * time.Hour)
				ts, err := c.DigitalEvidenceMovies(ctx, since)
				return ts, true, err
			}
		}
		c, ok := s.d.Catalog.(interface {
			RecentMovies(context.Context, time.Time) ([]core.Title, error)
		})
		if !ok {
			return nil, false, nil
		}
		ts, err := c.RecentMovies(ctx, input.now.Add(-time.Duration(input.availability.EffectiveMovieEvidenceDays())*24*time.Hour))
		return ts, true, err
	case hiddenEpisodes:
		c, ok := s.d.Catalog.(interface {
			RecentEvidenceEpisodes(context.Context, time.Time) ([]core.Title, error)
		})
		if !ok {
			return nil, false, nil
		}
		ts, err := c.RecentEvidenceEpisodes(ctx, input.episodeGateCutoff)
		return ts, true, err
	default:
		c, ok := s.d.Catalog.(interface {
			RecentShows(context.Context, time.Time) ([]core.Title, error)
		})
		if !ok {
			return nil, false, nil
		}
		ts, err := c.RecentShows(ctx, input.now.Add(-24*time.Hour))
		return ts, true, err
	}
}

func hiddenKey(kind string, input discoverySnapshot) string {
	return fmt.Sprintf("%s:%s:%+v:%t:%t", kind, input.gatePolicy, input.availability, input.usesReleaseDate(core.MediaType(kind)), input.showUpcomingMovies)
}

func (s *Service) hidden(ctx context.Context, kind string, input discoverySnapshot) []core.RatingKey {
	if input.usesReleaseDate(core.MediaType(kind)) {
		return nil
	}
	items, ok, err := s.recent(ctx, kind, input)
	if err != nil || !ok || len(items) == 0 {
		return nil
	}
	visible := map[core.RatingKey]bool{}
	for _, t := range s.filterDiscovery(ctx, items, input) {
		visible[t.Key] = true
	}
	seen := map[core.RatingKey]bool{}
	var out []core.RatingKey
	for _, t := range items {
		if !visible[t.Key] && !input.upcomingMovie(t) && input.needsEvidence(t) && !seen[t.Key] {
			seen[t.Key] = true
			out = append(out, t.Key)
		}
	}
	return out
}
