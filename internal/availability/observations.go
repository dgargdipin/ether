package availability

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

// RecordSearch retains descriptors for local reuse. An explicit search or a
// cached answer to it can open the gate for a released title if a source
// passes the owner's quality policy. Search evidence does not verify health.
func (s *Service) RecordSearch(ctx context.Context, t *core.Title, rs []core.Release) error {
	purpose := core.IndexerPurpose(ctx)
	interactive := !core.UnattendedIndexerSearch(ctx) && (core.ExplicitPlay(ctx) ||
		purpose == core.IndexerPurposePlayback || purpose == core.IndexerPurposeConsole || purpose == core.IndexerPurposeDetail)
	return s.recordSearch(ctx, t, rs, interactive)
}

func (s *Service) recordSearch(ctx context.Context, t *core.Title, rs []core.Release, interactive bool) error {
	if t == nil || len(rs) == 0 {
		return nil
	}
	input := s.discoverySnapshot()
	if !input.evidenceEligible(*t) || !t.IsReleased(input.now) {
		return nil
	}
	publication := releasepolicy.MoviePublicationFor(t, input.now)
	// This mark stays, so it waits until the film's dates are known.
	if t.Type == core.TypeMovie && t.Key.Kind() == core.KindMovie && !t.Adult && !publication.DatesUnknown {
		for _, r := range rs {
			info := r.Info
			if info.Title == "" || info.Source == core.SourceUnknown {
				info = releaseparse.Parse(r.Name)
			}
			r.Info = info
			if !releasepolicy.IsHomeVideoSource(info.Source) || publication.Reject(r) != "" || len(info.Seasons) > 0 || len(info.Episodes) > 0 ||
				!releaseparse.YearMatches(info.Year, t.Year) ||
				!(releaseparse.TitleMatchesAny(info, t.Title, t.AlternativeTitles) ||
					releaseparse.TitleMatches(info, t.OriginalTitle) || releaseparse.TitleMatches(info, t.EnglishTitle)) {
				continue
			}
			added, err := insertHomeReleaseSources(ctx, s.db, []core.RatingKey{t.Key})
			if err != nil {
				return err
			}
			if added > 0 {
				s.gateChanged()
			}
			break
		}
	}
	kind := hiddenShows
	if t.Type == core.TypeMovie {
		kind = hiddenMovies
	}
	// Keep the premiere window on the same stronger evidence as the show
	// gate. A search listing alone should not launch a brand-new series.
	premiereWaiting := t.Type == core.TypeEpisode && t.Season == 1 && t.Episode == 1 && input.now.Sub(t.Released) < showEvidence
	canOpen := interactive && s.hasGateTable && !t.Adult &&
		(t.Key.Kind() == core.KindMovie || t.Key.Kind() == core.KindEpisode) && input.needsEvidence(*t) &&
		input.availability.ModeFor(kind) == config.ModePlayable &&
		!s.isGateOpen(ctx, input.gatePolicy, t.Key)
	cacheOnlyDetail := interactive && core.IndexerPurpose(ctx) == core.IndexerPurposeDetail && core.CachedIndexerSearch(ctx)
	if cacheOnlyDetail && !canOpen {
		return nil
	}
	type observation struct {
		release core.Release
		source  core.ReleaseFeed
	}
	var observations []observation
	var candidates []core.Release
	var candidateRows []int
	for _, r := range rs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if r.ID == "" {
			continue
		}
		f := input.sources.origin(r)
		if f.ID == "" {
			if r.Indexer == "" || !input.sources.canUseProbeOrigin(r) {
				continue
			}
			f = core.ReleaseFeed{ID: "probe", Name: r.Indexer, Generation: "probe", Protocol: r.Protocol, Supported: true}
		}
		observations = append(observations, observation{r, f})
		r.Protocol = cmp.Or(r.Protocol, f.Protocol)
		if canOpen && publication.Reject(r) == "" && s.searchReleaseReachable(input, r, premiereWaiting) {
			if r.Info.Title == "" && r.Name != "" {
				r.Info = releaseparse.Parse(r.Name)
			}
			candidates = append(candidates, r)
			candidateRows = append(candidateRows, len(observations)-1)
		}
	}
	recorded := false
	defer func() {
		if recorded {
			select {
			case s.wake <- struct{}{}:
			default:
			}
		}
	}()
	if len(candidates) > 0 {
		if i := s.firstSearchEvidence(core.WithLocalResponse(ctx), t, candidates); i >= 0 && s.currentGatePolicy() == input.gatePolicy {
			row := candidateRows[i]
			match := observations[row]
			// Save the winning descriptor first so a timeout retaining
			// alternatives cannot discard the positive evidence.
			if err := s.remember(ctx, match.source, *t, match.release, input.policy); err == nil {
				recorded = true
				observations = slices.Delete(observations, row, row+1)
				if err := s.openGate(ctx, input.gatePolicy, t.Key, searchEvidenceSource, input.now.Unix()); err != nil {
					s.log.Debug("availability search evidence could not be saved", "error", err)
				}
			}
		}
	}
	// Opening a detail page can reuse a positive cache hit without
	// rewriting every candidate or queuing work on a cache miss.
	if !cacheOnlyDetail {
		for _, o := range observations {
			if err := s.remember(ctx, o.source, *t, o.release, input.policy); err != nil {
				return err
			}
			recorded = true
		}
	}
	return nil
}

func (s *Service) searchReleaseReachable(input discoverySnapshot, r core.Release, premiereWaiting bool) bool {
	if !input.usable(r.Protocol) {
		return false
	}
	switch r.Protocol {
	case core.ProtocolTorrent:
		return s.d.CachedRelease != nil && s.d.CachedRelease(r)
	case "", "usenet":
		return !premiereWaiting && (r.NZBURL != "" || r.NZBRef != "")
	default:
		return !premiereWaiting && r.StreamURL != "" && !r.StreamOnDemand && len(r.DebridUncached) == 0
	}
}

func (s *Service) firstSearchEvidence(ctx context.Context, t *core.Title, releases []core.Release) int {
	if v, ok := s.d.Validator.(interface {
		SearchEvidenceCandidate(context.Context, *core.Title, []core.Release) int
	}); ok {
		return v.SearchEvidenceCandidate(ctx, t, releases)
	}
	for i, r := range releases {
		if ctx.Err() != nil {
			break
		}
		if _, reason, err := s.d.Validator.FeedCandidate(ctx, t, r); err == nil && reason == "" {
			return i
		}
	}
	return -1
}

func (s *Service) seedCached(ctx context.Context) error {
	source, ok := s.d.Feeds.(interface {
		CachedReleases(context.Context) ([]core.Release, error)
	})
	if !ok {
		return nil
	}
	rs, err := source.CachedReleases(ctx)
	if err != nil {
		return err
	}
	if len(rs) == 0 {
		return nil
	}
	for i := range rs {
		rs[i].Info = releaseparse.Parse(rs[i].Name)
	}
	feeds := snapshotSources(s.feedSources())
	bySource := map[string][]core.Release{}
	for _, r := range rs {
		if f := feeds.origin(r); f.ID != "" {
			bySource[f.ID] = append(bySource[f.ID], r)
		}
	}
	for id, batch := range bySource {
		if err := s.retainFeed(ctx, feeds.byID[id], batch); err != nil {
			return err
		}
	}
	matches, err := s.d.Catalog.ReleaseMatches(ctx, rs)
	if err != nil {
		return err
	}
	// One local catalogue match pass, no search for the old library or missing items.
	for i, r := range rs {
		for _, t := range matches[i] {
			if err := s.recordSearch(ctx, &t, []core.Release{r}, false); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// Preserve unmatched names as well: an episode may enter the local catalogue
// after its upload leaves the feed's first page. Matching later is indexed and
// local; it never fetches every episode of a show.
func (s *Service) retainFeed(ctx context.Context, f core.ReleaseFeed, rs []core.Release) error {
	defer s.clearVisibility()
	type feedRow struct {
		id, name, raw, digest string
		seen                  int64
	}
	for batch := range slices.Chunk(rs, 64) {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows := make([]feedRow, 0, len(batch))
		for _, r := range batch {
			if r.ID == "" {
				continue
			}
			if r.Info.Title == "" && r.Name != "" {
				r.Info = releaseparse.Parse(r.Name)
			}
			name := releaseparse.NormalizeTitle(r.Info.Title)
			if name == "" {
				continue
			}
			raw, err := s.encode(r)
			if err != nil {
				return err
			}
			rows = append(rows, feedRow{r.ID, name, raw, releasePolicyDigest(r), s.now().Unix()})
		}
		if len(rows) == 0 {
			continue
		}
		err := store.RunBackgroundTx(ctx, s.db, func(tx *sql.Tx) error {
			// A generation migration can run between batches.
			if err := s.guardLegacyFeedWrite(ctx, tx, f); err != nil {
				return err
			}
			for _, row := range rows {
				if _, err := tx.ExecContext(ctx, `INSERT INTO availability_feed_items(id,source_id,generation,match_title,payload,seen_at,policy_digest) VALUES(?,?,?,?,?,?,?) ON CONFLICT(id,source_id) DO UPDATE SET generation=excluded.generation,match_title=excluded.match_title,payload=CASE WHEN availability_feed_items.policy_digest=excluded.policy_digest THEN availability_feed_items.payload ELSE excluded.payload END,seen_at=excluded.seen_at,policy_digest=excluded.policy_digest`,
					row.id, f.ID, f.Generation, row.name, row.raw, row.seen, row.digest); err != nil {
					return err
				}
			}
			return nil
		})
		if errors.Is(err, errFeedGenerationMigrated) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}
