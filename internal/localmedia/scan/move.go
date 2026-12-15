package scan

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
)

// moveBuffer pairs Added with Missing entries across directories in O(1)
// amortized time. It is a bounded FIFO window: when full, the globally
// oldest unpaired entry is flushed as a plain Added or Missing, so memory
// stays flat on huge reshuffles.
type moveBuffer struct {
	capacity      int
	nextID        uint64
	queue         []uint64
	head          int
	slots         map[uint64]moveSlot
	addedByKey    map[FileKey][]uint64
	missingByKey  map[FileKey][]uint64
	addedByFall   map[fallbackKey][]uint64
	missingByFall map[fallbackKey][]uint64
	missingCount  int
}

type moveSlot struct {
	op    Op // Added or Missing
	entry Entry
}

func newMoveBuffer(capacity int) *moveBuffer {
	return &moveBuffer{
		capacity:      capacity,
		slots:         make(map[uint64]moveSlot),
		addedByKey:    make(map[FileKey][]uint64),
		missingByKey:  make(map[FileKey][]uint64),
		addedByFall:   make(map[fallbackKey][]uint64),
		missingByFall: make(map[fallbackKey][]uint64),
	}
}

type fallbackKey struct {
	kind Kind
	size int64
	mod  int64 // UnixNano: timezone-independent comparison
	base string
}

func fallKey(e Entry) fallbackKey {
	return fallbackKey{
		kind: e.Kind,
		size: e.Size,
		mod:  e.ModTime.UnixNano(),
		base: fold(path.Base(e.RelPath)),
	}
}

// pairMoves pairs entries from one directory in O(N) time, emitting Moved
// changes via emit, and returns the unpaired remainders.
func pairMoves(added, missing []Entry, emit func(Change)) ([]Entry, []Entry) {
	if len(added) == 0 || len(missing) == 0 {
		return added, missing
	}
	byKey := make(map[FileKey][]int)
	byFall := make(map[fallbackKey][]int)
	for i, m := range missing {
		if !m.Key.IsZero() {
			byKey[m.Key] = append(byKey[m.Key], i)
		} else {
			fk := fallKey(m)
			byFall[fk] = append(byFall[fk], i)
		}
	}
	used := make([]bool, len(missing))
	var restAdded []Entry
	for _, a := range added {
		matched := -1
		if !a.Key.IsZero() {
			if list := byKey[a.Key]; len(list) > 0 {
				matched = list[0]
				byKey[a.Key] = list[1:]
			}
		} else {
			fk := fallKey(a)
			if list := byFall[fk]; len(list) > 0 {
				matched = list[0]
				byFall[fk] = list[1:]
			}
		}
		if matched >= 0 {
			used[matched] = true
			emit(Change{Op: Moved, Entry: a, FromRelPath: missing[matched].RelPath})
		} else {
			restAdded = append(restAdded, a)
		}
	}
	var restMissing []Entry
	for i, m := range missing {
		if !used[i] {
			restMissing = append(restMissing, m)
		}
	}
	return restAdded, restMissing
}

func (b *moveBuffer) hasMissing() bool { return b.missingCount > 0 }

func (b *moveBuffer) clear() {
	b.queue = nil
	b.head = 0
	clear(b.slots)
	clear(b.addedByKey)
	clear(b.missingByKey)
	clear(b.addedByFall)
	clear(b.missingByFall)
	b.missingCount = 0
}

func (b *moveBuffer) popAliveByKey(m map[FileKey][]uint64, k FileKey) (moveSlot, bool) {
	list := m[k]
	for len(list) > 0 {
		id := list[0]
		list = list[1:]
		if slot, ok := b.slots[id]; ok {
			if len(list) == 0 {
				delete(m, k)
			} else {
				m[k] = list
			}
			delete(b.slots, id)
			if slot.op == Missing {
				b.missingCount--
			}
			return slot, true
		}
	}
	delete(m, k)
	return moveSlot{}, false
}

func (b *moveBuffer) popAliveByFall(m map[fallbackKey][]uint64, k fallbackKey) (moveSlot, bool) {
	list := m[k]
	for len(list) > 0 {
		id := list[0]
		list = list[1:]
		if slot, ok := b.slots[id]; ok {
			if len(list) == 0 {
				delete(m, k)
			} else {
				m[k] = list
			}
			delete(b.slots, id)
			if slot.op == Missing {
				b.missingCount--
			}
			return slot, true
		}
	}
	delete(m, k)
	return moveSlot{}, false
}

func (b *moveBuffer) addAdded(e Entry) []Change {
	if !e.Key.IsZero() {
		if m, ok := b.popAliveByKey(b.missingByKey, e.Key); ok {
			return []Change{{Op: Moved, Entry: e, FromRelPath: m.entry.RelPath}}
		}
	} else {
		if m, ok := b.popAliveByFall(b.missingByFall, fallKey(e)); ok {
			return []Change{{Op: Moved, Entry: e, FromRelPath: m.entry.RelPath}}
		}
	}
	b.push(Added, e)
	return b.spill()
}

func (b *moveBuffer) addMissing(e Entry) []Change {
	if !e.Key.IsZero() {
		if a, ok := b.popAliveByKey(b.addedByKey, e.Key); ok {
			return []Change{{Op: Moved, Entry: a.entry, FromRelPath: e.RelPath}}
		}
	} else {
		if a, ok := b.popAliveByFall(b.addedByFall, fallKey(e)); ok {
			return []Change{{Op: Moved, Entry: a.entry, FromRelPath: e.RelPath}}
		}
	}
	b.push(Missing, e)
	return b.spill()
}

func (b *moveBuffer) push(op Op, e Entry) {
	b.nextID++
	id := b.nextID
	b.slots[id] = moveSlot{op: op, entry: e}
	b.queue = append(b.queue, id)
	if op == Missing {
		b.missingCount++
		if !e.Key.IsZero() {
			b.missingByKey[e.Key] = append(b.missingByKey[e.Key], id)
		} else {
			fk := fallKey(e)
			b.missingByFall[fk] = append(b.missingByFall[fk], id)
		}
	} else {
		if !e.Key.IsZero() {
			b.addedByKey[e.Key] = append(b.addedByKey[e.Key], id)
		} else {
			fk := fallKey(e)
			b.addedByFall[fk] = append(b.addedByFall[fk], id)
		}
	}
}

func (b *moveBuffer) removeIndexID(op Op, e Entry, id uint64) {
	if !e.Key.IsZero() {
		m := b.addedByKey
		if op == Missing {
			m = b.missingByKey
		}
		list := m[e.Key]
		for len(list) > 0 && (list[0] == id || b.slots[list[0]].entry.RelPath == "" && list[0] != id) {
			if _, ok := b.slots[list[0]]; !ok {
				list = list[1:]
				continue
			}
			break
		}
		if len(list) == 0 {
			delete(m, e.Key)
		} else {
			m[e.Key] = list
		}
		return
	}
	fk := fallKey(e)
	m := b.addedByFall
	if op == Missing {
		m = b.missingByFall
	}
	list := m[fk]
	for len(list) > 0 {
		if _, ok := b.slots[list[0]]; !ok {
			list = list[1:]
			continue
		}
		break
	}
	if len(list) == 0 {
		delete(m, fk)
	} else {
		m[fk] = list
	}
}

func (b *moveBuffer) spill() []Change {
	var out []Change
	for len(b.slots) > b.capacity && b.head < len(b.queue) {
		id := b.queue[b.head]
		b.head++
		slot, ok := b.slots[id]
		if !ok {
			continue
		}
		delete(b.slots, id)
		if slot.op == Missing {
			b.missingCount--
		}
		b.removeIndexID(slot.op, slot.entry, id)
		out = append(out, Change{Op: slot.op, Entry: slot.entry})
	}
	if b.head >= 1024 && b.head*2 >= len(b.queue) {
		remaining := len(b.queue) - b.head
		copy(b.queue, b.queue[b.head:])
		b.queue = b.queue[:remaining]
		b.head = 0
	}
	return out
}

func (b *moveBuffer) drain() []Change {
	var out []Change
	for i := b.head; i < len(b.queue); i++ {
		id := b.queue[i]
		if slot, ok := b.slots[id]; ok {
			out = append(out, Change{Op: slot.op, Entry: slot.entry})
		}
	}
	b.clear()
	return out
}

// moveIdentityState optionally provides a bounded lookup across directories.
// Ambiguous keys (multiple recorded hardlinks) have no unique prior entry.
type moveIdentityState interface {
	FileByKey(rootID string, key FileKey) (Entry, bool, error)
}

// reconcileDirectory pairs the old and new identities, including both sides
// of occupied-path changes, before classifying the remaining replacements.
func (run *scanRun) reconcileDirectory(ctx context.Context, changed, missing []Entry, prior map[string]Entry) error {
	var candidates []Entry
	displaced := make(map[string]bool)
	for _, e := range changed {
		p, exists := prior[e.RelPath]
		replaced := exists && p.Key.ReplacedBy(e.Key) && !e.rekeys(p)
		if !exists || replaced {
			candidates = append(candidates, e)
		}
		if replaced {
			displaced[p.RelPath] = true
			missing = append(missing, p)
		}
	}
	var moves []Change
	movedTo := make(map[string]bool)
	paired := func(c Change) {
		moves = append(moves, c)
		movedTo[c.Entry.RelPath] = true
	}
	left, missing := pairMoves(candidates, missing, paired)
	if state, ok := run.s.State.(moveIdentityState); ok {
		used := make(map[string]bool)
		for _, move := range moves {
			used[move.FromRelPath] = true
		}
		for _, e := range left {
			if movedTo[e.RelPath] || e.Key.IsZero() {
				continue
			}
			chain, err := run.indexedMoves(state, e, used, movedTo, prior)
			if err != nil {
				return err
			}
			for _, move := range chain {
				paired(move)
				used[move.FromRelPath] = true
			}
		}
		missing = slices.DeleteFunc(missing, func(e Entry) bool { return used[e.RelPath] })
	}
	// Keep a permutation together even when it crosses a scanner batch boundary.
	run.batch = append(run.batch, moves...)
	run.sum.Changes += int64(len(moves))
	if len(moves) > 0 && len(run.batch) >= run.s.batchSize() {
		if err := run.flush(ctx); err != nil {
			return err
		}
	}
	for _, e := range changed {
		if movedTo[e.RelPath] {
			continue
		}
		if p, exists := prior[e.RelPath]; exists {
			if err := run.emit(ctx, Change{Op: Modified, Entry: e, VolumeOnly: e.volumeOnlyChangeFrom(p)}); err != nil {
				return err
			}
			continue
		}
		for _, c := range run.moves.addAdded(e) {
			if err := run.emit(ctx, c); err != nil {
				return err
			}
		}
	}
	for _, e := range missing {
		if !displaced[e.RelPath] {
			if err := run.movesMissing(ctx, e); err != nil {
				return err
			}
		}
	}
	return nil
}

// indexedMoves follows the recorded paths for stable identities. A vacant
// former path is a move; a closed permutation covers swaps between folders.
// A still-present identity is a hardlink or an inconclusive observation.
func (run *scanRun) indexedMoves(state moveIdentityState, first Entry, used, movedTo map[string]bool, prior map[string]Entry) ([]Change, error) {
	var chain []Change
	e := first
	visited := map[string]bool{first.RelPath: true}
	for len(chain) < run.moves.capacity {
		old, ok, err := state.FileByKey(run.root.ID, e.Key)
		if err != nil {
			return nil, err
		}
		if !ok || old.RelPath == e.RelPath || used[old.RelPath] || movedTo[old.RelPath] {
			return nil, nil
		}
		chain = append(chain, Change{Op: Moved, Entry: e, FromRelPath: old.RelPath})
		if old.RelPath == first.RelPath {
			return chain, nil
		}
		if visited[old.RelPath] {
			return nil, nil
		}
		visited[old.RelPath] = true

		diskRel := old.DiskRelPath
		if diskRel == "" {
			diskRel = old.RelPath
		}
		full := filepath.Join(run.root.Path, filepath.FromSlash(diskRel))
		resolved, err := run.links.Resolve(full)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrLinkOutside) && absentPath(full) {
			return chain, nil
		}
		if err != nil {
			return nil, nil
		}
		// Changes already in this directory participate through pairMoves.
		// Elsewhere, only follow observed, settled paths of the same kind.
		if _, local := prior[old.RelPath]; local {
			return nil, nil
		}
		if run.ignoresFor(slashClean(path.Dir(old.RelPath)), slashClean(path.Dir(diskRel))).ignored(old.RelPath, old.Kind == Disc) {
			return nil, nil
		}
		e, err = run.entryFor(old.RelPath, diskRel, resolved, old.Kind)
		if err != nil || !old.Key.ReplacedBy(e.Key) || e.rekeys(old) || !run.settled(e) {
			return nil, nil
		}
	}
	return nil, nil
}

func absentPath(full string) bool {
	_, err := os.Lstat(full)
	return errors.Is(err, fs.ErrNotExist)
}
