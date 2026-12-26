package blobcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ImportLegacy moves indexed whole files from a previous node-local cache.
// Publishing aliases and checking the stored bytes precede unlinking the source.
// An interrupted move is safe to repeat, including when another node has
// already imported the same content with different aliases.
func (c *Cache) ImportLegacy(ctx context.Context, dir string) error {
	st, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("invalid legacy cache directory %q", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var failures []error
	// The destination can be nested under the old directory on custom installs.
	dst, err := os.Stat(c.dir)
	if err != nil {
		return err
	}
	if os.SameFile(st, dst) {
		return nil
	}
	for _, d := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := d.Name()
		if !d.IsDir() || sanitizeNamespaceKey(key) != key {
			continue
		}
		if info, e := d.Info(); e != nil {
			return e
		} else if os.SameFile(info, dst) {
			continue
		}
		data, e := root.ReadFile(filepath.Join(key, "index.json"))
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			failures = append(failures, fmt.Errorf("read cache index for %s: %w", key, e))
			continue
		}
		doc, e := decodeIndex(bytes.NewReader(data))
		if e != nil {
			failures = append(failures, fmt.Errorf("invalid cache index for %s: %w", key, e))
			continue
		}
		doc.rebuildAliases()
		ns := c.Namespace(key, Quota{})
		for h, entry := range doc.Blobs {
			if err := ctx.Err(); err != nil {
				return err
			}
			digest, e := ParseRef("blob:" + h)
			if e != nil || h != digest || entry == nil || entry.Size < 0 {
				failures = append(failures, fmt.Errorf("invalid legacy entry in %s", key))
				continue
			}
			keys := make(map[string]int64, len(entry.aliases))
			for k := range entry.aliases {
				keys[k] = doc.KeyCreated[k]
			}
			if e := ns.importFile(ctx, root, filepath.Join(key, h[:2], h), h, entry, keys); e != nil {
				failures = append(failures, fmt.Errorf("import %s/%s: %w", key, h, e))
			}
		}
	}
	return errors.Join(failures...)
}

func (n *Namespace) importFile(ctx context.Context, root *os.Root, path, h string, entry *blobEntry, keys map[string]int64) error {
	st, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() != entry.Size {
		return errors.New("legacy file type or size differs from index")
	}
	src, err := root.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()

	// If there is already a verified destination, avoid a second allocation
	// even when the pool is full. Otherwise the copy verifies the source as
	// it streams, before publication.
	if n.cache.options.Shared {
		if err := n.refreshIndexUnlocked(); err != nil {
			return err
		}
	}
	n.mu.Lock()
	indexed := n.blobs[h] != nil && !n.pendingBlobs[h]
	n.mu.Unlock()
	var verified os.FileInfo
	if indexed {
		verified, err = verifiedBlobTarget(ctx, n.blobPath(h), entry.Size, h)
		if err != nil {
			return err
		}
	}
	if verified != nil {
		if err := verifyBlobBytes(ctx, src, entry.Size, h); err != nil {
			return err
		}
	} else {
		if _, err := n.put(ctx, "", src, entry.Size, h, entry.MIME, nil, entry); err != nil {
			return err
		}
		verified, err = verifiedBlobTarget(ctx, n.blobPath(h), entry.Size, h)
		if err != nil {
			return err
		}
		if verified == nil {
			return errBlobVerification
		}
	}
	if err := src.Close(); err != nil {
		return err
	}

	unlock, err := n.cache.guard(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	n.saveMu.Lock()
	defer n.saveMu.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	currentDest, err := os.Lstat(n.blobPath(h))
	if err != nil {
		return err
	}
	dest := n.blobs[h]
	if !sameFileGeneration(verified, currentDest) || dest == nil || dest.Size != entry.Size {
		return errBlobVerification
	}
	if err := n.mergeAliasesLocked(ctx, dest, keys, entry.Name, entry.Retained); err != nil {
		return err
	}

	current, err := root.Lstat(path)
	if err != nil {
		return err
	}
	if !sameFileGeneration(st, current) {
		return errors.New("source changed during import")
	}
	return root.Remove(path)
}

// AddAliases attaches keys without displacing a readable existing target.
func (n *Namespace) AddAliases(ref Ref, keys []string, displayName ...string) error {
	hash, err := ref.Hash()
	if err != nil {
		return err
	}
	ctx := context.Background()
	unlock, err := n.cache.guard(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	n.saveMu.Lock()
	defer n.saveMu.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	entry := n.blobs[hash]
	if entry == nil {
		return ErrNotFound
	}
	var name string
	if len(displayName) > 0 {
		name = displayName[0]
	}
	freshness := make(map[string]int64, len(keys))
	for _, key := range keys {
		freshness[key] = entry.CreatedAt
	}
	return n.mergeAliasesLocked(ctx, entry, freshness, name, false)
}

// mergeAliasesLocked verifies conflicts before editing the index. Missing,
// damaged and expired targets can be replaced. An imported alias can itself
// be expired under the destination quota, just as after a directory rename.
func (n *Namespace) mergeAliasesLocked(ctx context.Context, entry *blobEntry, keys map[string]int64, name string, retained bool) error {
	if n.pendingBlobs[entry.Hash] {
		return ErrFileInUse
	}
	if n.cache.options.Shared {
		lease, err := n.lease("read", entry.Hash, false)
		if err != nil {
			return err
		}
		defer n.releaseLeaseLocked("read", entry.Hash, lease)
	}
	type aliasState struct {
		hash    string
		created int64
	}
	previous := make(map[string]aliasState)
	now := n.cache.now()
	for key := range keys {
		hash := n.keys[key]
		if key == "" || hash == entry.Hash {
			continue
		}
		if other := n.blobs[hash]; other != nil && (other.Retained || !n.expiredAtLocked(n.keyCreated[key], now)) {
			verified, err := n.verifyOtherLocked(ctx, hash, other.Size)
			if err != nil {
				return err
			}
			if verified != nil {
				continue
			}
		}
		previous[key] = aliasState{hash, n.keyCreated[key]}
	}
	wasDirty, oldName, oldRetained := n.dirty, entry.Name, entry.Retained
	if name != "" && (entry.Name == "" || entry.Name == ".") {
		entry.Name = name
		n.dirty = true
	}
	if retained && !entry.Retained {
		entry.Retained = true
		n.retainedBytes += entry.Size
		n.dirty = true
	}
	for key := range previous {
		n.bindAliasLocked(key, entry)
		if !entry.Retained {
			n.keyCreated[key] = keys[key]
		}
	}
	if err := n.saveIndexLocked(); err != nil {
		for key, state := range previous {
			n.restoreAliasLocked(key, state.hash, state.created)
		}
		if entry.Retained && !oldRetained {
			n.retainedBytes -= entry.Size
		}
		entry.Name, entry.Retained, n.dirty = oldName, oldRetained, wasDirty
		return err
	}
	return nil
}

func (n *Namespace) verifyOtherLocked(ctx context.Context, hash string, size int64) (os.FileInfo, error) {
	if n.pendingBlobs[hash] {
		return nil, nil
	}
	if n.cache.options.Shared {
		lease, err := n.lease("read", hash, false)
		if errors.Is(err, ErrFileInUse) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		defer n.releaseLeaseLocked("read", hash, lease)
	}
	return verifiedBlobTarget(ctx, n.blobPath(hash), size, hash)
}

func (n *Namespace) restoreAliasLocked(key, hash string, created int64) {
	current := n.keys[key]
	if key == "" {
		return
	}
	if previous := n.blobs[hash]; previous != nil {
		n.bindAliasLocked(key, previous)
		n.keyCreated[key] = created
		return
	}
	if entry := n.blobs[current]; entry != nil {
		delete(entry.aliases, key)
	}
	if hash == "" {
		delete(n.keys, key)
		delete(n.keyCreated, key)
	} else {
		n.keys[key] = hash
		n.keyCreated[key] = created
	}
}
