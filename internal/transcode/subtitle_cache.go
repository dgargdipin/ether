package transcode

import (
	"bytes"
	"container/list"
	"context"
	"strconv"
	"sync"
	"time"
)

// Extracting an embedded text subtitle reads the whole input, since its
// packets are interleaved through the file. A client asks for the same
// track again on a seek, a retry or the next session, so the WebVTT is kept
// per source and track and a concurrent request joins the one extraction.

type subtitleSourceKey struct{}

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
	key  string
	data []byte
	done chan struct{}
	err  error
	elem *list.Element
}

type subtitleCache struct {
	mu    sync.Mutex
	m     map[string]*subtitleEntry
	lru   list.List // of *subtitleEntry, most recent first
	bytes int

	indexMisses map[string]*list.Element
	missLRU     list.List
}

// extract returns the track's WebVTT, extracting it once per key.
func (c *subtitleCache) extract(ctx context.Context, key string, run func(context.Context, *bytes.Buffer) error) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]*subtitleEntry{}
	}
	if e, ok := c.m[key]; ok {
		if e.elem != nil {
			c.lru.MoveToFront(e.elem)
		}
		c.mu.Unlock()
		select {
		case <-e.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if e.err == nil {
			return e.data, nil
		}
		// The extraction this request joined failed (its client may have
		// gone); run one of its own.
		return c.extract(ctx, key, run)
	}
	e := &subtitleEntry{key: key, done: make(chan struct{})}
	c.m[key] = e
	c.mu.Unlock()

	// The extraction job is owned by the cache, not by whichever caller
	// started it: it runs on a detached, bounded context so a disconnecting
	// waiter neither kills the work (the result is cached for the next
	// caller) nor keeps a zombie producer alive past its budget. Every
	// caller, including this leader, then waits on its own context.
	go func() {
		producerCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), subtitleProducerTimeout)
		defer cancel()
		var buf bytes.Buffer
		err := run(producerCtx, &buf)
		c.mu.Lock()
		e.err = err
		if err != nil || buf.Len() == 0 || buf.Len() > subtitleEntryMax {
			delete(c.m, key)
			if err == nil {
				e.data = buf.Bytes()
			}
		} else {
			e.data = buf.Bytes()
			e.elem = c.lru.PushFront(e)
			c.bytes += len(e.data)
			for c.bytes > subtitleCacheBytes && c.lru.Len() > 1 {
				old := c.lru.Remove(c.lru.Back()).(*subtitleEntry)
				delete(c.m, old.key)
				c.bytes -= len(old.data)
			}
		}
		close(e.done)
		c.mu.Unlock()
	}()

	select {
	case <-e.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if e.err != nil {
		return nil, e.err
	}
	return e.data, nil
}

// cached returns a finished track without starting an extraction.
func (c *subtitleCache) cached(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok || e.elem == nil {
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
