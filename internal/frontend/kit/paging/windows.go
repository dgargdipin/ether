package paging

// Window is a page after projection. Scanned counts source items, including
// any that were filtered out. Done reports that the source has ended. An
// empty source page also ends the source.
type Window[T any] struct {
	Items   []T
	Scanned int
	Done    bool
}

// WalkWindows visits bounded windows in source order when compare is nil,
// or merges sources sorted by compare, breaking ties in source order. It
// stops at the first source whose next item cannot be determined within the
// scan budget, or when visit returns false.
func WalkWindows[T any](sources []string, window, maxScanned int, read func(source string, offset, limit int) (Window[T], error), compare func(T, T) int, visit func(T) bool) error {
	type cursor struct {
		offset int
		items  []T
		done   bool
	}
	cursors := make([]cursor, len(sources))
	for prefix := 0; ; {
		best := -1
		for n := prefix; n < len(cursors); n++ {
			c := &cursors[n]
			for len(c.items) == 0 && !c.done && c.offset < maxScanned {
				page, err := read(sources[n], c.offset, min(window, maxScanned-c.offset))
				if err != nil {
					return err
				}
				c.offset += page.Scanned
				c.items, c.done = page.Items, page.Done || page.Scanned == 0
			}
			if len(c.items) == 0 {
				if !c.done {
					return nil
				}
				continue
			}
			if compare == nil {
				prefix, best = n, n
				break
			}
			if best < 0 || compare(c.items[0], cursors[best].items[0]) < 0 {
				best = n
			}
		}
		if best < 0 {
			return nil
		}
		c := &cursors[best]
		if !visit(c.items[0]) {
			return nil
		}
		c.items = c.items[1:]
	}
}

// DistinctPage collects a page after filtering repeated IDs. Skipped items
// still count towards deduplication.
type DistinctPage[K comparable, T any] struct {
	seen  map[K]bool
	skip  int
	limit int
	Items []T
}

// NewDistinctPage creates an empty page with the given offset and size.
func NewDistinctPage[K comparable, T any](skip, limit int) DistinctPage[K, T] {
	return DistinctPage[K, T]{seen: make(map[K]bool), skip: skip, limit: limit}
}

// Add reports whether the item was included in the page.
func (p *DistinctPage[K, T]) Add(key K, item T) bool {
	if p.Full() || p.seen[key] {
		return false
	}
	p.seen[key] = true
	if len(p.seen) <= p.skip {
		return false
	}
	p.Items = append(p.Items, item)
	return true
}

// Full reports whether the page has reached its requested size.
func (p *DistinctPage[K, T]) Full() bool { return len(p.Items) == p.limit }
