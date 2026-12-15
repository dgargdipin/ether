package availability

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Summary is the quiet status line for "When they can play": how many
// in-window movies are ready, how many are still waiting, and when Ether
// last looked.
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
	var movieKeys []core.RatingKey
	var out Summary
	for _, t := range movies {
		if !evidenceWindow(t, input.now, input.availability) || !t.IsReleased(input.now) {
			continue
		}
		movieKeys = append(movieKeys, t.Key)
		if visible[t.Key] {
			out.Ready++
		} else {
			out.Waiting++
		}
	}
	for chunk := range store.Chunks(movieKeys, 500) {
		args := make([]any, 0, len(chunk)+2)
		args = append(args, input.gatePolicy, hiddenMovies)
		for _, key := range chunk {
			args = append(args, key)
		}
		var checked int64
		err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(checked_at),0)
 FROM availability_title_checks WHERE gate_policy=? AND kind=? AND rating_key IN (`+store.Placeholders(len(chunk))+`)`, args...).Scan(&checked)
		if err != nil {
			return Summary{}, err
		}
		out.LastChecked = max(out.LastChecked, checked)
	}
	if input.availability.Monitor {
		for _, source := range input.sources.all {
			if !source.Supported || !selected(input.availability.IndexerIDs, source.ID) {
				continue
			}
			state, err := s.feedState(ctx, source)
			if err != nil {
				return Summary{}, err
			}
			out.LastChecked = max(out.LastChecked, state.checked)
		}
	}
	return out, nil
}
