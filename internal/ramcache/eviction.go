package ramcache

import "maps"

// LinkUsenet remembers an external release ID for a resident NZB digest.
// The aliases live as long as the digest's shared RAM entries do.
func (c *Cache) LinkUsenet(id, digest string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.usenetKeys[digest] == 0 {
		return
	}
	aliases := c.usenetAliases[digest]
	if aliases == nil {
		aliases = make(map[string]struct{})
		c.usenetAliases[digest] = aliases
	}
	aliases[id] = struct{}{}
}

// UsenetDigests adds resident content identities matching a release ID.
func (c *Cache) UsenetDigests(id string, dst map[string]bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for digest, aliases := range c.usenetAliases {
		if _, ok := aliases[id]; ok {
			dst[digest] = true
		}
	}
}

// PutUsenet admits an absent segment and reports whether the key was already
// resident. A duplicate or rejected put leaves the current entries and their
// recency intact. Callers serialize changes to aliases with publication.
func (c *Cache) PutUsenet(key Key, value any, size int64, aliases map[string]struct{}) (alreadyResident bool) {
	if c == nil || c.requested.Load() == 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items.Contains(key) {
		return true
	}
	c.refreshBudget()
	cost := size + int64(len(key.ID)) + 256
	if size <= 0 || cost > c.limit-c.reserved || cost > c.growth {
		return false
	}
	c.growth -= cost
	c.store(key, value, size)
	if c.usenetKeys[key.ID] > 0 && c.usenetAliases[key.ID] == nil && len(aliases) > 0 {
		c.usenetAliases[key.ID] = maps.Clone(aliases)
	}
	return false
}

// Evict removes matching entries and reports bytes removed and whether any
// matching entries were protected. A pending file load cannot repopulate a
// cache cleared by this operation.
func (c *Cache) Evict(kind Kind, ids, protected map[string]bool) (freed int64, retained bool) {
	if c == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if kind == Transcode {
		c.epoch++
	}
	before := c.items.Cost()
	if ids != nil && kind != Transcode {
		for id := range ids {
			for key := range c.sourceKeys[id] {
				if key.Kind != kind {
					continue
				}
				if protected[id] {
					retained = true
				} else {
					c.remove(key)
				}
			}
		}
	} else {
		// RemoveFunc permits removing entries while walking the LRU.
		c.items.RemoveFunc(func(key Key, _ entry) bool {
			if key.Kind != kind || (ids != nil && !ids[key.ID]) {
				return false
			}
			if protected[key.ID] {
				retained = true
				return false
			}
			c.unindex(key)
			return true
		})
	}
	return before - c.items.Cost(), retained
}
