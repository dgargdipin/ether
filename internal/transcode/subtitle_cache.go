package transcode

import (
	"bytes"
	"container/list"
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Extracting an embedded text subtitle reads the whole input, since its
// packets are interleaved through the file. A client asks for the same
// track again on a seek, a retry or the next session, so the WebVTT is kept
// per source and track and a concurrent request joins the one extraction.

type subtitleSourceKey struct{}
type subtitleLifetimeKey struct{}

// WithSubtitleLifetime bounds background extraction to the opened generation.
func WithSubtitleLifetime(ctx, lifetime context.Context) context.Context {
	return context.WithValue(ctx, subtitleLifetimeKey{}, lifetime)
}

// WithSubtitleSource names the source an extraction reads, the same for
// every session of that source (its release). ExtractSubtitle caches the
// track's WebVTT under it; an empty name extracts uncached.
func WithSubtitleSource(ctx context.Context, source string) context.Context {
	return context.WithValue(ctx, subtitleSourceKey{}, source)
}

const (
	// subtitleCacheBytes bounds the WebVTT kept across sources.
	subtitleCacheBytes = 64 << 20
	// subtitleEntryMax is the largest track kept.
	subtitleEntryMax = 8 << 20
	// subtitleProducerTimeout bounds one cache-owned extraction job.
	subtitleProducerTimeout = 5 * time.Minute
	// Negative index results have no WebVTT bytes, so cap their count.
	subtitleIndexMissesMax = 4096
)

type subtitleEntry struct {
	key     string
	cost    int
	data    []byte
	done    chan struct{}
	err     error
	elem    *list.Element
	retryAt time.Time
}

type subtitleCache struct {
	mu             sync.Mutex
	m              map[string]*subtitleEntry
	lru            list.List // of *subtitleEntry, most recent first
	bytes          int
	backgroundDone chan struct{}

	indexMisses map[string]*list.Element
	missLRU     list.List
}

func (c *subtitleCache) extract(ctx context.Context, key string, run func(context.Context, *bytes.Buffer) error) ([]byte, error) {
	return c.extractArtifact(ctx, key, false, run)
}

func (c *subtitleCache) extractWindow(ctx context.Context, key string, run func(context.Context, *bytes.Buffer) error) ([]byte, error) {
	return c.extractArtifact(ctx, key, true, run)
}

func (c *subtitleCache) extractArtifact(ctx context.Context, key string, pending bool, run func(context.Context, *bytes.Buffer) error) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]*subtitleEntry{}
	}
	background := core.IsSubtitleRead(ctx)
	if e := c.m[key]; e != nil && !e.retryAt.IsZero() && (!background || !time.Now().Before(e.retryAt)) {
		c.lru.Remove(e.elem)
		c.bytes -= e.cost
		delete(c.m, key)
	}
	if e, ok := c.m[key]; ok {
		if e.elem != nil {
			c.lru.MoveToFront(e.elem)
		} else if pending {
			c.mu.Unlock()
			return nil, ErrImageSubtitlePending
		}
		c.mu.Unlock()
		select {
		case <-e.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if e.err == nil || background || !e.retryAt.IsZero() {
			return e.data, e.err
		}
		// The extraction this request joined failed (its client may have
		// gone); run one of its own.
		return c.extract(ctx, key, run)
	}
	if background && c.backgroundDone != nil {
		done := c.backgroundDone
		c.mu.Unlock()
		select {
		case <-done:
			return c.extractArtifact(ctx, key, pending, run)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	e := &subtitleEntry{key: key, done: make(chan struct{})}
	c.m[key] = e
	if background {
		c.backgroundDone = e.done
	}
	c.mu.Unlock()

	// The extraction job is owned by the cache, not by whichever caller
	// started it: it runs on a detached, bounded context so a disconnecting
	// waiter neither kills the work (the result is cached for the next
	// caller) nor keeps a zombie producer alive past its budget. Every
	// caller, including this leader, then waits on its own context.
	go func() {
		work, cancel := context.WithTimeout(context.WithoutCancel(ctx), subtitleProducerTimeout)
		defer cancel()
		if lifetime, _ := ctx.Value(subtitleLifetimeKey{}).(context.Context); lifetime != nil {
			defer context.AfterFunc(lifetime, cancel)()
			if lifetime.Err() != nil {
				cancel()
			}
		}
		c.finishExtraction(work, e, run, background)
	}()
	select {
	case <-e.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return e.data, e.err
}

func (c *subtitleCache) finishExtraction(ctx context.Context, e *subtitleEntry, run func(context.Context, *bytes.Buffer) error, background bool) {
	var buf bytes.Buffer
	err := ctx.Err()
	if err == nil {
		err = run(ctx, &buf)
	}
	c.mu.Lock()
	e.err = err
	if background {
		c.backgroundDone = nil
		if lifetime, _ := ctx.Value(subtitleLifetimeKey{}).(context.Context); err != nil && (lifetime == nil || lifetime.Err() == nil) {
			e.retryAt = time.Now().Add(time.Minute)
		}
	}
	if e.retryAt.IsZero() && (err != nil || buf.Len() == 0 || buf.Len() > subtitleEntryMax) {
		delete(c.m, e.key)
		if err == nil {
			e.data = buf.Bytes()
		}
	} else {
		if err == nil {
			e.data = buf.Bytes()
		}
		e.elem = c.lru.PushFront(e)
		e.cost = len(e.data) + len(e.key) + 128
		c.bytes += e.cost
		for c.bytes > subtitleCacheBytes && c.lru.Len() > 1 {
			old := c.lru.Remove(c.lru.Back()).(*subtitleEntry)
			delete(c.m, old.key)
			c.bytes -= old.cost
		}
	}
	close(e.done)
	c.mu.Unlock()
}

// cached returns a finished track without starting an extraction.
func (c *subtitleCache) cached(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok || e.elem == nil || e.err != nil {
		return nil, false
	}
	c.lru.MoveToFront(e.elem)
	return e.data, true
}

// indexUnavailable tracks deterministic index failures separately from WebVTT
// so a later full extraction can still populate the track cache.
func (c *subtitleCache) indexUnavailable(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.indexMisses[key]; e != nil {
		c.missLRU.MoveToFront(e)
		return true
	}
	return false
}

func (c *subtitleCache) rememberIndexMiss(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.indexMisses[key]; e != nil {
		c.missLRU.MoveToFront(e)
		return
	}
	if c.indexMisses == nil {
		c.indexMisses = make(map[string]*list.Element)
	}
	c.indexMisses[key] = c.missLRU.PushFront(key)
	if c.missLRU.Len() > subtitleIndexMissesMax {
		old := c.missLRU.Remove(c.missLRU.Back()).(string)
		delete(c.indexMisses, old)
	}
}

func subtitleCacheKey(source, inputCodec string, index int) string {
	return source + "\x00" + strconv.Itoa(index) + "\x00" + inputCodec
}
