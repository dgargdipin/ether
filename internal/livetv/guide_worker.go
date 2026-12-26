package livetv

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// PlacedGuideSnapshot carries immutable guide rows between cluster nodes.
// The serving node still applies the requesting viewer's policy and formats
// the guide in the client's protocol.
type PlacedGuideSnapshot struct {
	From, Until, Built   time.Time
	Raw, Playback, Guide []PlacedGuideProgramme
}

type PlacedGuideProgramme struct {
	Programme
	Enforcement  string
	Title        *core.Title
	HasCatalogue bool
}

func (s *Service) PlacedGuide(ctx context.Context, id string) (PlacedGuideSnapshot, error) {
	if !s.WorkAllowed() {
		return PlacedGuideSnapshot{}, core.ErrNotAvailable
	}
	c, err := s.Channel(ctx, id)
	if err != nil || !c.Enabled || c.Kind != "virtual" {
		return PlacedGuideSnapshot{}, core.ErrNotFound
	}
	if _, err := s.withVirtualGuide(ctx, []Channel{c}); err != nil {
		return PlacedGuideSnapshot{}, err
	}
	s.virtualGuide.mu.RLock()
	entry := s.virtualGuide.entries[id]
	s.virtualGuide.mu.RUnlock()
	if entry == nil {
		return PlacedGuideSnapshot{}, errVirtualGuidePreparing
	}
	wire := PlacedGuideSnapshot{From: entry.from, Until: entry.until, Built: entry.built}
	project := func(ps *compactProgrammes) []PlacedGuideProgramme {
		rows := ps.slice(id, entry.from, entry.until)
		out := make([]PlacedGuideProgramme, len(rows))
		for i, row := range rows {
			programme := PlacedGuideProgramme{Programme: row, Enforcement: row.Item.EnforcementRating}
			if row.policyTag != nil {
				programme.Title, programme.HasCatalogue = row.policyTag.title, row.policyTag.catalog
			}
			out[i] = programme
		}
		return out
	}
	wire.Raw = project(entry.raw)
	if entry.playback != entry.raw {
		wire.Playback = project(entry.playback)
	}
	if entry.guide != entry.playback {
		wire.Guide = project(entry.guide)
	}
	return wire, nil
}

func (wire PlacedGuideSnapshot) cache(c Channel, revision uint64) *virtualGuideSnapshot {
	items := &compactItemTable{}
	project := func(rows []PlacedGuideProgramme) *compactProgrammes {
		ps := make([]Programme, len(rows))
		for i, row := range rows {
			p := row.Programme
			p.Item.EnforcementRating = row.Enforcement
			p.policyTag = &broadcastPolicyTag{
				programme: Programme{Item: Item{Key: p.Item.Key, Rating: p.Item.Rating, EnforcementRating: row.Enforcement, Slate: p.Item.Slate}},
				title:     row.Title, catalog: row.HasCatalogue,
			}
			ps[i] = p
		}
		return compactProgrammeSlice(c.ID, ps, items)
	}
	entry := &virtualGuideSnapshot{
		channel: c, playbackChannel: c, revision: revision,
		built: wire.Built, from: wire.From, until: wire.Until,
	}
	entry.raw = project(wire.Raw)
	entry.playback = entry.raw
	if wire.Playback != nil {
		entry.playback = project(wire.Playback)
	}
	entry.guide = entry.playback
	if wire.Guide != nil {
		entry.guide = project(wire.Guide)
	}
	items.index = nil
	return entry
}
