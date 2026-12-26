package experience

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// DiscoveryRowSource returns context-free row candidates for one viewer.
type DiscoveryRowSource interface {
	Rows(context.Context, *core.User, int) ([]RankedCandidate, error)
}

// AdditionalRows composes viewer-owned playlists, discovery and live guide rows.
// Sources are invoked in that order; a failure stops subsequent sources.
type AdditionalRows struct {
	Playlists    PlaylistRowSource
	Availability DiscoveryRowSource
	Watchlist    DiscoveryRowSource
	Personal     DiscoveryRowSource
	Live         LiveGuideSource
	Visibility   Visibility
	Restricted   func(*core.User) bool
	Now          func() time.Time
}

func (a AdditionalRows) Rows(ctx context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
	// These rows come from the continuation source. Additional candidates
	// would be filtered out before layout.
	if req.Placement != frontend.PlacementHome || req.Viewer == nil || req.Purpose == frontend.RowContinue || req.Purpose == frontend.RowNextUp {
		return nil, nil
	}
	var rows []frontend.Row
	if a.Playlists != nil && (req.Purpose == "" || req.Purpose == core.RowPurpose("playlist")) {
		entries, more, err := PlaylistEntries(ctx, req.Viewer, a.Playlists, req.Limit)
		if err != nil {
			return nil, err
		}
		if len(entries) > 0 {
			rows = append(rows, frontend.Row{ID: "playlists", Title: "Recent Playlists", TitleMessage: rowtext.Label("Recent Playlists"), Purpose: core.RowPurpose("playlist"), Entries: entries, More: more})
		}
	}
	restricted := !req.Viewer.IsOwner && (req.Viewer.MaxContentRating != "" || len(req.Viewer.AllowedLibraries) > 0 || a.Restricted == nil || a.Restricted(req.Viewer))
	var sources []DiscoveryRowSource
	switch req.Purpose {
	case "", frontend.RowRecommendation:
		sources = []DiscoveryRowSource{a.Availability, a.Watchlist, a.Personal}
	case frontend.RowLive:
		// Channels are read below; no title source contributes to them.
	case frontend.RowWatchlist:
		sources = []DiscoveryRowSource{a.Watchlist}
	default:
		sources = []DiscoveryRowSource{a.Watchlist, a.Personal}
	}
	for _, source := range sources {
		if source == nil {
			continue
		}
		candidates, err := a.discovery(ctx, req.Viewer, req.Limit, restricted, source)
		if err != nil {
			return nil, err
		}
		rows = append(rows, CandidateRows(candidates)...)
	}
	if a.Live != nil && (req.Purpose == "" || req.Purpose == frontend.RowLive) {
		now := a.Now()
		capN := req.Limit
		if capN <= 0 {
			capN = 50
		}
		if source, ok := a.Live.(interface {
			HomeLiveRows(context.Context, *core.User, time.Time, time.Time, int, ...string) (map[string]livetv.HomeLiveRow, error)
		}); ok {
			ranked, err := source.HomeLiveRows(core.WithCatalogViewer(ctx, req.Viewer), req.Viewer, now, now.Add(24*time.Hour), capN+1)
			if err != nil {
				if !errors.Is(err, core.ErrPreparing) {
					return nil, err
				}
				core.ReportHomeWorkPending(ctx)
			}
			for _, kind := range rowtext.LiveHomeSources {
				shelf := ranked[kind.Kind]
				if len(shelf.Channels) == 0 {
					continue
				}
				title := kind.Text.Source
				if shelf.TrendingFallback {
					title = rowtext.LiveHomeTitle(core.LiveHomeTrending)
				}
				entries := liveChannelEntries(shelf.Channels, shelf.Programmes, now, now.Add(24*time.Hour), nil, a.Live, req.Viewer)
				rows = append(rows, frontend.Row{ID: kind.Kind, Kind: kind.Kind, Title: title, TitleMessage: rowtext.Label(title), Purpose: frontend.RowLive,
					Entries: entries[:min(capN, len(entries))], More: len(entries) > capN})
			}
		}
		entries, err := liveEntries(ctx, req.Viewer, a.Live, now, now.Add(24*time.Hour), nil, capN+1)
		if err != nil {
			// Live guide sources can report an unpublished guide as unavailable.
			// Keep Home pending so the next request retries the On Now row.
			if errors.Is(err, core.ErrPreparing) || errors.Is(err, core.ErrNotAvailable) {
				core.ReportHomeWorkPending(ctx)
				return rows, nil
			}
			return nil, err
		}
		more := len(entries) > capN
		if more {
			entries = entries[:capN]
		}
		if len(entries) > 0 {
			rows = append(rows, frontend.Row{ID: "live", Title: "On Now", TitleMessage: rowtext.Label("On Now"), Purpose: frontend.RowLive, Entries: entries, More: more})
		}
	}
	return rows, nil
}

func (a AdditionalRows) discovery(ctx context.Context, viewer *core.User, limit int, restricted bool, source DiscoveryRowSource) ([]RankedCandidate, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if !restricted {
		return source.Rows(ctx, viewer, limit)
	}
	var candidates []RankedCandidate
	var loadErr error
	rows := LoadDiscovery(ctx, viewer, a.Visibility, limit, func(ctx context.Context, fetch int) []DiscoveryCandidate {
		candidates, loadErr = source.Rows(ctx, viewer, fetch)
		if loadErr != nil {
			return nil
		}
		out := make([]DiscoveryCandidate, len(candidates))
		for i, c := range candidates {
			out[i] = DiscoveryCandidate{Index: i, Purpose: c.Purpose, Items: c.Items}
		}
		return out
	})
	if loadErr != nil {
		return nil, loadErr
	}
	out := make([]RankedCandidate, 0, len(rows))
	for _, row := range rows {
		c := candidates[row.Index]
		c.Items = row.Items
		out = append(out, c)
	}
	return out, nil
}
