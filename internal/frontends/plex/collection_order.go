package plex

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

func (s *Server) sectionCollectionOrder(ctx context.Context, sub, sort string) (frontend.CollectionOrderRequest, bool, error) {
	if sub == "collections" || sub == "collection" {
		mode, err := frontend.ConfiguredCollectionTabOrder(ctx, s.collections())
		if err != nil || mode != "" {
			// The collection reader applies the saved order before paging.
			return frontend.CollectionOrderRequest{Mode: mode}, mode != "", err
		}
	}
	return plexCollectionOrder(sort), false, nil
}

func applySectionCollectionRank(rows []model.Metadata, offset int) {
	for i := range rows {
		rank := offset + i + 1
		rows[i].Index = model.Ptr(rank)
		// Clients that sort the response by titleSort keep the server order
		// across pages. Title and collection detail keep their original values.
		rows[i].TitleSort = fmt.Sprintf("%020d", rank)
	}
}

func plexCollectionOrder(sort string) frontend.CollectionOrderRequest {
	name, direction := parseSortParam(strings.ToLower(sort))
	switch name {
	case "title", "titlesort":
		return frontend.CollectionOrderRequest{Mode: frontend.CollectionOrderAlphabetical, Reverse: strings.EqualFold(direction, "desc")}
	case "addedat", "originallyavailableat":
		return frontend.CollectionOrderRequest{Mode: frontend.CollectionOrderNewest, Reverse: !strings.EqualFold(direction, "desc")}
	case "updatedat":
		return frontend.CollectionOrderRequest{Mode: frontend.CollectionOrderUpdated, Reverse: !strings.EqualFold(direction, "desc")}
	case "childcount":
		return frontend.CollectionOrderRequest{Mode: frontend.CollectionOrderSize, Reverse: !strings.EqualFold(direction, "desc")}
	}
	return frontend.CollectionOrderRequest{}
}
