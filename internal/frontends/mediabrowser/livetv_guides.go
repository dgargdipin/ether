package mediabrowser

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

func programmeCategories(r *http.Request) frontend.LiveGuideFilter {
	var query programmeQuery
	for _, field := range query.categoryFields() {
		value, err := strconv.ParseBool(strings.ToLower(programmeSingleValue(r, field.name)))
		if err == nil {
			*field.flag = &value
		}
	}
	return query.categoryFilter()
}

func (i *instance) filterLiveChannels(r *http.Request, v *frontend.Viewer, cs []frontend.LiveChannel) ([]frontend.LiveChannel, error) {
	tags := route.Query(r.URL.Query(), "Tags")
	favorite := favoriteFilter(r)
	filtered := []frontend.LiveChannel{}
	for _, c := range cs {
		if favorite != nil && c.Favorite != *favorite {
			continue
		}
		ok := len(tags) == 0 || i.protocol != "emby"
		for _, raw := range tags {
			for _, tag := range strings.Split(raw, "|") {
				for _, g := range c.Groups {
					if strings.EqualFold(g.Name, tag) {
						ok = true
					}
				}
			}
		}
		if ok {
			filtered = append(filtered, c)
		}
	}
	filter := programmeCategories(r)
	if len(filter.IncludeCategories)+len(filter.ExcludeCategories) == 0 || len(filtered) == 0 {
		return filtered, nil
	}
	ids := make([]string, 0, len(filtered))
	for _, c := range filtered {
		ids = append(ids, c.ID)
	}
	now := i.currentTime()
	ps, err := i.host.LiveTV.Guide(r.Context(), v, frontend.LiveGuideQuery{Channels: ids, From: now, Until: now.Add(2 * time.Hour)})
	if err != nil {
		return nil, err
	}
	found := map[string]bool{}
	for _, p := range ps {
		if filter.MatchesCategories(p) {
			found[p.ChannelID] = true
		}
	}
	out := []frontend.LiveChannel{}
	for _, c := range filtered {
		if found[c.ID] {
			out = append(out, c)
		}
	}
	return out, nil
}
func (i *instance) channelTags(w http.ResponseWriter, r *http.Request) {
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.protocol != "emby" {
		http.NotFound(w, r)
		return
	}
	tags := []any{}
	if i.host.LiveTV != nil {
		if lg, ok := i.host.LiveTV.(frontend.LiveTVGroups); ok {
			gs, err := lg.Groups(r.Context(), viewer)
			if err != nil {
				http.Error(w, "Unavailable", 503)
				return
			}
			for _, g := range gs {
				tags = append(tags, map[string]any{"Name": g.Name, "Id": g.ID})
			}
		} else {
			cs, err := i.host.LiveTV.Channels(r.Context(), viewer)
			if err != nil {
				http.Error(w, "Unavailable", 503)
				return
			}
			seen := map[string]bool{}
			for _, c := range cs {
				for _, g := range c.Groups {
					if !seen[g.Name] {
						tags = append(tags, map[string]any{"Name": g.Name, "Id": g.ID})
						seen[g.Name] = true
					}
				}
			}
		}
	}
	jsonReply(w, i.queryResult(tags, len(tags), 0))
}
