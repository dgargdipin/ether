package cachefill

import (
	"bytes"
	"math"
	"slices"
	"sort"

	"github.com/braedonsaunders/ether/internal/core"
)

// A title reserves a slot. A release reserves disk space for the union of its
// titles' opening ranges: all ranges start at zero, so the largest wins.
type shelfRelease struct {
	stored   int64
	items    map[core.RatingKey]Item
	verified map[slotProof]bool
}

type shelfSnapshot map[string]*shelfRelease

func (m *Manager) shelfSnapshot(items []Item) shelfSnapshot {
	s := make(shelfSnapshot)
	for _, it := range items {
		s.add(it, m.deps.Cache.ReleaseBytes)
	}
	return s
}

func (s shelfSnapshot) add(it Item, stored func(string) int64) {
	if it.ReleaseID == "" {
		return
	}
	r := s[it.ReleaseID]
	if r == nil {
		r = &shelfRelease{stored: stored(it.ReleaseID), items: make(map[core.RatingKey]Item)}
		s[it.ReleaseID] = r
	}
	r.items[it.Key] = it
}

func (s shelfSnapshot) remove(it Item) {
	if r := s[it.ReleaseID]; r != nil {
		delete(r.items, it.Key)
	}
}

func (s shelfSnapshot) usage() (allocated int64, titles int) {
	for _, r := range s {
		if len(r.items) == 0 {
			continue
		}
		titles += len(r.items)
		charge := r.stored
		for _, it := range r.items {
			charge = max(charge, it.Size)
		}
		allocated += min(charge, math.MaxInt64-allocated)
	}
	return allocated, titles
}

type slotPeeker interface {
	Peek(string, int, int) ([]byte, int64, bool)
}

func (m *Manager) slotPresent(id string, slot core.DurableSlot) bool {
	if c, ok := m.deps.Cache.(slotPeeker); ok {
		tag, size, exists := c.Peek(id, slot.Index, len(slot.Tag))
		return exists && (slot.Size == 0 || slot.Size == size) && bytes.Equal(tag, slot.Tag)
	}
	if c, ok := m.deps.Cache.(interface{ Has(string, int) bool }); ok && len(slot.Tag) == 0 {
		return c.Has(id, slot.Index)
	}
	return false
}

type slotProof struct {
	index int
	size  int64
	tag   string
}

func (m *Manager) retained(it Item, release *shelfRelease) bool {
	if !it.Complete || len(it.Slots) == 0 {
		return false
	}
	for _, slot := range it.Slots {
		present := false
		if release == nil {
			present = m.slotPresent(it.ReleaseID, slot)
		} else {
			if release.verified == nil {
				release.verified = make(map[slotProof]bool)
			}
			key := slotProof{index: slot.Index, size: slot.Size, tag: string(slot.Tag)}
			var checked bool
			present, checked = release.verified[key]
			if !checked {
				present = m.slotPresent(it.ReleaseID, slot)
				release.verified[key] = present
			}
		}
		if !present {
			return false
		}
	}
	return true
}

// victims checks a provisional reservation before the resolver names a source.
func (m *Manager) victims(key core.RatingKey, reservation, limit int64, maxTitles int, ranks map[core.RatingKey]int) ([]Item, error) {
	return m.shelfVictims(Item{Key: key, Size: reservation}, limit, maxTitles, ranks)
}

func (m *Manager) shelfVictims(next Item, limit int64, maxTitles int, ranks map[core.RatingKey]int) ([]Item, error) {
	_, items := m.localSnapshot()
	shelf := m.shelfSnapshot(items)
	rank := func(k core.RatingKey) int {
		if n, ok := ranks[k]; ok {
			return n
		}
		return len(ranks) + 1
	}
	var victims []Item
	for _, it := range items {
		if it.ReleaseID == "" {
			continue
		}
		if it.Key == next.Key {
			shelf.remove(it)
		} else if rank(it.Key) > rank(next.Key) {
			victims = append(victims, it)
		}
	}
	var provisional int64
	var titleSlot int
	if next.ReleaseID == "" {
		provisional, titleSlot = next.Size, 1
	} else {
		shelf.add(next, m.deps.Cache.ReleaseBytes)
	}
	sort.Slice(victims, func(i, j int) bool { return rank(victims[i].Key) > rank(victims[j].Key) })
	for need := 0; ; need++ {
		allocated, count := shelf.usage()
		if provisional <= limit-allocated && count+titleSlot <= maxTitles {
			return victims[:need], nil
		}
		if need == len(victims) {
			return nil, roomError{need: next.Size}
		}
		shelf.remove(victims[need])
	}
}

func (m *Manager) unpinUnused(id string) error {
	if id == "" {
		return nil
	}
	_, items := m.localSnapshot()
	for _, it := range items {
		if it.ReleaseID == id {
			return nil
		}
	}
	return m.pin(id, false)
}

func (m *Manager) reconcilePins() error {
	_, items := m.localSnapshot()
	wanted := make(map[string]bool)
	for _, it := range items {
		if it.ReleaseID != "" {
			wanted[it.ReleaseID] = true
		}
	}
	pins := m.deps.Cache.Pins()
	for id := range wanted {
		if !slices.Contains(pins[id], pinReason) {
			if err := m.pin(id, true); err != nil {
				return err
			}
		}
	}
	for id, reasons := range pins {
		if !wanted[id] && slices.Contains(reasons, pinReason) {
			if err := m.pin(id, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) replaceItem(previous, it Item) error {
	m.mu.Lock()
	m.items[it.Key] = it
	m.mu.Unlock()
	if err := m.save(); err != nil {
		m.mu.Lock()
		if previous.Key == 0 {
			delete(m.items, it.Key)
		} else {
			m.items[it.Key] = previous
		}
		m.mu.Unlock()
		return err
	}
	if previous.ReleaseID != it.ReleaseID {
		return m.unpinUnused(previous.ReleaseID)
	}
	return nil
}
