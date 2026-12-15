package blobcache

import (
	"context"
	"errors"
	"io"
)

// PutRetained admits durable viewer data through the shared media budget.
// Retained blobs count against capacity but are excluded from cache eviction.
func (n *Namespace) PutRetained(ctx context.Context, key string, r io.Reader, size int64) (Ref, error) {
	if !n.cache.options.Unified || n.cache.options.Disabled || size <= 0 || key == "" {
		return "", ErrTooLarge
	}
	return n.putUnified(ctx, key, r, size, "", "", true, nil, nil)
}

// RemoveRetained releases a retained object once its owner no longer refers to it.
func (n *Namespace) RemoveRetained(ctx context.Context, ref Ref) error {
	hash, err := ref.Hash()
	if err != nil {
		return err
	}
	return n.removeRetained(ctx, hash, "")
}

// RetainedNamespace opens a namespace without masking storage failures.
func (c *Cache) RetainedNamespace(library string) (*Namespace, error) {
	return c.namespace(library, Quota{})
}

// OpenRetainedByKey resolves and opens a retained file under the volume lock.
// ErrNotFound means the key or file is missing.
func (n *Namespace) OpenRetainedByKey(ctx context.Context, key string) (ByteSource, error) {
	unlock, err := n.cache.guard(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	n.mu.Lock()
	hash := n.keys[key]
	entry := n.blobs[hash]
	n.mu.Unlock()
	if entry == nil || !entry.Retained {
		return nil, ErrNotFound
	}
	return n.openGuarded(Ref("blob:"+hash), false)
}

// RemoveRetainedByKey releases a retained file, including one whose index is still
// present after its file was removed. Storage failures leave cleanup retryable.
func (n *Namespace) RemoveRetainedByKey(ctx context.Context, key string) error {
	return n.removeRetained(ctx, "", key)
}

func (n *Namespace) removeRetained(ctx context.Context, hash, key string) error {
	unlock, err := n.cache.guard(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	n.mu.Lock()
	if hash == "" {
		hash = n.keys[key]
	}
	_, err = n.removeFile(hash, true)
	n.mu.Unlock()
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	// A previous unlink can have succeeded before its index write failed.
	return n.saveIndex()
}
