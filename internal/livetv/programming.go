package livetv

import (
	"fmt"
	"slices"
	"sort"
	"time"
)

// calendarBlock is a disjoint interval in the local broadcast day. Specials
// outrank recurring pins; pins outrank dayparts. Saved order breaks ties.
type calendarBlock struct {
	Block
	slot     int
	date     string
	original Block
	pinned   bool
	reel     *ReelSnapshot
}

func baseSegment(c Channel, day time.Time, strips stripPositions) segment {
	var sequences map[string]stripSequence
	if len(c.Sources) > 0 {
		c.Items, sequences = calendarItems(c.Sources, c.Items, c, day, calendarBlock{original: Block{ID: "base", Start: 0, End: 1440}}, strips)
		c.Mode = "sources"
		c.Shuffle = false
		c.MarathonKey = 0
		if len(c.Sources) == 1 && c.Sources[0].Strip {
			c.Align = "half"
			c.Fit = "pad"
		}
	}
	return segment{items: c.Items, strips: sequences, filler: c.Filler, shuffle: c.Shuffle, mode: c.Mode, align: c.Align, fit: c.Fit, repeat: c.RepeatDays, marathon: c.MarathonKey, fallback: c.Fallback, offAir: c.OffAir}
}

func slotOnDay(date string, days []int, day time.Time) bool {
	if date != "" {
		return date == day.Format("2006-01-02")
	}
	return len(days) == 0 || slices.Contains(days, int(day.Weekday()))
}

func slotsOverlap(start, end, otherStart, otherEnd int) bool {
	return start < otherEnd && otherStart < end
}

func pinsOverlap(a, b PinnedSlot) bool {
	if a.Date != b.Date {
		return false // A special may deliberately preempt a recurring pin.
	}
	if a.Date != "" {
		return slotsOverlap(a.Start, a.End, b.Start, b.End)
	}
	return blocksOverlap(Block{Start: a.Start, End: a.End, Days: a.Days}, Block{Start: b.Start, End: b.End, Days: b.Days})
}

func calendarBlocks(c Channel, day time.Time) []calendarBlock {
	var choices []calendarBlock
	for _, dated := range []bool{true, false} {
		for i, p := range c.Pins {
			if (p.Date != "") != dated || !slotOnDay(p.Date, p.Days, day) {
				continue
			}
			label := p.Name + " · pinned slot"
			if dated {
				label = p.Name + " · dated special"
			}
			choices = append(choices, calendarBlock{slot: -i - 1, date: p.Date, Block: Block{ID: p.ID, Name: label, Start: p.Start, End: p.End, Days: p.Days, Items: p.Items, Sources: p.Sources, Mode: p.Mode, RepeatDays: p.RepeatDays, Breaks: p.Breaks}, pinned: true})
		}
	}
	for i, b := range c.Blocks {
		if slotOnDay("", b.Days, day) {
			choices = append(choices, calendarBlock{Block: b, slot: i + 1})
		}
	}
	boundaries := []int{0, 1440}
	for _, b := range choices {
		boundaries = append(boundaries, b.Start, b.End)
	}
	sort.Ints(boundaries)
	var out []calendarBlock
	for i := 1; i < len(boundaries); i++ {
		start, end := boundaries[i-1], boundaries[i]
		if start == end || start < 0 || end > 1440 {
			continue
		}
		for _, b := range choices {
			b.original = b.Block
			if b.Start <= start && b.End >= end {
				if len(out) > 0 && out[len(out)-1].slot == b.slot && out[len(out)-1].End == start {
					out[len(out)-1].End = end
					break
				}
				if b.Breaks != nil {
					b.reel = c.programmingReels[b.Breaks.ReelID]
				}
				b.Start = start
				b.End = end
				out = append(out, b)
				break
			}
		}
	}
	return out
}

// A cursor is local to one calendar slot and one source. The saved calendar
// determines their identity even when weekday masks change the winning spans.
// The slot and nested source path are stable within a programming revision.
type stripPositions map[string]*int

type stripSequence struct {
	items    []Item
	position *int
}

func stripStart(c Channel, src ProgramSource, date string, loc *time.Location) time.Time {
	if date == "" {
		date = src.StartDate
	}
	if start, err := time.Parse("2006-01-02", date); err == nil {
		return start
	}
	return civilDay(c.Epoch, loc)
}

func firstRecurringStripDay(c Channel, loc *time.Location) (first time.Time) {
	var visit func([]ProgramSource)
	visit = func(sources []ProgramSource) {
		for _, source := range sources {
			if source.Strip && len(source.Items) > 0 {
				start := stripStart(c, source, "", loc)
				if first.IsZero() || start.Before(first) {
					first = start
				}
			}
			if source.Kind != "lineup" {
				visit(source.Sources)
			}
		}
	}
	visit(c.Sources)
	for _, b := range c.Blocks {
		visit(b.Sources)
	}
	for _, p := range c.Pins {
		if p.Date == "" {
			visit(p.Sources)
		}
	}
	return first
}

func programmingItems(sources []ProgramSource, fallback []Item, c Channel, day time.Time, b Block) []Item {
	return mixProgramming(sources, fallback, c, day, calendarBlock{original: b}, "", nil, nil)
}

func calendarItems(sources []ProgramSource, fallback []Item, c Channel, day time.Time, b calendarBlock, positions stripPositions) ([]Item, map[string]stripSequence) {
	var sequences map[string]stripSequence
	if positions != nil {
		sequences = make(map[string]stripSequence)
	}
	items := mixProgramming(sources, fallback, c, day, b, "", positions, sequences)
	return items, sequences
}

// mixProgramming orders source slots using saved snapshots. During playout
// each strip slot draws the next episode from its own cursor.
func mixProgramming(sources []ProgramSource, fallback []Item, c Channel, day time.Time, slot calendarBlock, path string, cursors stripPositions, sequences map[string]stripSequence) []Item {
	if len(sources) == 0 {
		return fallback
	}
	b := slot.original
	var parts [][]Item
	var weights []int
	shareTotal := 0
	for _, s := range sources {
		shareTotal += min(max(s.Weight, 1), 100)
	}
	for i := range sources {
		s := &sources[i]
		id := s.ID
		childPath := fmt.Sprintf("%s/%d", path, i)
		var items []Item
		if s.Kind == "lineup" {
			lineup, lineupBlock := *s, b
			if slot.date != "" {
				lineup.StartDate = slot.date
				lineupBlock.Days = nil
			}
			items = lineupDay(lineup, c, day, lineupBlock, float64(min(max(s.Weight, 1), 100))/float64(shareTotal))
		} else if len(s.Sources) > 0 {
			items = mixProgramming(s.Sources, s.Items, c, day, slot, childPath, cursors, sequences)
		} else {
			items = append([]Item(nil), s.Items...)
		}
		if s.Order == "shuffle" {
			items = shuffleItems(items, c.Seed, day.Unix()+int64Hash(s.ID))
		}
		if s.Strip && sequences != nil && len(items) > 0 {
			if id == "" {
				id = childPath
			}
			var position *int
			if !civilDay(day, day.Location()).Before(stripStart(c, *s, slot.date, day.Location())) {
				key := fmt.Sprintf("%d%s", slot.slot, childPath)
				position = cursors[key]
				if position == nil {
					position = new(int)
					cursors[key] = position
				}
			} else {
				position = new(int)
			}
			sequences[id] = stripSequence{items: items, position: position}
		}
		for i := range items {
			if len(s.Sources) == 0 || items[i].SourceID == "" {
				items[i].SourceID = id
			}
		}
		parts = append(parts, items)
		weights = append(weights, min(max(s.Weight, 1), 100))
	}
	// Weighted fair selection gives every non-empty source its configured share
	// even when its pool is smaller. Pool sizes never secretly become weights.
	var out []Item
	positions := make([]int, len(parts))
	total := 0
	for i, p := range parts {
		if len(p) > 0 {
			total += weights[i]
		}
	}
	if total == 0 {
		return nil
	}
	count := 0
	for _, p := range parts {
		count += len(p)
	}
	if count < total {
		count = total
	}
	if count > 10000 {
		count = 10000
	}
	scores := make([]int, len(parts))
	rotation := int(stepHash(c.Seed, day.Unix(), int64Hash(b.ID)) % uint64(len(parts)))
	for n := 0; n < count; n++ {
		chosen := -1
		for offset := 0; offset < len(parts); offset++ {
			i := (offset + rotation) % len(parts)
			if len(parts[i]) == 0 {
				continue
			}
			scores[i] += weights[i]
			if chosen < 0 || scores[i] > scores[chosen] {
				chosen = i
			}
		}
		scores[chosen] -= total
		out = append(out, parts[chosen][positions[chosen]%len(parts[chosen])])
		positions[chosen]++
	}
	return out
}

func broadcastDays(from, to time.Time, days []int) int {
	// Calendar arithmetic, rather than 24-hour division, preserves DST days.
	a := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	b := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)
	n := int(b.Sub(a) / (24 * time.Hour))
	if n <= 0 {
		return 0
	}
	valid := map[int]bool{}
	for _, d := range days {
		valid[d] = true
	}
	if len(days) == 0 {
		return n
	}
	count := (n / 7) * len(valid)
	for i := 0; i < n%7; i++ {
		if valid[(int(from.Weekday())+i)%7] {
			count++
		}
	}
	return count
}

// DaypartPreset supplies editable starting times; saved values are authoritative.
func DaypartPreset(name string) (int, int, error) {
	switch name {
	case "morning":
		return 360, 720, nil
	case "daytime":
		return 720, 1200, nil
	case "prime":
		return 1200, 1380, nil
	case "late":
		return 1380, 1440, nil
	case "overnight":
		return 0, 360, nil
	case "custom", "":
		return 0, 1440, nil
	}
	return 0, 0, fmt.Errorf("unknown daypart preset %q", name)
}

func programmeRule(c Channel, item Item) string {
	if c.programmingBlockID == "" && item.SourceID == "" {
		return ""
	}
	label := orText(c.programmingRule, "Channel loop")
	var find func([]ProgramSource) *ProgramSource
	find = func(sources []ProgramSource) *ProgramSource {
		for i := range sources {
			s := &sources[i]
			if s.ID != "" && s.ID == item.SourceID {
				return s
			}
			if found := find(s.Sources); found != nil {
				return found
			}
		}
		return nil
	}
	var source *ProgramSource
	for _, b := range c.Blocks {
		if b.ID == c.programmingBlockID {
			source = find(b.Sources)
		}
	}
	for _, p := range c.Pins {
		if p.ID == c.programmingBlockID {
			source = find(p.Sources)
		}
	}
	if source == nil {
		source = find(c.Sources)
	}
	if source != nil {
		label += " · " + orText(source.Name, source.Kind)
		if source.Strip {
			label += " in order (strip)"
		} else if source.Order == "shuffle" {
			label += " shuffled"
		} else if source.Kind == "show" {
			label += " in order"
		}
	}
	return label
}

// A block owns its break policy, while the channel owns its shared creative
// identity. Empty style and asset overrides inherit the channel's choices.
func effectiveBlockLook(base, override *ChannelLook) *ChannelLook {
	if override == nil {
		return base
	}
	look := *override
	if base != nil {
		if look.LookID == "" {
			look.LookID = base.LookID
		}
		look.Ident = base.Ident
		look.UpNext = base.UpNext
		if look.Tonight == nil {
			look.Tonight = base.Tonight
		}
		look.OffAir = base.OffAir
		look.Bug = base.Bug
		if look.BeforeBreak == nil && base.BeforeBreak != nil {
			look.BeforeBreak = append([]string(nil), base.BeforeBreak...)
		}
		if look.AfterBreak == nil && base.AfterBreak != nil {
			look.AfterBreak = append([]string(nil), base.AfterBreak...)
		}
		if look.BetweenProgrammes == nil && base.BetweenProgrammes != nil {
			look.BetweenProgrammes = append([]string(nil), base.BetweenProgrammes...)
		}
		assets := map[string]string{}
		for k, v := range base.MomentAssets {
			assets[k] = v
		}
		for k, v := range look.MomentAssets {
			assets[k] = v
		}
		look.MomentAssets = assets
	}
	return &look
}

func (c Channel) reelForItem(item Item) *ReelSnapshot {
	if reel := c.programmingReels[item.ReelID]; reel != nil {
		return reel
	}
	if c.reel != nil && (item.ReelID == "" || item.ReelID == c.reel.ID) {
		return c.reel
	}
	return nil
}
