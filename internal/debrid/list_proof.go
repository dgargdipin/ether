package debrid

import (
	"strings"
	"time"
)

// noteListing records the hashes, in any state, that an account listing
// asked for at at held. A listing never proves that Ether made an item
// (another app can add the hash after it), but a hash it held was already
// on the account: an add of it is never removed as Ether's own.
func (c *listCache) noteListing(at time.Time, hashes []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if at.Before(c.heldAt) {
		return // an older listing finished after a newer one
	}
	held := make(map[string]struct{}, len(hashes))
	for _, h := range hashes {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			held[h] = struct{}{}
		}
	}
	c.heldAt, c.held = at, held
}

// showedHeld reports whether the last account listing held hash.
func (c *listCache) showedHeld(hash string) bool {
	hash = strings.ToLower(strings.TrimSpace(hash))
	c.mu.Lock()
	defer c.mu.Unlock()
	_, held := c.held[hash]
	return hash != "" && held
}
