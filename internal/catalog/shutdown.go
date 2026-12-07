package catalog

// beginBackground admits detached work while the catalogue still owns access
// to its database. The caller must call background.Done after all store use.
func (c *Catalog) beginBackground() bool {
	c.backgroundMu.Lock()
	defer c.backgroundMu.Unlock()
	if c.closed {
		return false
	}
	c.background.Add(1)
	return true
}

// Close waits for detached catalogue work to release the caller-owned store.
// The caller first cancels and joins the catalogue's periodic workers.
func (c *Catalog) Close() {
	c.backgroundMu.Lock()
	c.closed = true
	c.backgroundMu.Unlock()
	c.background.Wait()
}
