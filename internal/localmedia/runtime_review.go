package localmedia

import (
	"context"
	"math"
	"time"
)

// Allow alternate cuts and runtime rounding. Only strong evidence of a
// partial file goes to review, where the owner can confirm the match.
func muchShorterThanTitle(actual, expected time.Duration) bool {
	return actual < expected/4 && expected-actual >= 2*time.Minute
}

// reviewStoredMatches also checks automatic matches saved by earlier
// versions. A full scan walks only unchecked rows, in bounded batches,
// using the stored probe and identity without searching for a new match.
func (r *Runner) reviewStoredMatches(ctx context.Context, root Root) error {
	var after int64
	for {
		files, err := r.svc.filesForRuntimeReview(ctx, root.ID, after+1, math.MaxInt64)
		if err != nil || len(files) == 0 {
			return err
		}
		for _, f := range files {
			after = f.ID
			if _, err := r.reviewStoredMatch(ctx, root, f); err != nil {
				return err
			}
		}
	}
}

func (r *Runner) reviewStoredMatch(ctx context.Context, root Root, f File) (bool, error) {
	probe, ok := ParseProbe(f.Probe)
	if !ok || f.Confidence < MatchThreshold {
		return false, nil
	}
	p := Proposal{Kind: f.MatchKind, Source: f.MatchSource, Confidence: f.Confidence, Season: f.Season,
		Candidates: []Candidate{{TMDB: f.TMDB}}}
	if f.MatchKind == "episode" {
		episodes, err := r.svc.fileEpisodes(ctx, f.ID)
		if err != nil {
			return false, err
		}
		for _, ep := range episodes {
			if ep.Season == f.Season && ep.Episode > 0 {
				p.Episodes = append(p.Episodes, ep.Episode)
			}
		}
	}
	r.reviewProbeRuntime(ctx, f.ID, probe, &p)
	if !p.runtimeReviewed {
		return false, nil
	}
	err := r.svc.storeRuntimeReview(ctx, root, f, p.NeedsLook)
	return err == nil && p.NeedsLook, err
}

func (s *Service) filesForRuntimeReview(ctx context.Context, rootID, first, last int64) ([]File, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+fileCols+` FROM local_files f
		WHERE f.root_id=? AND f.id BETWEEN ? AND ? AND f.runtime_reviewed=0
		AND f.match_state='matched' AND f.manual=0 AND f.match_source NOT IN ('arr','owner','manual')
		AND f.missing_since=0 AND f.unreadable=0 AND f.kind=? AND f.tmdb>0
		AND f.match_kind IN ('movie','episode') AND substr(f.probe,1,7)='{"v":1,'
		AND NOT EXISTS (SELECT 1 FROM local_file_parts p WHERE p.file_id=f.id AND p.ord>0)
		ORDER BY f.id LIMIT ?`, rootID, first, last, int(KindVideo), probeBatch)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var files []File
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, rows.Err()
}

// Keep the stored candidates and sidecars available for the owner's review.
func (s *Service) storeRuntimeReview(ctx context.Context, root Root, f File, needsLook bool) error {
	// The scan may have changed this match while we looked up its runtime.
	const sameMatch = ` WHERE id=? AND match_state='matched' AND manual=0 AND match_source=?
		AND title_key=? AND season=? AND probe=? AND missing_since=0 AND unreadable=0`
	args := []any{f.ID, f.MatchSource, int64(f.TitleKey), f.Season, f.Probe}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.fenceScan(ctx, tx, root.ID); err != nil {
		return err
	}
	if !needsLook {
		if _, err := tx.ExecContext(ctx, `UPDATE local_files SET runtime_reviewed=1`+sameMatch, args...); err != nil {
			return err
		}
		return tx.Commit()
	}
	result, err := tx.ExecContext(ctx, `UPDATE local_files SET match_state='needs_look', title_key=0,
		tmdb=0, imdb='', tvdb=0, anidb=0, season=-1, runtime_reviewed=1, updated_at=?`+
		sameMatch, append([]any{s.now().Unix()}, args...)...)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM local_file_episodes WHERE file_id=?`, f.ID); err != nil {
		return err
	}
	if err := s.dropMembershipIfLastTx(ctx, tx, root.LibraryID, f.TitleKey, f.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notifyMembershipChanged(root.LibraryID)
	return nil
}
