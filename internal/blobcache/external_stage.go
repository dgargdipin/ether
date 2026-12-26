package blobcache

import (
	"context"
	"errors"
	"os"
)

// ExternalStage reserves space for an external writer, including any scratch
// space it needs. The writer must stop before writing more than maxBytes and
// close its handles before returning. The caller still owns the partial.
func (p *Partial) ExternalStage(ctx context.Context, maxBytes, scratchBytes int64, write func(string) error) error {
	if p.size != 0 || maxBytes <= 0 || scratchBytes < 0 || maxBytes+scratchBytes < maxBytes {
		return errors.New("blobcache: invalid external stage")
	}
	if err := p.Reserve(ctx, maxBytes+scratchBytes); err != nil {
		return err
	}
	if p.f != nil {
		err := p.f.Close()
		p.f = nil
		if err != nil {
			return err
		}
	}
	path := p.n.partialDataPath(p.id)
	if err := write(path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	p.f = f
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() <= 0 || st.Size() > maxBytes {
		return ErrTooLarge
	}
	p.accountWrite(int(st.Size()), st.Size())
	return nil
}

// Writable reports whether this cache can admit media files. Allocation still
// checks current budget, permissions and the volume guard.
func (c *Cache) Writable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && !c.options.Disabled
}

// RemoveAlias retires a published key without removing bytes still referenced
// by another key. A final alias is kept while readers hold the file so the
// caller can retry after the lease closes.
func (n *Namespace) RemoveAlias(ctx context.Context, key string) (bool, error) {
	unlock, err := n.cache.guard(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	n.mu.Lock()
	entry := n.blobs[n.keys[key]]
	switch {
	case entry == nil:
		n.mu.Unlock()
		return true, nil
	case len(entry.aliases) > 1:
		delete(entry.aliases, key)
		delete(n.keys, key)
		n.dirty = true
	default:
		_, err = n.removeFileLocked(entry.Hash)
	}
	n.mu.Unlock()
	if errors.Is(err, ErrFileInUse) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, n.saveIndex()
}

// ProbeWritable checks that this process can create a staged file on the
// configured volume. Run at initialization, never on a capability read.
func (c *Cache) ProbeWritable() bool {
	if !c.Writable() {
		return false
	}
	if c.options.CheckVolume != nil && c.options.CheckVolume() != nil {
		return false
	}
	f, err := os.CreateTemp(c.dir, ".write-check-")
	if err != nil {
		return false
	}
	closeErr := f.Close()
	return os.Remove(f.Name()) == nil && closeErr == nil
}

// AliasKeys snapshots the published aliases in this namespace. A private
// namespace can use these to reconcile files against its durable owners.
func (n *Namespace) AliasKeys(ctx context.Context) ([]string, error) {
	unlock, err := n.cache.guard(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	keys := make([]string, 0, len(n.keys))
	for key := range n.keys {
		keys = append(keys, key)
	}
	return keys, nil
}
