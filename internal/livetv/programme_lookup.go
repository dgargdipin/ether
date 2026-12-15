package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// ProgrammeByGUID resolves a programme independently of the guide's response
// cap. Imported airings need only their channel and start time for matching.
func (s *Service) ProgrammeByGUID(ctx context.Context, viewer *core.User, guid string, from, until time.Time, channelIDs []string) (Programme, error) {
	if !s.Enabled() {
		return Programme{}, core.ErrNotFound
	}
	ctx, policy, err := s.withPolicy(ctx, viewer)
	if err != nil {
		return Programme{}, err
	}
	channels, err := s.allChannels(ctx)
	if err != nil {
		return Programme{}, err
	}
	matches := func(id string) bool {
		wireID, err := ids.StringGUID(ids.Programme, id)
		return err == nil && wireID == guid
	}
	var found Programme
	consider := func(c Channel, p Programme) error {
		if !s.allowedProgramme(ctx, viewer, c, &p) {
			return nil
		}
		allowed, err := s.filterAllowedChannels(ctx, viewer, policy, []Channel{c})
		if err != nil || len(allowed) == 0 {
			return err
		}
		if found.ID != "" {
			return core.ErrUnauthorized
		}
		found = p
		return nil
	}
	imported := make(map[guideKey][]Channel)
	var virtual []Channel
	for _, c := range channels {
		if (len(channelIDs) != 0 && !slices.Contains(channelIDs, c.ID)) || !s.audienceAllowed(ctx, viewer, c) {
			continue
		}
		if c.Kind == "virtual" {
			virtual = append(virtual, c)
		} else if c.GuideID != "" {
			key := guideKey{guideSource(c), c.GuideID}
			imported[key] = append(imported[key], c)
		}
	}
	if len(imported) > 0 {
		if err := s.matchImportedProgrammes(ctx, imported, from, until, matches, consider); err != nil {
			return Programme{}, err
		}
	}
	// Imported matches don't depend on unrelated virtual schedules being ready.
	if found.ID != "" {
		return found, nil
	}
	if len(virtual) == 0 {
		return Programme{}, core.ErrNotFound
	}
	ctx, err = s.withVirtualGuide(ctx, virtual)
	if err != nil {
		return Programme{}, err
	}
	for _, c := range virtual {
		start, end := from, until
		if c.Personal == nil {
			s.virtualGuide.mu.RLock()
			entry := s.virtualGuide.entries[c.ID]
			s.virtualGuide.mu.RUnlock()
			if entry == nil {
				continue
			}
			start, end = maxTime(start, entry.from), minTime(end, entry.until)
		}
		if !end.After(start) {
			continue
		}
		for _, p := range s.viewerGuide(ctx, s.personalChannel(ctx, c, viewer), start, end) {
			if matches(p.ID) {
				if err := consider(c, p); err != nil {
					return Programme{}, err
				}
			}
		}
	}
	if found.ID == "" {
		return Programme{}, core.ErrNotFound
	}
	return found, nil
}

func (s *Service) matchImportedProgrammes(ctx context.Context, channels map[guideKey][]Channel, from, until time.Time, matches func(string) bool, consider func(Channel, Programme) error) error {
	keys := make([][2]string, 0, len(channels))
	for k := range channels {
		keys = append(keys, [2]string{k.source, k.guide})
	}
	keySet, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT source_id, channel_id, start_ms FROM livetv_programmes
		WHERE (source_id, channel_id) IN (`+guideKeySet(s.o.DB)+`) AND end_ms>? AND start_ms<?`,
		string(keySet), from.UnixMilli(), until.UnixMilli())
	if err != nil {
		return err
	}
	type match struct {
		channel Channel
		key     guideKey
		start   int64
		id      string
	}
	var found []match
	defer rows.Close()
	for rows.Next() {
		var k guideKey
		var start int64
		if err := rows.Scan(&k.source, &k.guide, &start); err != nil {
			return err
		}
		for _, c := range channels[k] {
			id := fmt.Sprintf("%s-%d", c.ID, start)
			if matches(id) {
				found = append(found, match{c, k, start, id})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, m := range found {
		var p Programme
		var raw []byte
		err := s.o.DB.QueryRowContext(ctx, `SELECT data FROM livetv_programmes
			WHERE source_id=? AND channel_id=? AND start_ms=? AND end_ms>?`,
			m.key.source, m.key.guide, m.start, from.UnixMilli()).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue // The guide refreshed between the identity read and detail read.
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return err
		}
		p.ID, p.ChannelID, p.guideArtworkSource = m.id, m.channel.ID, m.key.source
		if err := consider(m.channel, p); err != nil {
			return err
		}
	}
	return nil
}
