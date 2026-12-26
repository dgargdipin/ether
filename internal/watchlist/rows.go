package watchlist

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

func (s *Service) Hubs(ctx context.Context, u *core.User, limit int, language string) ([]core.Hub, error) {
	return s.ScopedHubs(ctx, u, limit, language, nil, nil)
}

// ScopedHubs builds configured Watchlist rows with membership applied before limiting.
func (s *Service) ScopedHubs(ctx context.Context, u *core.User, limit int, language string, rows []core.Row, scope func([]core.Title) []core.Title) ([]core.Hub, error) {
	cfg, err := s.settings(ctx)
	if err != nil || !cfg.Enabled {
		return nil, err
	}
	if u == nil {
		return nil, core.ErrUnauthorized
	}
	if u.ID <= 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 12
	}

	home := rows == nil
	if home {
		rows = s.homeRows(ctx, u)
	}
	labels := watchlistLabels(language)
	now := s.o.Now()
	var out []core.Hub
	for _, row := range rows {
		scopes := []RowScope{{Filter: scope}}
		if home {
			scopes = s.homeScopes(ctx, u, row)
		}
		for _, partition := range scopes {
			libraries := row.Scope.Libraries
			if partition.Library != 0 {
				libraries = []core.LibraryID{partition.Library}
			}
			items, err := s.homeItems(ctx, u, min(limit*4+1, 512), libraries)
			if err != nil {
				return nil, err
			}
			kept := items
			if partition.Filter != nil {
				titles := make([]core.Title, 0, len(items))
				for _, item := range items {
					titles = append(titles, item.Title)
				}
				allowed := make(map[core.RatingKey]bool, len(items))
				for _, title := range partition.Filter(titles) {
					allowed[title.Key] = true
				}
				kept = slices.DeleteFunc(slices.Clone(items), func(item Item) bool { return !allowed[item.Title.Key] })
			}
			out = appendWatchlistHubs(out, row, partition, kept, limit, labels, now)
		}
	}
	return out, nil
}

func appendWatchlistHubs(out []core.Hub, row core.Row, scope RowScope, items []Item, limit int, labels rowLabels, now time.Time) []core.Hub {
	name := core.FillRowLibraryName(row.Name, scope.Name)
	var nameMessage *rowtext.Message
	if name == "" {
		nameMessage = rowtext.Label("Watchlist")
		name = labels.name
		if scope.Name != "" {
			name += " " + scope.Name
			nameMessage = rowtext.Template("{row} {library}", "row", "Watchlist", "library", scope.Name)
		}
	}
	id := watchlistRowID(row, scope.Library)
	unified := core.Hub{ID: id, Title: name, TitleMessage: nameMessage, Context: "hub.home.watchlist", Promoted: true, ItemBadges: map[core.RatingKey]string{}}
	waiting := core.Hub{ID: id + ".coming", Title: labels.split(name, labels.waiting), Context: unified.Context, Promoted: true}
	ready := core.Hub{ID: id + ".available", Title: labels.split(name, labels.ready), Context: "hub.home.watchlist.available", Promoted: true}
	arg := "name"
	if nameMessage != nil && scope.Name == "" {
		name = "Watchlist"
		arg = "row"
	}
	waiting.TitleMessage = rowtext.Template("{"+arg+"}: Waiting for a stream", arg, name)
	ready.TitleMessage = rowtext.Template("{"+arg+"}: Now available", arg, name)
	split := splitByAvailability(row)
	for _, item := range items {
		hub := &unified
		available := !item.AvailableAt.IsZero() && item.Title.IsReleased(now)
		if split {
			hub = &waiting
			if available {
				hub = &ready
			}
		}
		if len(hub.Items) == limit {
			hub.More = true
			continue
		}
		hub.Items = append(hub.Items, item.Title)
		if !split && !available {
			hub.ItemBadges[item.Title.Key] = labels.badge
		}
	}
	for _, hub := range []core.Hub{unified, ready, waiting} {
		if len(hub.Items) > 0 {
			out = append(out, hub)
		}
	}
	return out
}

func (s *Service) homeRows(ctx context.Context, viewer *core.User) []core.Row {
	if s.o.Rows != nil {
		if rows := s.o.Rows(ctx, viewer); len(rows) > 0 {
			return rows
		}
	}
	return []core.Row{{ID: "saved"}}
}

func (s *Service) homeScopes(ctx context.Context, viewer *core.User, row core.Row) []RowScope {
	if s.o.HomeScopes != nil && (row.Scope.PerLibrary || len(row.Scope.Libraries) != 0) {
		return s.o.HomeScopes(ctx, viewer, row)
	}
	return []RowScope{{}}
}

func watchlistRowID(row core.Row, library core.LibraryID) string {
	id := "watchlist." + row.ID
	if library != 0 {
		id += "@" + strconv.FormatInt(int64(library), 10)
	}
	return id
}
func splitByAvailability(row core.Row) bool {
	return row.Source.Param(core.WatchlistSplitParam, "false") == "true"
}

// HomeHubIDs names the shelves whose contents may change on a transition.
func (s *Service) HomeHubIDs(ctx context.Context, viewer *core.User) []string {
	var ids []string
	for _, row := range s.homeRows(ctx, viewer) {
		for _, scope := range s.homeScopes(ctx, viewer, row) {
			id := watchlistRowID(row, scope.Library)
			if splitByAvailability(row) {
				ids = append(ids, id+".available", id+".coming")
			} else {
				ids = append(ids, id)
			}
		}
	}
	return ids
}
