package availability

import (
	"context"
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// TitleEvidence is why a title is shown or hidden. Codes are for the owner
// console; they are not sentences.
type TitleEvidence struct {
	Code       string                 `json:"code"`
	Rejections []observationRejection `json:"rejections,omitempty"`
}

type observationRejection struct {
	Release string `json:"release"`
	Reason  string `json:"reason"`
}

func (s *Service) Explain(ctx context.Context, key core.RatingKey) (TitleEvidence, error) {
	return s.explain(ctx, key, false)
}

func (s *Service) explain(ctx context.Context, key core.RatingKey, withRejections bool) (TitleEvidence, error) {
	t, err := s.d.Catalog.CachedTitle(ctx, key)
	if err != nil || t == nil {
		return TitleEvidence{Code: "unknown"}, err
	}
	ctx = WithDiscoveryMemo(ctx)
	input := s.snapshotFor(ctx)
	out, err := s.explainTitle(ctx, t, input)
	if err == nil && withRejections {
		out.Rejections, err = s.observationRejections(ctx, t.Key, input)
	}
	return out, err
}

func (s *Service) observationRejections(ctx context.Context, key core.RatingKey, input discoverySnapshot) ([]observationRejection, error) {
	args := []any{key, input.policy}
	for _, f := range input.sources.all {
		if selected(input.availability.IndexerIDs, f.ID) {
			args = append(args, f.ID)
		}
	}
	if len(input.availability.IndexerIDs) == 0 {
		args = append(args, "probe")
	}
	if len(args) == 2 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name,reason FROM availability_releases
 WHERE rating_key=? AND policy=? AND state='policy' AND reason<>'' AND source_id IN (`+store.Placeholders(len(args)-2)+`)
 GROUP BY name,reason ORDER BY MAX(last_seen) DESC,name,reason LIMIT 12`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rejections []observationRejection
	for rows.Next() {
		var r observationRejection
		if err := rows.Scan(&r.Release, &r.Reason); err != nil {
			return nil, err
		}
		rejections = append(rejections, r)
	}
	return rejections, rows.Err()
}

func (s *Service) explainTitle(ctx context.Context, t *core.Title, input discoverySnapshot) (TitleEvidence, error) {
	key := t.Key
	if input.usesReleaseDate(t.Type) && t.IsReleased(input.now) && input.evidenceEligible(*t) {
		return TitleEvidence{Code: "release_date"}, nil
	}
	needsEvidence := input.needsEvidence(*t)
	var holdCode string
	if c, ok := s.d.Catalog.(interface {
		MovieReleaseHold(context.Context, core.Title) catalog.BrowsabilityReason
	}); ok && t.Type == core.TypeMovie {
		if !t.IsReleased(input.now) && !s.hasPlaybackPin(t.Key) {
			return TitleEvidence{Code: "outside"}, nil
		}
		holdCode = c.MovieReleaseHold(ctx, *t).Code
	}
	if holdCode == "release_gate_home" {
		if !catalog.HomeReleaseAgeAdmitted(t, input.now) && s.theatricalOnlyMovies(ctx, []core.RatingKey{key})[key] {
			return TitleEvidence{Code: "theatrical"}, nil
		}
		return TitleEvidence{Code: "home_release_wait"}, nil
	}
	ageAdmitted := input.availability.ModeFor(hiddenMovies) == config.ModeDigital && t.HomeReleased.IsZero() && catalog.HomeReleaseAgeAdmitted(t, input.now)
	if holdCode == "" && (!needsEvidence || ageAdmitted) {
		return TitleEvidence{Code: "outside"}, nil
	}
	visible := holdCode == "" && len(s.FilterDiscovery(ctx, []core.Title{*t})) == 1
	var out TitleEvidence
	if visible {
		if s.isGateOpenFor(ctx, input.gatePolicy, key, true) || s.hasPlayableObservation(ctx, key) {
			out.Code = "playable"
			return out, nil
		}
		if s.isGateOpen(ctx, input.gatePolicy, key) {
			return TitleEvidence{Code: "search"}, nil
		}
		if t.Type == core.TypeMovie && input.availability.ModeFor(hiddenMovies) == config.ModeDigital {
			observed := map[core.RatingKey]bool{}
			s.acceptObservedHomeReleases(ctx, []core.RatingKey{key}, observed)
			if observed[key] {
				return TitleEvidence{Code: "search"}, nil
			}
		}
		out.Code = "digital"
		return out, nil
	}
	if input.availability.ModeFor(hiddenMovies) == config.ModeDigital && !catalog.HomeReleaseAgeAdmitted(t, input.now) && s.theatricalOnlyMovies(ctx, []core.RatingKey{key})[key] {
		out.Code = "theatrical"
		return out, nil
	}
	out.Code = "waiting"
	return out, nil
}

func (s *Service) hasPlayableObservation(ctx context.Context, key core.RatingKey) bool {
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM availability_releases WHERE rating_key=? AND state='verified')`, int64(key)).Scan(&ok)
	return err == nil && ok
}

func (s *Service) theatricalOnlyMovies(ctx context.Context, keys []core.RatingKey) map[core.RatingKey]bool {
	h, ok := s.d.Catalog.(interface {
		TheatricalOnlyMovies(context.Context, []core.RatingKey) map[core.RatingKey]bool
	})
	if !ok {
		return nil
	}
	return h.TheatricalOnlyMovies(ctx, keys)
}

// AwaitingDigitalRelease reports that Ether has no recorded playable source
// for a movie with a future home date or in date-based discovery's proof window.
func (s *Service) AwaitingDigitalRelease(ctx context.Context, t core.Title) bool {
	if s == nil {
		return false
	}
	_, cfg := s.discoverySnap()
	if !needsDigitalReleaseNotice(t, cfg, s.now()) {
		return false
	}
	if cfg.ModeFor(hiddenMovies) == config.ModeDigital {
		observed := map[core.RatingKey]bool{}
		s.acceptObservedHomeReleases(ctx, []core.RatingKey{t.Key}, observed)
		if observed[t.Key] {
			return false
		}
	}
	if s.hasGateTable && s.visibleGateKeys(ctx, s.currentGatePolicy(), []core.RatingKey{t.Key})[t.Key] {
		return false
	}
	var verified bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM availability_releases WHERE rating_key=? AND state='verified')`, t.Key).Scan(&verified)
	return err == nil && !verified
}

// AwaitingDigitalReleases checks release notices for the eligible movies in
// a page. The result has an entry for each movie without recorded evidence.
func (s *Service) AwaitingDigitalReleases(ctx context.Context, titles []core.Title) (map[core.RatingKey]bool, error) {
	out := make(map[core.RatingKey]bool)
	if s == nil {
		return out, nil
	}
	_, cfg := s.discoverySnap()
	now := s.now()
	var keys []int64
	for _, title := range titles {
		if needsDigitalReleaseNotice(title, cfg, now) {
			keys = append(keys, int64(title.Key))
		}
	}
	if len(keys) == 0 {
		return out, nil
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	query := `WITH wanted(rating_key) AS (` + ratingKeyJSONSet(store.DialectOf(s.db)) + `)
		SELECT w.rating_key FROM wanted w
		WHERE NOT EXISTS (SELECT 1 FROM availability_releases v WHERE v.rating_key=w.rating_key AND v.state='verified')`
	args := []any{string(raw)}
	if cfg.ModeFor(hiddenMovies) == config.ModeDigital {
		query += ` AND NOT EXISTS (SELECT 1 FROM catalog_home_release_sources h WHERE h.key=w.rating_key)`
	}
	if s.hasGateTable {
		if policy := s.currentGatePolicy(); policy != "" {
			query += ` AND NOT ` + store.AvailabilityGateVisibleSQL("w.rating_key")
			args = append(args, policy)
		}
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out[key] = true
	}
	return out, rows.Err()
}

func needsDigitalReleaseNotice(t core.Title, cfg config.Availability, now time.Time) bool {
	if t.Type != core.TypeMovie || t.Key.IsPluginKey() || t.Released.IsZero() {
		return false
	}
	futureHomeDate := t.HomeReleaseChecked && t.HomeReleased.After(now)
	recentDigital := cfg.ModeFor(hiddenMovies) == config.ModeDigital && evidenceWindow(t, now, cfg) &&
		!catalog.HomeReleaseAgeAdmitted(&t, now) &&
		now.Sub(t.Released) < time.Duration(cfg.EffectiveMovieEvidenceDays())*24*time.Hour
	return futureHomeDate || recentDigital
}
