// Package liveguide provides shared guide window collection for IPTV frontends.
package liveguide

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// AiringKey identifies a programme across overlapping reads.
type AiringKey struct {
	channel, id, title string
	start, end         int64
}

// Key returns the identity of a guide airing.
func Key(p frontend.LiveProgramme) AiringKey {
	return AiringKey{p.ChannelID, p.ID, p.Title, p.Start.UnixNano(), p.End.UnixNano()}
}

// Collect divides capped responses until each subquery is complete. A
// programme crossing a time split is returned only once.
func Collect(ctx context.Context, viewer *frontend.Viewer, query frontend.LiveGuideQuery, read func(context.Context, *frontend.Viewer, frontend.LiveGuideQuery) ([]frontend.LiveProgramme, error)) ([]frontend.LiveProgramme, error) {
	if len(query.Channels) == 0 {
		return nil, nil
	}
	seen := make(map[AiringKey]bool)
	var result []frontend.LiveProgramme
	var collect func(frontend.LiveGuideQuery) error
	collect = func(q frontend.LiveGuideQuery) error {
		page, err := read(ctx, viewer, q)
		if err != nil {
			return err
		}
		if len(page) >= q.Limit {
			left, right := q, q
			if len(q.Channels) > 1 {
				middle := len(q.Channels) / 2
				left.Channels, right.Channels = q.Channels[:middle], q.Channels[middle:]
			} else {
				if q.Until.Sub(q.From) <= time.Second {
					return errors.New("guide result exceeds capacity")
				}
				middle := q.From.Add(q.Until.Sub(q.From) / 2)
				left.Until, right.From = middle, middle
			}
			if err := collect(left); err != nil {
				return err
			}
			return collect(right)
		}
		for _, p := range page {
			key := Key(p)
			if !seen[key] {
				seen[key] = true
				result = append(result, p)
			}
		}
		return nil
	}
	if err := collect(query); err != nil {
		return nil, err
	}
	return result, nil
}

// WithHistory returns upcoming airings first in the capacity budget and
// fills the remaining capacity with the newest completed airings.
func WithHistory(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, channel string, from, now, until time.Time, limit int, read func(context.Context, *frontend.Viewer, frontend.LiveGuideQuery) ([]frontend.LiveProgramme, error)) ([]frontend.LiveProgramme, error) {
	query := frontend.LiveGuideQuery{Device: device, Channels: []string{channel}, From: now, Until: until, Limit: limit}
	recent, err := read(ctx, viewer, query)
	if err != nil {
		return nil, err
	}
	valid := func(p frontend.LiveProgramme) bool {
		return p.ChannelID == channel && p.End.After(p.Start)
	}
	var rows []frontend.LiveProgramme
	seen := make(map[AiringKey]bool)
	add := func(dst []frontend.LiveProgramme, p frontend.LiveProgramme) []frontend.LiveProgramme {
		key := Key(p)
		if !seen[key] {
			seen[key] = true
			dst = append(dst, p)
		}
		return dst
	}
	for _, p := range recent {
		if valid(p) && p.End.After(now) && p.Start.Before(until) {
			rows = add(rows, p)
		}
	}
	chronological := func(a, b frontend.LiveProgramme) int { return a.Start.Compare(b.Start) }
	slices.SortStableFunc(rows, chronological)
	rows = rows[:min(len(rows), limit)]

	// Read history from newest to oldest. A crossing airing may start before
	// this chunk, so stop only when older chunks cannot displace the cutoff.
	remaining := limit - len(rows)
	var history []frontend.LiveProgramme
	for end := now; remaining > 0 && end.After(from); {
		query.From, query.Until = end.Add(-frontend.MaxLiveGuideSpan), end
		if query.From.Before(from) {
			query.From = from
		}
		page, err := Collect(ctx, viewer, query, read)
		if err != nil {
			return nil, err
		}
		for _, p := range page {
			if valid(p) && !p.End.After(now) && p.End.After(query.From) && p.Start.Before(end) {
				history = add(history, p)
			}
		}
		slices.SortStableFunc(history, chronological)
		if len(history) >= remaining {
			history = slices.Clone(history[len(history)-remaining:])
			if !history[0].Start.Before(query.From) {
				break
			}
		}
		end = query.From
	}
	rows = append(rows, history...)
	slices.SortStableFunc(rows, chronological)
	return rows, nil
}

// ReadLineup reads the guide in channel batches with a per-channel limit.
func ReadLineup(ctx context.Context, live frontend.LiveTV, viewer *frontend.Viewer, device frontend.Device, from, until time.Time) ([]frontend.LiveChannel, []frontend.LiveProgramme, error) {
	cs, err := live.Channels(ctx, viewer)
	if err != nil {
		return nil, nil, err
	}
	var ps []frontend.LiveProgramme
	for start := 0; start < len(cs); start += frontend.MaxLiveGuideExportChannels {
		batch := cs[start:min(start+frontend.MaxLiveGuideExportChannels, len(cs))]
		ids := make([]string, len(batch))
		for j, c := range batch {
			ids[j] = c.ID
		}
		rows, err := live.Guide(ctx, viewer, frontend.LiveGuideQuery{
			Device: device, Channels: ids, From: from, Until: until, Limit: 10000, PerChannelLimit: true,
		})
		if err != nil {
			return nil, nil, err
		}
		ps = append(ps, rows...)
	}
	return cs, ps, nil
}
