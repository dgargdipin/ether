package livetv

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/go-chi/chi/v5"
)

type TimelineDaypart struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Start int    `json:"start"`
	End   int    `json:"end"`
	Days  []int  `json:"days"`
}
type TimelineElement struct {
	ID          string            `json:"id"`
	Kind        string            `json:"kind"`
	Start       int64             `json:"start"`
	End         int64             `json:"end"`
	Title       string            `json:"title"`
	Subtitle    string            `json:"subtitle,omitempty"`
	MediaType   string            `json:"mediaType,omitempty"`
	BlockID     string            `json:"blockId,omitempty"`
	SourceID    string            `json:"sourceId,omitempty"`
	Pinned      bool              `json:"pinned"`
	BreakPoints []BreakPoint      `json:"breakPoints,omitempty"`
	Art         string            `json:"art"`
	Rule        string            `json:"rule"`
	Children    []TimelineElement `json:"children,omitempty"`
}
type Timeline struct {
	ChannelID string            `json:"channelId"`
	Timezone  string            `json:"timezone"`
	Now       int64             `json:"now"`
	Dayparts  []TimelineDaypart `json:"dayparts"`
	Elements  []TimelineElement `json:"elements"`
}

func (s *Service) timelineRoute(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	start, e1 := strconv.ParseInt(q.Get("from"), 10, 64)
	end, e2 := strconv.ParseInt(q.Get("to"), 10, 64)
	if e1 != nil || e2 != nil || end <= start || uint64(end)-uint64(start) > uint64((8*24*time.Hour)/time.Millisecond) {
		ownerResult(w, nil, fmt.Errorf("timeline range must be positive and at most eight days"))
		return
	}
	viewer := int64(0)
	if q.Get("viewer") != "" {
		var err error
		viewer, err = strconv.ParseInt(q.Get("viewer"), 10, 64)
		if err != nil || viewer <= 0 {
			ownerResult(w, nil, fmt.Errorf("viewer must be positive"))
			return
		}
	}
	c, err := s.Channel(r.Context(), chi.URLParam(r, "id"))
	if errors.Is(err, core.ErrNotAvailable) {
		w.Header().Set("Retry-After", "2")
		http.Error(w, "Guide snapshot is warming", http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		ownerResult(w, nil, err)
		return
	}
	user := &core.User{IsOwner: true}
	if viewer == 0 && s.o.InputUser != nil {
		current, e := s.o.InputUser(r.Context())
		if e != nil {
			ownerResult(w, nil, e)
			return
		}
		if current != nil {
			user = current
		}
	}
	if viewer > 0 {
		if s.o.Users == nil {
			ownerResult(w, nil, core.ErrNotFound)
			return
		}
		users, e := s.o.Users.Users(r.Context())
		if e != nil {
			ownerResult(w, nil, e)
			return
		}
		user = nil
		for i := range users {
			if users[i].ID == viewer {
				user = &users[i]
				break
			}
		}
		if user == nil {
			ownerResult(w, nil, core.ErrNotFound)
			return
		}
	}
	programmes, err := s.ProgrammesSnapshot(r.Context(), user, c.ID, time.UnixMilli(start), time.UnixMilli(end), SnapshotTimeline)
	if errors.Is(err, core.ErrNotAvailable) {
		w.Header().Set("Retry-After", "2")
		http.Error(w, "Guide snapshot is warming", http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		ownerResult(w, nil, err)
		return
	}
	ownerResult(w, buildTimeline(c, programmes, start, end, s.o.Now()), nil)
}

// buildTimeline is a bounded projection of a snapshot; it clips the requested
// edges and fills holes, without changing programme identities or guide slots.
func buildTimeline(c Channel, programmes []Programme, start, end int64, now time.Time) Timeline {
	out := Timeline{ChannelID: c.ID, Timezone: orText(c.Timezone, "UTC"), Now: now.UnixMilli(), Dayparts: []TimelineDaypart{}, Elements: []TimelineElement{}}
	for i, b := range c.Blocks {
		out.Dayparts = append(out.Dayparts, TimelineDaypart{ID: orText(b.ID, fmt.Sprintf("block-%d", i)), Name: b.Name, Start: b.Start, End: b.End, Days: append([]int{}, b.Days...)})
	}
	ps := append([]Programme(nil), programmes...)
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].Start.Before(ps[j].Start) })
	cursor := start
	gap := func(to int64) {
		if to > cursor {
			out.Elements = append(out.Elements, TimelineElement{ID: fmt.Sprintf("%s-gap-%d", c.ID, cursor), Kind: "offair", Start: cursor, End: to, Title: offAirTitle, Rule: "Outside programmed hours"})
			cursor = to
		}
	}
	// Track the commercial run before clipping so the same opening piece
	// supplies the parent identity and metadata on every page.
	var pod TimelineElement
	var podEnd int64
	for _, p := range ps {
		if p.Start.UnixMilli() >= end {
			break
		}
		kind := timelineKind(c, p)
		if p.Start.UnixMilli() > podEnd {
			pod = TimelineElement{}
		}
		if kind == "ident" && pod.ID != "" {
			kind = "stationId"
		}
		switch {
		case !timelineCommercial(kind):
			pod = TimelineElement{}
		case pod.ID == "":
			pod = TimelineElement{ID: p.ID + "-pod", Kind: "pod", Title: "Commercial break",
				Rule: timelineRule(p), BlockID: p.BlockID}
			podEnd = p.End.UnixMilli()
		default:
			podEnd = max(podEnd, p.End.UnixMilli())
		}

		a, z := max(cursor, p.Start.UnixMilli()), min(end, p.End.UnixMilli())
		if z <= a {
			continue
		}
		gap(a)
		el := TimelineElement{ID: p.ID, Kind: kind, Start: a, End: z, Title: p.Item.Title, MediaType: p.Item.MediaType, BlockID: p.BlockID, SourceID: orText(p.SourceID, p.Item.SourceID), Pinned: p.Pinned, Art: orText(p.Item.Art, p.Item.Thumb), Rule: timelineRule(p), BreakPoints: timelineBreakPoints(p, a, z)}
		if p.Item.Episode > 0 {
			el.Subtitle = fmt.Sprintf("S%02dE%02d", p.Item.Season, p.Item.Episode)
			if p.Item.EpisodeTitle != "" {
				el.Subtitle += " · " + p.Item.EpisodeTitle
			}
		}
		if el.MediaType == "" {
			switch {
			case kind == "spot":
				el.MediaType = "clip"
			case kind == "plugin":
				el.MediaType = "segment"
			case p.Item.ShowKey != 0:
				el.MediaType = "episode"
			case p.Item.Key != 0:
				el.MediaType = "movie"
			}
		}
		// Consecutive commercial pieces share a pod parent; child times remain
		// absolute so keyboard and zoom inspection can select individual spots.
		if pod.ID != "" {
			n := len(out.Elements)
			if n > 0 && out.Elements[n-1].ID == pod.ID && out.Elements[n-1].End == a {
				current := &out.Elements[n-1]
				current.End = z
				current.Children = append(current.Children, el)
			} else {
				visible := pod
				visible.Start, visible.End = a, z
				visible.Children = []TimelineElement{el}
				out.Elements = append(out.Elements, visible)
			}
		} else {
			out.Elements = append(out.Elements, el)
		}
		cursor = z
	}
	gap(end)
	return out
}

func timelineRule(p Programme) string {
	return orText(p.Rule, orText(p.Reason, "Channel programming"))
}

func timelineKind(c Channel, p Programme) string {
	if p.Pinned {
		for _, pin := range c.Pins {
			if pin.ID == p.BlockID && pin.Date != "" {
				return "special"
			}
		}
	}
	switch {
	case p.Item.ReelClipID != "":
		return "spot"
	case strings.HasPrefix(p.Item.Slate, "plugin:"):
		return "plugin"
	case p.Item.Slate != "":
		return p.Item.Slate
	case p.Pinned && strings.Contains(p.Rule, "dated special"):
		return "special"
	default:
		return "programme"
	}
}

func timelineCommercial(kind string) bool {
	switch kind {
	case "spot", "break", "back", "stationId":
		return true
	default:
		return false
	}
}

func timelineBreakPoints(p Programme, start, end int64) []BreakPoint {
	origin := p.Start.UnixMilli() - p.sourceOffset.Milliseconds()
	var points []BreakPoint
	include := func(point BreakPoint) {
		at := origin + point.AtMS
		if at >= start && at < end {
			point.AtMS = at - start
			points = append(points, point)
		}
	}
	if len(p.Item.BreakPoints) > 0 {
		for _, point := range p.Item.BreakPoints {
			include(point)
		}
	} else {
		for _, ms := range p.Item.BreakPointsMS {
			include(BreakPoint{AtMS: ms, Source: "chapters"})
		}
	}
	return points
}
