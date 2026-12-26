package blobcache

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/segcache"
)

type evictionKey struct {
	ns      *Namespace
	id      string
	partial bool
}

type pendingUnlink struct {
	evictionKey
	lease       *os.File
	partialLock chan struct{}
	unlinked    bool
}

type evictionPass struct {
	cache   *Cache
	staging *os.File
	pending []pendingUnlink
	skip    map[evictionKey]bool
}

func (c *Cache) runEvictionPasses(ctx context.Context, fullErr error, admit func(*evictionPass) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	pass := evictionPass{cache: c}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		skipBefore := len(pass.skip)
		err := admit(&pass)
		if len(pass.pending) == 0 {
			if errors.Is(err, segcache.ErrFileUnlinkPending) {
				return fullErr
			}
			return err
		}
		freed, finishErr := pass.finish()
		if finishErr != nil {
			return finishErr
		}
		if err == nil {
			return nil
		}
		if !errors.Is(err, segcache.ErrFileUnlinkPending) {
			return err
		}
		if freed <= 0 && len(pass.skip) == skipBefore {
			return fullErr
		}
	}
}

func (p *evictionPass) fileCandidates() ([]segcache.FileCandidate, error) {
	return p.fileCandidatesExcept(nil, "")
}

// Selection reserves the victim, leaving its bytes charged until unlink
// succeeds. On shared mounts the old index and partial bodies also preserve
// the charge for other processes while the volume lock is dropped.
func (p *evictionPass) fileCandidatesExcept(protect *Namespace, digest string) ([]segcache.FileCandidate, error) {
	var candidates []segcache.FileCandidate
	for _, n := range p.cache.listNamespaces() {
		n.mu.Lock()
		busy := n.busyReadersLocked()
		for h, e := range n.blobs {
			key := evictionKey{ns: n, id: h}
			if p.skip[key] || n.pendingBlobs[h] || (n == protect && (digest == "" || h == digest)) ||
				fileDisposition(e, busy[h]) != fileIdle || e.Size == 0 {
				continue
			}
			candidates = append(candidates, p.candidate(key, e.LastOpen))
		}
		for id, pe := range n.partials {
			key := evictionKey{ns: n, id: id, partial: true}
			if p.skip[key] || pe.Size == 0 || n.partialDispositionLocked(id) != fileIdle {
				continue
			}
			candidates = append(candidates, p.candidate(key, pe.UpdatedAt))
		}
		n.mu.Unlock()
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].LastUsed.Before(candidates[j].LastUsed) })
	return candidates, nil
}

func (p *evictionPass) candidate(key evictionKey, lastUsed int64) segcache.FileCandidate {
	return segcache.FileCandidate{
		LastUsed: time.Unix(0, lastUsed),
		Deferred: true,
		Evict: func() (int64, error) {
			n := key.ns
			n.mu.Lock()
			defer n.mu.Unlock()
			unlink := pendingUnlink{evictionKey: key}
			var kind string
			var size int64
			if key.partial {
				entry := n.partials[key.id]
				if entry == nil || n.partialLocks[key.id] != nil {
					return 0, nil
				}
				kind, size = "write", entry.Size
			} else {
				entry := n.blobs[key.id]
				if entry == nil || entry.Retained || n.pendingBlobs[key.id] || n.openCounts[key.id] > 0 {
					return 0, nil
				}
				kind, size = "read", entry.Size
			}
			if n.cache.options.Shared {
				lease, err := n.lease(kind, key.id, true)
				if errors.Is(err, ErrFileInUse) {
					return 0, nil
				}
				if err != nil {
					return 0, err
				}
				if err := p.protectIdleUsage(); err != nil {
					lease.Close()
					return 0, err
				}
				unlink.lease = lease
			}
			if key.partial {
				unlink.partialLock = make(chan struct{})
				n.partialLocks[key.id] = unlink.partialLock
			} else {
				if n.pendingBlobs == nil {
					n.pendingBlobs = make(map[string]bool)
				}
				n.pendingBlobs[key.id] = true
			}
			p.pending = append(p.pending, unlink)
			return size, nil
		},
	}
}

// As with an active upload, another node must not snapshot usage while
// partial files can disappear outside the volume lock.
func (p *evictionPass) protectIdleUsage() error {
	if p.staging != nil {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(p.cache.dir, ".staging.lock"), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	ok, err := tryFileLock(f, false)
	if err != nil || !ok {
		f.Close()
		if err == nil {
			err = ErrFileInUse
		}
		return err
	}
	p.staging = f
	return nil
}

func (p *evictionPass) finish() (int64, error) {
	var freed int64
	var failed error
	if check := p.cache.options.CheckVolume; check != nil {
		failed = check()
	}
	for i := range p.pending {
		if failed != nil {
			break
		}
		u := &p.pending[i]
		n := u.ns
		path := n.blobPath(u.id)
		if u.partial {
			path = n.partialDataPath(u.id)
		}
		err := os.Remove(path)
		u.unlinked = err == nil || os.IsNotExist(err)
		if u.partial && u.unlinked {
			_ = os.Remove(n.partialMetaPath(u.id))
		}
		if !u.unlinked {
			if u.partial {
				if p.skip == nil {
					p.skip = make(map[evictionKey]bool)
				}
				p.skip[u.evictionKey] = true
			} else {
				failed = err
			}
		}
	}

	// Merge successful removes with any changes made while unlink ran. The
	// per-file leases remain held through the batched index replacements.
	unlock, lockErr := p.cache.lockPool(context.Background())
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	if p.staging != nil {
		defer func() {
			p.staging.Close()
			p.staging = nil
		}()
	}
	priorSizes := make([]int64, len(p.pending))
	if lockErr == nil && p.cache.options.Shared {
		for i, u := range p.pending {
			if u.unlinked && !u.partial {
				u.ns.mu.Lock()
				if e := u.ns.blobs[u.id]; e != nil {
					priorSizes[i] = e.Size
				}
				u.ns.mu.Unlock()
			}
		}
	}
	changed := make(map[*Namespace]bool)
	reconciled := make(map[*Namespace]error)

	for i, u := range p.pending {
		n := u.ns
		canDrop := u.unlinked && lockErr == nil
		if canDrop && !u.partial && p.cache.options.Shared {
			err, ok := reconciled[n]
			if !ok {
				err = n.refreshIndex()
				reconciled[n] = err
				failed = errors.Join(failed, err)
			}
			canDrop = err == nil
		}
		n.mu.Lock()
		if u.partial {
			delete(n.partialLocks, u.id)
			if canDrop {
				if pe := n.partials[u.id]; pe != nil {
					freed += pe.Size
				}
				n.updatePartialLocked(u.id, 0, 0)
			}
			close(u.partialLock)
		} else {
			delete(n.pendingBlobs, u.id)
			if canDrop {
				if size := n.dropEntryLocked(u.id); size > 0 {
					freed += size
					n.dirty = true
					changed[n] = true
				} else if priorSizes[i] > 0 && n.blobs[u.id] == nil {
					freed += priorSizes[i]
				}
			}
		}
		n.mu.Unlock()
	}
	if unlock != nil && !p.cache.options.Shared {
		// A local index save already serializes with other namespace saves.
		unlock()
		unlock = nil
	}
	for n := range changed {
		failed = errors.Join(failed, n.saveIndex())
	}
	for _, u := range p.pending {
		if u.lease == nil {
			continue
		}
		u.lease.Close()
		if lockErr == nil && u.unlinked {
			kind := "read"
			if u.partial {
				kind = "write"
			}
			_ = os.Remove(u.ns.leasePath(kind, u.id))
		}
	}
	p.pending = p.pending[:0]
	return freed, errors.Join(failed, lockErr)
}
