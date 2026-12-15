package livetv

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

type iptvGroup struct {
	owner         string
	provider      string
	ungroupedKind string
}

func primaryIPTVGroup(c frontend.LiveChannel) iptvGroup {
	if len(c.Groups) > 0 {
		return iptvGroup{owner: c.Groups[0].ID}
	}
	if name := strings.TrimSpace(c.Group); name != "" {
		return iptvGroup{provider: name}
	}
	if c.Kind == "iptv" {
		return iptvGroup{ungroupedKind: "iptv"}
	}
	return iptvGroup{ungroupedKind: "other"}
}

// OrderIPTVChannels groups the projected lineup for M3U and Xtream. Rows and
// channels start aligned in configured channel number order. The stable sort
// retains that order inside each exported group.
func (s *Service) OrderIPTVChannels(ctx context.Context, rows []frontend.LiveChannel, channels []Channel) error {
	if len(rows) < 2 {
		return nil
	}
	idx, err := s.cachedOwnerGroupIndex(ctx)
	if err != nil {
		return err
	}
	ranks := make(map[iptvGroup]int)
	visible := make(map[OwnerGroupSource][]iptvGroup)
	for i, row := range rows {
		key := primaryIPTVGroup(row)
		if (key.provider != "" || key.ungroupedKind == "iptv") && channels[i].SourceID != "" {
			ref := providerGroupKey(channels[i].SourceID, key.provider)
			if !slices.Contains(visible[ref], key) {
				visible[ref] = append(visible[ref], key)
			}
		}
	}
	next := len(idx.visibleOrder)
	if len(visible) > 0 {
		sources, err := s.iptvGroupSources(ctx)
		if err != nil {
			return err
		}
		for _, src := range sources {
			add := func(name string) {
				for _, key := range visible[providerGroupKey(src.ID, name)] {
					if _, exists := ranks[key]; !exists {
						ranks[key] = next
						next++
					}
				}
			}
			for _, name := range src.GroupOrder {
				add(name)
			}
			for _, group := range src.Groups {
				add(group.Name)
			}
		}
	}
	for _, row := range rows {
		key := primaryIPTVGroup(row)
		if key.owner != "" {
			if rank, ok := idx.visibleOrder[key.owner]; ok {
				ranks[key] = rank
				continue
			}
		}
		if _, exists := ranks[key]; !exists {
			ranks[key] = next
			next++
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return ranks[primaryIPTVGroup(rows[i])] < ranks[primaryIPTVGroup(rows[j])]
	})
	return nil
}

func (s *Service) iptvGroupSources(ctx context.Context) ([]Source, error) {
	d := store.DialectOf(s.o.DB)
	rows, err := s.o.DB.QueryContext(ctx, "SELECT id, COALESCE("+store.JSONInt(d, "data", "priority")+", 0), COALESCE("+
		store.JSONText(d, "data", "groupOrder")+", '[]'), COALESCE("+store.JSONText(d, "data", "groups")+", '[]') FROM livetv_sources")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sources []Source
	for rows.Next() {
		var src Source
		var order, groups []byte
		if err := rows.Scan(&src.ID, &src.Priority, &order, &groups); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(order, &src.GroupOrder); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(groups, &src.Groups); err != nil {
			return nil, err
		}
		sources = append(sources, src)
	}
	sortSourcesByPriority(sources)
	return sources, rows.Err()
}
