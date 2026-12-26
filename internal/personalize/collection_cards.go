package personalize

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

type collectionCardSource interface {
	core.CollectionCardHeaders
	FindCollectionCardKeys(context.Context, string, int) ([]core.RatingKey, error)
}

type collectionCardPrefixSource interface {
	FindCollectionCards(context.Context, *core.User, string, int) ([]core.Collection, error)
}

// CollectionCardHubs resolves only rows requested by the effective Home layout.
// The caller applies the same final placement rules and row budget as other hubs.
func (e *Engine) CollectionCardHubs(ctx context.Context, user *core.User, hc core.HubContext, limit int) []core.Hub {
	source, ok := e.opts.Collections.(collectionCardSource)
	if !ok || user == nil {
		return nil
	}
	if hc.Now.IsZero() {
		hc.Now = e.now().In(e.loc)
	}
	pl := e.planFor(ctx, user.ID, surfHome)
	if !pl.listed[SourceCollectionCards] && !pl.listed[SourceNetworks] {
		return nil
	}
	type selection struct {
		rule  *rule
		keys  []core.RatingKey
		cards []core.Collection
	}
	var rows []selection
	var keys []core.RatingKey
	prefixSource, _ := source.(collectionCardPrefixSource)
	for _, r := range pl.rules {
		if (r.Source != SourceCollectionCards && r.Source != SourceNetworks) || !r.active(user.ID, hc) {
			continue
		}
		if r.Source == SourceNetworks {
			if networks, ok := source.(interface{ HomeNetworkKeys() []core.RatingKey }); ok {
				rowKeys := networks.HomeNetworkKeys()
				rows = append(rows, selection{rule: r, keys: rowKeys})
				keys = append(keys, rowKeys...)
			}
			continue
		}
		if match := collectionCardPrefix(r.row.Source); match != "" && prefixSource != nil {
			cards, err := prefixSource.FindCollectionCards(ctx, user, match, core.MaxCollectionCards)
			if err != nil {
				e.log.WarnContext(ctx, "collection card row omitted", "row", r.RowID, "stage", "selection")
				continue
			}
			rows = append(rows, selection{rule: r, cards: cards})
			continue
		}
		rowKeys, err := collectionCardKeys(ctx, source, r.row.Source)
		if err != nil {
			e.log.WarnContext(ctx, "collection card row omitted", "row", r.RowID, "stage", "selection")
			continue
		}
		rows = append(rows, selection{rule: r, keys: rowKeys})
		keys = append(keys, rowKeys...)
	}
	var collections map[core.RatingKey]*core.Collection
	var err error
	if len(keys) > 0 {
		collections, err = source.CollectionCardHeaders(ctx, user, keys)
	}
	if limit <= 0 {
		limit = 12
	}
	limit = min(limit, core.MaxCollectionCards)
	var hubs []core.Hub
	batchFailed := err != nil
	for _, row := range rows {
		headers := collections
		if batchFailed && len(row.keys) > 0 {
			var rowErr error
			headers, rowErr = source.CollectionCardHeaders(ctx, user, row.keys)
			if rowErr != nil {
				e.log.WarnContext(ctx, "collection card row omitted", "row", row.rule.RowID, "stage", "headers")
				continue
			}
		}
		hub := core.Hub{ID: "home." + row.rule.RowID, Title: strings.TrimSpace(row.rule.Name), Type: "collection", Style: "shelf", Promoted: true}
		if hub.Title == "" {
			hub.Title = e.sourceTitle(row.rule.Source)
			hub.TitleMessage = rowtext.Label(hub.Title)
		}
		hub.Collections = row.cards
		if len(row.keys) > 0 {
			hub.Collections = orderedCollectionCards(row.keys, headers)
		}
		if len(hub.Collections) == 0 {
			continue
		}
		hub.More = len(hub.Collections) > limit
		hub.Collections = hub.Collections[:min(limit, len(hub.Collections))]
		hub.ItemCount = len(hub.Collections)
		if row.rule.Source == SourceNetworks {
			if artwork, ok := source.(interface {
				QueueHomeNetworkArtwork(context.Context, []core.Collection)
			}); ok {
				artwork.QueueHomeNetworkArtwork(ctx, hub.Collections)
			}
		}
		e.registerHub(hub.ID, row.rule.Source)
		hubs = append(hubs, hub)
	}
	return hubs
}

func collectionCardKeys(ctx context.Context, source collectionCardSource, row core.RowSource) ([]core.RatingKey, error) {
	if match := collectionCardPrefix(row); match != "" {
		return source.FindCollectionCardKeys(ctx, match, core.MaxCollectionCards)
	}
	var keys []core.RatingKey
	for id := range strings.SplitSeq(row.Param("collections", ""), ",") {
		if key, err := core.ParseRatingKey(id); err == nil && key.Kind() == core.KindSmart && !key.IsEphemeral() {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

func collectionCardPrefix(row core.RowSource) string {
	return strings.TrimSpace(row.Param("match", ""))
}

func orderedCollectionCards(keys []core.RatingKey, headers map[core.RatingKey]*core.Collection) []core.Collection {
	var cards []core.Collection
	seen := map[core.RatingKey]bool{}
	for _, key := range keys {
		c := headers[key]
		if c == nil || c.OwnerUserID != 0 || (c.ChildCount == 0 && !key.IsHomeNetwork()) || seen[key] {
			continue
		}
		seen[key] = true
		cards = append(cards, *c)
	}
	return cards
}
