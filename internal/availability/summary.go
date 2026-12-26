package availability

import (
	"context"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Summary is the quiet status line for "When they can play": how many
// in-window movies are ready, how many are still waiting, and when Ether
// last read a release feed.
type Summary struct {
	Ready       int   `json:"ready"`
	Waiting     int   `json:"waiting"`
	LastChecked int64 `json:"lastChecked,omitempty"`
}

func (s *Service) Summary(ctx context.Context) (Summary, error) {
	ctx = WithDiscoveryMemo(ctx)
	input := s.snapshotFor(ctx)
	movies, _, err := s.recent(ctx, hiddenMovies, input)
	if err != nil {
		return Summary{}, err
	}
	visible := map[core.RatingKey]bool{}
	for _, t := range s.FilterDiscovery(ctx, movies) {
		visible[t.Key] = true
	}
	var out Summary
	for _, t := range movies {
		if !evidenceWindow(t, input.now, input.availability) || !t.IsReleased(input.now) {
			continue
		}
		if visible[t.Key] {
			out.Ready++
		} else {
			out.Waiting++
		}
	}
	if input.availability.Monitor {
		var feeds []core.ReleaseFeed
		for _, source := range input.sources.all {
			if source.Supported && selected(input.availability.IndexerIDs, source.ID) {
				feeds = append(feeds, source)
			}
		}
		rows, err := s.consoleFeedRows(ctx, feeds)
		if err != nil {
			return Summary{}, err
		}
		for _, row := range rows {
			out.LastChecked = max(out.LastChecked, row.checked)
		}
	}
	return out, nil
}

type consoleFeedRow struct {
	checked, synced, oldest, started int64
	gap, discovered                  int
	message                          string
}

func (s *Service) consoleFeedRows(ctx context.Context, feeds []core.ReleaseFeed) (map[[2]string]consoleFeedRow, error) {
	out := make(map[[2]string]consoleFeedRow, len(feeds))
	if len(feeds) == 0 {
		return out, nil
	}
	keys := make([][2]string, len(feeds))
	for i, feed := range feeds {
		keys[i] = [2]string{feed.ID, feed.Generation}
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	wanted := `SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]') FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		wanted = `SELECT value->>0,value->>1 FROM json_array_elements(CAST(? AS JSON))`
	}
	rows, err := s.db.QueryContext(ctx, `WITH wanted(source_id,generation) AS (`+wanted+`)
		SELECT f.source_id,f.generation,f.checked_at,f.synced_at,f.gap,f.message,f.discovered,f.catchup_oldest,f.catchup_started
		FROM wanted w JOIN availability_feeds f ON f.source_id=w.source_id AND f.generation=w.generation`, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key [2]string
		var row consoleFeedRow
		if err := rows.Scan(&key[0], &key[1], &row.checked, &row.synced, &row.gap, &row.message, &row.discovered, &row.oldest, &row.started); err != nil {
			return nil, err
		}
		out[key] = row
	}
	return out, rows.Err()
}

func ratingKeyJSONSet(d store.Dialect) string {
	if d == store.Postgres {
		return `SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))`
	}
	return `SELECT CAST(value AS INTEGER) FROM json_each(?)`
}
