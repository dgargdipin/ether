package localmedia

import "context"

// Work belongs to committed file matches. A removed or unresolved file
// cannot generate a request, and matches from before the migration get a
// chance to fill any missing catalogue records on their next online scan.
const catalogueWorkSchema = `
ALTER TABLE local_files ADD COLUMN catalogue_pending INTEGER NOT NULL DEFAULT 1;
CREATE INDEX local_files_catalogue_pending ON local_files(root_id, tmdb, match_kind, season)
WHERE catalogue_pending=1 AND match_state='matched' AND tmdb>0
	AND match_kind IN ('movie','episode') AND missing_since=0 AND unreadable=0;
`

const pendingCatalogueMatch = `catalogue_pending=1 AND match_state='matched' AND tmdb>0
	AND match_kind IN ('movie','episode') AND missing_since=0 AND unreadable=0`

func (r *Runner) materializePending(ctx context.Context, rootID int64) error {
	if r.opts.Materialize == nil && r.opts.MaterializeCommitted == nil {
		return nil
	}
	const batch = 256
	var after MatchedTitle
	for ctx.Err() == nil {
		rows, err := r.svc.db.QueryContext(ctx, `SELECT DISTINCT tmdb, match_kind, season FROM local_files
			WHERE root_id=? AND `+pendingCatalogueMatch+` AND (tmdb, match_kind, season) > (?,?,?)
			ORDER BY tmdb, match_kind, season LIMIT ?`, rootID, after.TMDB, after.Kind, after.Season, batch)
		if err != nil {
			return err
		}
		titles := make([]MatchedTitle, 0, batch)
		for rows.Next() {
			var t MatchedTitle
			if err := rows.Scan(&t.TMDB, &t.Kind, &t.Season); err != nil {
				_ = rows.Close()
				return err
			}
			titles = append(titles, t)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(titles) == 0 {
			return nil
		}
		if err := r.materializeCatalogueBatch(ctx, rootID, titles); err != nil {
			return err
		}
		after = titles[len(titles)-1]
		if len(titles) < batch {
			return nil
		}
	}
	return ctx.Err()
}

// The stored season is the work cursor. Include every season represented
// by the committed coordinates before acknowledging that cursor.
func (r *Runner) materializeCatalogueBatch(ctx context.Context, rootID int64, titles []MatchedTitle) error {
	required := make(map[MatchedTitle][]MatchedTitle, len(titles))
	work := make([]MatchedTitle, 0, len(titles))
	seen := make(map[MatchedTitle]bool, len(titles))
	for _, title := range titles {
		seasons := []MatchedTitle{title}
		if title.Kind == "episode" {
			rows, err := r.svc.db.QueryContext(ctx, `SELECT DISTINCT e.season
                FROM local_files f JOIN local_file_episodes e ON e.file_id=f.id
                WHERE f.root_id=? AND `+pendingCatalogueMatch+`
                AND f.tmdb=? AND f.match_kind=? AND f.season=? AND e.season<>?`,
				rootID, title.TMDB, title.Kind, title.Season, title.Season)
			if err != nil {
				return err
			}
			for rows.Next() {
				extra := title
				if err := rows.Scan(&extra.Season); err != nil {
					_ = rows.Close()
					return err
				}
				seasons = append(seasons, extra)
			}
			_ = rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		required[title] = seasons
		for _, season := range seasons {
			if !seen[season] {
				work = append(work, season)
				seen[season] = true
			}
		}
	}
	if r.opts.Materialize != nil {
		r.opts.Materialize(ctx, work)
	}
	if r.opts.MaterializeCommitted == nil {
		return nil
	}
	stored := make(map[MatchedTitle]bool, len(work))
	for _, title := range r.opts.MaterializeCommitted(ctx, work) {
		stored[title] = true
	}
	var acknowledge []MatchedTitle
	for _, title := range titles {
		complete := true
		for _, season := range required[title] {
			complete = complete && stored[season]
		}
		if complete {
			acknowledge = append(acknowledge, title)
		}
	}
	return r.svc.acknowledgeCatalogue(ctx, rootID, acknowledge)
}

func (s *Service) acknowledgeCatalogue(ctx context.Context, rootID int64, titles []MatchedTitle) error {
	if len(titles) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, t := range titles {
		if _, err := tx.ExecContext(ctx, `UPDATE local_files SET catalogue_pending=0
			WHERE root_id=? AND `+pendingCatalogueMatch+` AND tmdb=? AND match_kind=? AND season=?`,
			rootID, t.TMDB, t.Kind, t.Season); err != nil {
			return err
		}
	}
	return tx.Commit()
}
