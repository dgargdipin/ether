package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// FilterDiscovery applies viewer visibility to each row before it is returned.
func FilterDiscovery(ctx context.Context, viewer *core.User, visibility Visibility, rows []DiscoveryCandidate) []DiscoveryCandidate {
	ctx = core.WithCatalogViewer(ctx, viewer)
	out := make([]DiscoveryCandidate, 0, len(rows))
	for _, row := range rows {
		rowCtx := ctx
		if visibility.PrepareTitleScope != nil {
			rowCtx = visibility.PrepareTitleScope(ctx, viewer, row.Items)
		}
		items := make([]core.Title, 0, len(row.Items))
		for i := range row.Items {
			if visibility.RowTitle(rowCtx, viewer, &row.Items[i], row.Purpose == frontend.RowWatchlist) {
				items = append(items, row.Items[i])
			}
		}
		if len(items) != 0 {
			row.Items = items
			out = append(out, row)
		}
	}
	return out
}

type discoveryDecision struct {
	key     core.RatingKey
	row     int
	purpose core.RowPurpose
}

func filterDiscoveryPass(ctx context.Context, viewer *core.User, visibility Visibility, rows []DiscoveryCandidate, decisions map[discoveryDecision]bool) []DiscoveryCandidate {
	out := make([]DiscoveryCandidate, 0, len(rows))
	for _, row := range rows {
		watchlist := row.Purpose == frontend.RowWatchlist
		key := func(title core.Title) discoveryDecision {
			return discoveryDecision{title.Key, row.Index, row.Purpose}
		}
		pending := make([]core.Title, 0, len(row.Items))
		for i := range row.Items {
			title := &row.Items[i]
			k := key(*title)
			if _, known := decisions[k]; known {
				continue
			}
			decisions[k] = false
			pending = append(pending, *title)
		}
		// The policy reads its stored evidence (share labels, owner tags,
		// title facts) for the row once; each check below then reads none.
		evidenceCtx := ctx
		if preparer, ok := visibility.Policy.(frontend.VisibilityEvidencePreparer); ok && len(pending) != 0 {
			evidenceCtx = preparer.PrepareVisibilityEvidence(ctx, viewer, pending)
		}
		rowCtx := evidenceCtx
		scoped := visibility.PrepareTitleScope != nil && frontend.LibraryRestricted(viewer)
		if scoped {
			rowCtx = visibility.PrepareTitleScope(evidenceCtx, viewer, pending)
		}
		kept := pending[:0]
		for i := range pending {
			if visibility.TitleAllowedContext(rowCtx, viewer, &pending[i]) {
				kept = append(kept, pending[i])
			}
		}
		pending = kept
		if !watchlist && !scoped {
			available := visibility.Available(evidenceCtx, viewer, pending)
			keep := make(map[core.RatingKey]bool, len(available))
			for _, title := range available {
				keep[title.Key] = true
			}
			kept := pending[:0]
			for _, title := range pending {
				if keep[title.Key] {
					kept = append(kept, title)
				}
			}
			pending = kept
		}
		for i := range pending {
			title := &pending[i]
			decisions[key(*title)] = visibility.RowTitle(rowCtx, viewer, title, watchlist || !scoped)
		}
		items := make([]core.Title, 0, len(row.Items))
		for _, title := range row.Items {
			if decisions[key(title)] {
				items = append(items, title)
			}
		}
		if len(items) != 0 {
			row.Items = items
			out = append(out, row)
		}
	}
	return out
}

// LoadDiscovery expands full candidate pages when visibility filtering leaves
// a row short. Sources with fewer results than requested signal exhaustion.
func LoadDiscovery(ctx context.Context, viewer *core.User, visibility Visibility, limit int, load func(context.Context, int) []DiscoveryCandidate) []DiscoveryCandidate {
	ctx = core.WithCatalogViewer(ctx, viewer)
	return loadDiscovery(ctx, viewer, visibility, limit, load, false)
}

// DiscoverySelection chooses visible candidates before frontend rendering.
// Unrestricted is a trusted host policy capability; nil fails closed.
type DiscoverySelection struct {
	Visibility   Visibility
	Unrestricted func(*core.User) bool
}

func (s DiscoverySelection) Load(ctx context.Context, viewer *core.User, limit int, load func(context.Context, int) []DiscoveryCandidate) []DiscoveryCandidate {
	ctx = core.WithCatalogViewer(ctx, viewer)
	return loadDiscovery(ctx, viewer, s.Visibility, limit, load, s.Unrestricted != nil && s.Unrestricted(viewer))
}

func loadDiscovery(ctx context.Context, viewer *core.User, visibility Visibility, limit int, load func(context.Context, int) []DiscoveryCandidate, unrestricted bool) []DiscoveryCandidate {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if unrestricted {
		rows := load(ctx, limit)
		out := make([]DiscoveryCandidate, 0, len(rows))
		for _, row := range rows {
			items := make([]core.Title, 0, len(row.Items))
			for i := range row.Items {
				if visibility.TitleAllowedContext(ctx, viewer, &row.Items[i]) {
					items = append(items, row.Items[i])
				}
			}
			if len(items) > 0 {
				row.Items = items
				out = append(out, row)
			}
		}
		return out
	}
	fetch := limit
	if fetch <= 0 {
		return FilterDiscovery(ctx, viewer, visibility, load(ctx, fetch))
	}
	decisions := make(map[discoveryDecision]bool)
	for {
		rows := load(ctx, fetch)
		filtered := filterDiscoveryPass(ctx, viewer, visibility, rows, decisions)
		byIndex := make(map[int]int, len(filtered))
		for _, row := range filtered {
			byIndex[row.Index] = len(row.Items)
		}
		more := false
		for _, row := range rows {
			if len(row.Items) >= fetch && byIndex[row.Index] < limit {
				more = true
			}
		}
		if !more || fetch >= 1000 || ctx.Err() != nil {
			for i := range filtered {
				if len(filtered[i].Items) > limit {
					filtered[i].Items = filtered[i].Items[:limit]
				}
			}
			return filtered
		}
		fetch = min(fetch*2, 1000)
	}
}

type DiscoveryCandidate = frontend.DiscoveryCandidate
