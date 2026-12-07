package collections

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// LookAhead is a server-wide collection that lists upcoming releases.
type LookAhead struct {
	Name    string
	Members []core.RatingKey
}

func init() {
	store.Register("collections", 18, `CREATE INDEX collections_calendar_shared_members
		ON collections_members(spec_id,key) WHERE shared=1`)
}

// LookAheads reads shared movie releases in the requested window and the
// first tasteLimit shared movie keys per collection. The latter retain the
// same taste sample when a collection also contains titles outside the window.
func (s *Service) LookAheads(ctx context.Context, from, until time.Time, tasteLimit int) ([]LookAhead, error) {
	source, ok := s.cat.(interface {
		CalendarCollectionMovies(context.Context, int64, time.Time, time.Time, int) ([]core.RatingKey, error)
	})
	if !ok {
		return nil, core.ErrNotAvailable
	}
	rows, err := s.loadRows(ctx)
	if err != nil {
		return nil, err
	}
	var out []LookAhead
	for _, r := range rows {
		if !r.spec.BrowseInApps || r.owner != 0 || (r.spec.ReleaseMode != "upcoming" && r.spec.ReleaseMode != "mixed") {
			continue
		}
		members, err := source.CalendarCollectionMovies(ctx, r.id, from, until, tasteLimit)
		if err != nil {
			return nil, err
		}
		out = append(out, LookAhead{Name: r.spec.Name, Members: members})
	}
	return out, nil
}
