package availability

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// TitleEvidence is why a title is shown or hidden. Codes are for the owner
// console; they are not sentences.
type TitleEvidence struct {
	Code      string `json:"code"`
	CheckedAt int64  `json:"checkedAt,omitempty"`
	NextCheck int64  `json:"nextCheck,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

func (s *Service) Explain(ctx context.Context, key core.RatingKey) (TitleEvidence, error) {
	t, err := s.d.Catalog.CachedTitle(ctx, key)
	if err != nil || t == nil {
		return TitleEvidence{Code: "unknown"}, err
	}
	ctx = WithDiscoveryMemo(ctx)
	input := s.snapshotFor(ctx)
	if input.usesReleaseDate(t.Type) && t.IsReleased(input.now) && input.evidenceEligible(*t) {
		return TitleEvidence{Code: "release_date"}, nil
	}
	if !input.needsEvidence(*t) {
		return TitleEvidence{Code: "outside"}, nil
	}
	visible := len(s.FilterDiscovery(ctx, []core.Title{*t})) == 1
	check, err := s.readTitleCheck(ctx, key, input.gatePolicy)
	if err != nil {
		return TitleEvidence{}, err
	}
	out := TitleEvidence{Reason: check.reason}
	if !check.checked.IsZero() {
		out.CheckedAt = check.checked.Unix()
	}
	if visible {
		if s.isGateOpenFor(ctx, input.gatePolicy, key, true) || s.hasPlayableObservation(ctx, key) {
			out.Code = "playable"
			return out, nil
		}
		if s.isGateOpen(ctx, input.gatePolicy, key) {
			return TitleEvidence{Code: "search"}, nil
		}
		if check.state == "found" {
			out.Code = "playable"
			return out, nil
		}
		out.Code = "digital"
		return out, nil
	}
	if check.state == "quality" {
		out.Code = "quality"
		return out, nil
	}
	if input.availability.ModeFor(hiddenMovies) == config.ModeDigital && s.theatricalOnlyMovies(ctx, []core.RatingKey{key})[key] {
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
	var keys []core.RatingKey
	for _, title := range titles {
		if needsDigitalReleaseNotice(title, cfg, now) {
			keys = append(keys, title.Key)
			out[title.Key] = true
		}
	}
	if len(keys) == 0 {
		return out, nil
	}
	if s.hasGateTable {
		for key := range s.visibleGateKeys(ctx, s.currentGatePolicy(), keys) {
			delete(out, key)
		}
	}
	if len(out) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(out))
	for key := range out {
		args = append(args, int64(key))
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT rating_key FROM availability_releases WHERE rating_key IN (`+store.Placeholders(len(args))+`) AND state='verified'`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		delete(out, key)
	}
	return out, rows.Err()
}

func needsDigitalReleaseNotice(t core.Title, cfg config.Availability, now time.Time) bool {
	if t.Type != core.TypeMovie || t.Key.IsPluginKey() || t.Released.IsZero() {
		return false
	}
	futureHomeDate := t.HomeReleaseChecked && t.HomeReleased.After(now)
	recentDigital := cfg.ModeFor(hiddenMovies) == config.ModeDigital && evidenceWindow(t, now, cfg) &&
		now.Sub(t.Released) < time.Duration(cfg.EffectiveMovieEvidenceDays())*24*time.Hour
	return futureHomeDate || recentDigital
}
