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
	return n.putUnified(ctx, key, r, size, "", "", true)
}

// RemoveRetained releases a retained object once its owner no longer refers to it.
func (n *Namespace) RemoveRetained(ctx context.Context, ref Ref) error {
	hash, err := ref.Hash()
	if err != nil {
		return err
	}
	unlock, err := n.cache.guard(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	n.mu.Lock()
	_, err = n.removeFile(hash, true)
	n.mu.Unlock()
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return n.saveIndex()
}
