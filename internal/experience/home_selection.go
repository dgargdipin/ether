package experience

import (
	"context"
	"reflect"

	"github.com/braedonsaunders/ether/internal/core"
)

// HomeSelection obtains ranked shelves from the configured source. Policy-aware
// sources filter before ranking; finite custom sources are checked afterwards.
type HomeSelection struct {
	Source     core.Recommender
	Visibility Visibility
	Restricted bool
}

func (s HomeSelection) Rows(ctx context.Context, viewer *core.User, hc core.HubContext, typ core.MediaType, count int) ([]core.Hub, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if s.Source == nil {
		return nil, nil
	}
	var hubs []core.Hub
	var err error
	if source, ok := s.Source.(core.PolicyHomeCandidateSource); ok && s.Restricted {
		ctx, allow := CandidateVisibility(ctx, s.Visibility)
		if typ == "" {
			hubs, err = source.HomeCandidatesWithPolicy(ctx, viewer, hc, count, allow)
		} else {
			hubs, err = source.SectionCandidatesWithPolicy(ctx, viewer, typ, hc, count, allow)
		}

		if err != nil {
			return nil, err
		}
	} else if typ == "" {
		if source, ok := s.Source.(core.HomeCandidateSource); ok {
			hubs, err = source.HomeCandidatesFor(ctx, viewer, hc, count)
		} else if source, ok := s.Source.(core.ContextualRecommender); ok {
			hubs, err = source.HomeHubsFor(ctx, viewer, hc, count)
		} else {
			hubs, err = s.Source.HomeHubs(ctx, viewer, count)
		}
	} else {
		if source, ok := s.Source.(core.SectionCandidateSource); ok {
			hubs, err = source.SectionCandidatesFor(ctx, viewer, typ, hc, count)
		} else if source, ok := s.Source.(core.ContextualRecommender); ok {
			hubs, err = source.SectionHubsFor(ctx, viewer, typ, hc, count)
		} else {
			hubs, err = s.Source.SectionHubs(ctx, viewer, typ, count)
		}
	}
	if err != nil || !s.Restricted {
		return hubs, err
	}
	return s.Filter(ctx, viewer, hubs), nil
}

type homeVisibilityKey struct{}

type homeVisibility struct {
	viewer  *core.User
	known   map[core.RatingKey][]core.Title
	allowed map[core.RatingKey][]core.Title
}

// CandidateVisibility prepares visibility before ranking, then answers the
// ranker's point checks from the results for that exact candidate batch.
func CandidateVisibility(ctx context.Context, vis Visibility) (context.Context, func(context.Context, *core.User, *core.Title) bool) {
	prepare := func(ctx context.Context, viewer *core.User, pool []core.Title) context.Context {
		batch := homeVisibility{
			viewer:  viewer,
			known:   make(map[core.RatingKey][]core.Title, len(pool)),
			allowed: make(map[core.RatingKey][]core.Title, len(pool)),
		}
		var unique []core.Title
		for _, title := range pool {
			if !containsTitleProjection(batch.known[title.Key], &title) {
				batch.known[title.Key] = append(batch.known[title.Key], title)
				unique = append(unique, title)
			}
		}
		for _, title := range vis.VisibleTitles(ctx, viewer, unique) {
			batch.allowed[title.Key] = append(batch.allowed[title.Key], title)
		}
		return context.WithValue(ctx, homeVisibilityKey{}, batch)
	}
	allow := func(ctx context.Context, viewer *core.User, title *core.Title) bool {
		if batch, ok := ctx.Value(homeVisibilityKey{}).(homeVisibility); ok && batch.viewer == viewer && title != nil {
			if containsTitleProjection(batch.known[title.Key], title) {
				return containsTitleProjection(batch.allowed[title.Key], title)
			}
		}
		return vis.Visible(ctx, viewer, title)
	}
	return core.WithCandidateTitlePreparation(ctx, prepare), allow
}

func containsTitleProjection(titles []core.Title, target *core.Title) bool {
	for i := range titles {
		if reflect.DeepEqual(&titles[i], target) {
			return true
		}
	}
	return false
}

func (s HomeSelection) Filter(ctx context.Context, viewer *core.User, hubs []core.Hub) []core.Hub {
	ctx, allow := CandidateVisibility(core.WithCatalogViewer(ctx, viewer), s.Visibility)
	var titles []core.Title
	for _, h := range hubs {
		titles = append(titles, h.Items...)
	}
	ctx = core.CandidateTitlePreparation(ctx)(ctx, viewer, titles)
	out := make([]core.Hub, len(hubs))
	copy(out, hubs)
	for i := range out {
		items := make([]core.Title, 0, len(out[i].Items))
		for _, item := range out[i].Items {
			if allow(ctx, viewer, &item) {
				items = append(items, item)
			}
		}
		out[i].Items = items
	}
	return out
}

// ArrangeHome selects original producer indices. Providers use their declared
// layout contract directly; rendering sidecars never enter a neutral layout.
func ArrangeHome(ctx context.Context, source core.Recommender, viewer *core.User, hc core.HubContext, section string, rows []core.Hub, candidates []core.NeutralHomeRow) ([]int, error) {
	if neutral, ok := source.(core.NeutralHomeLayoutSource); ok {
		situation := core.HomeSituation{Device: hc.Device, Daypart: hc.Daypart, Weekend: hc.Weekend, Now: hc.Now, LibraryID: hc.SectionID, Product: hc.Product, Platform: hc.Platform, SessionID: hc.SessionID, ClientID: hc.ClientID}
		return ArrangeNeutralHome(ctx, neutral, viewer, situation, section, candidates)
	}
	if layout, ok := source.(core.HomeLayoutSource); ok {
		input := make([]LayoutCandidate, len(rows))
		for i, row := range rows {
			input[i] = LayoutCandidate{ID: row.ID}
		}
		return ArrangeLayout(input, func([]LayoutCandidate) ([]string, error) {
			ordered, err := layout.FinalizeHome(ctx, viewer, hc, section, rows)
			if err != nil {
				return nil, err
			}
			ids := make([]string, len(ordered))
			for i, row := range ordered {
				ids[i] = row.ID
			}
			return ids, nil
		})
	}
	out := make([]int, len(rows))
	for i := range rows {
		out[i] = i
	}
	return out, nil
}
