package experience

import (
	"context"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"strings"
)

// CandidateRows projects already-authorized neutral selection data;
// source-specific Context is deliberately absent from the candidate contract.
func CandidateRows(candidates []RankedCandidate) []frontend.Row {
	out := make([]frontend.Row, 0, len(candidates))
	for _, c := range candidates {
		row := frontend.Row{ID: c.ID, CollectionEdited: c.CollectionEdited, Title: c.Title, TitleMessage: c.TitleMessage, PreviewOnFocus: c.PreviewOnFocus, RankedTop10: c.RankedTop10, Purpose: c.Purpose, Style: c.Style, Promoted: c.Promoted, More: c.More, Collection: c.Key}
		items := c.Items
		if len(c.Backfill) > 0 {
			row.LayoutItemLimit = len(items)
			items = append(append([]core.Title(nil), items...), c.Backfill...)
		}
		for _, item := range items {
			row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &item, Badge: c.ItemBadges[item.Key], Watchlist: core.IsWatchlistHub(c.ID), DetailCollectionMember: core.IsDetailCollectionRow(c.ID) && c.Key.Kind() == core.KindCollection})
		}
		for i := range c.Collections {
			collection := c.Collections[i]
			row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryCollection, Collection: &collection})
		}
		out = append(out, row)
	}
	return out
}

func CandidatePurpose(h core.Hub) core.RowPurpose {
	purpose := frontend.RowRecommendation
	id := strings.ToLower(h.ID)
	switch {
	case strings.Contains(id, "continue") || strings.Contains(id, "inprogress"):
		purpose = frontend.RowContinue
	case strings.Contains(id, "upnext") || strings.Contains(id, "ondeck"):
		purpose = frontend.RowNextUp
	case strings.Contains(id, "watchlist"):
		purpose = frontend.RowWatchlist
	case h.Type == "collection" || h.Key != 0 || strings.Contains(id, "collection"):
		purpose = frontend.RowCollection
	case strings.Contains(id, "recentlyadded") || strings.HasSuffix(h.Context, ".recentlyadded"):
		purpose = frontend.RowRecentlyAdded
	case strings.Contains(id, "recentlyreleased"):
		purpose = frontend.RowRecentlyReleased
	case strings.Contains(id, "livetv"):
		purpose = frontend.RowLive
	}
	return purpose
}

type CandidateRowSource struct {
	Load       func(context.Context, frontend.RowRequest) ([]RankedCandidate, error)
	Additional func(context.Context, frontend.RowRequest) ([]frontend.Row, error)
	Kind       func(string) string
}

func (s CandidateRowSource) Rows(ctx context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
	candidates, err := s.Load(ctx, req)
	if err != nil {
		return nil, err
	}
	rows := CandidateRows(candidates)
	if s.Additional != nil {
		extra, err := s.Additional(ctx, req)
		if err != nil {
			return nil, err
		}
		rows = append(rows, extra...)
	}
	for i := range rows {
		if s.Kind != nil {
			rows[i].Kind = s.Kind(rows[i].ID)
		}
		rows[i].Rank = i
		rows[i].Layout.Style = rows[i].Style
	}
	return rows, nil
}

// HomePurpose lives in internal/frontend (host_sessions_experience.go).
var HomePurpose = frontend.HomePurpose
