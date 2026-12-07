package segcache

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Policy controls retention of bytes already fetched. It never downloads media.
// A budget is a soft limit while live playback or explicit pins protect bytes.
type Policy struct {
	Mode        string
	Retention   time.Duration
	ReplayBoost time.Duration
}

type experience struct {
	Title      string            `json:"title"`
	Size       int64             `json:"size"`
	Plays      int               `json:"plays"`
	LastPlayed time.Time         `json:"lastPlayed"`
	CachedAt   time.Time         `json:"cachedAt,omitzero"`
	File       string            `json:"file,omitempty"`
	Source     string            `json:"source,omitempty"`
	Indexer    string            `json:"indexer,omitempty"`
	Origin     string            `json:"origin,omitempty"`
	RatingKey  core.RatingKey    `json:"ratingKey,omitempty"`
	Causes     []core.CacheCause `json:"causes,omitempty"`
}

const maxCauses = 16

// mergeCause adds one observed reason. A repeated code keeps its earliest
// first-seen time, and the closed vocabulary bounds the stored list.
func mergeCause(causes []core.CacheCause, add core.CacheCause) []core.CacheCause {
	if add.Code == "" || add.Code == core.CacheCauseUnrecorded {
		return causes
	}
	for i := range causes {
		if causes[i].Code != add.Code {
			continue
		}
		if causes[i].FirstSeen.IsZero() || (!add.FirstSeen.IsZero() && add.FirstSeen.Before(causes[i].FirstSeen)) {
			causes[i].FirstSeen = add.FirstSeen
		}
		if add.Shelf != nil {
			causes[i].Shelf = add.Shelf
		}
		return causes
	}
	if len(causes) >= maxCauses {
		return causes
	}
	return append(causes, add)
}

// Metrics count disk-cache reads since this process started (not RAM hits).
type Metrics struct {
	Hits         int64 `json:"hits"`
	Misses       int64 `json:"misses"`
	ServedBytes  int64 `json:"servedBytes"`
	EvictedBytes int64 `json:"evictedBytes"`
}

func (c *Cache) Metrics() Metrics  { c.mu.Lock(); defer c.mu.Unlock(); return c.metrics }
func (c *Cache) Directory() string { return c.dir }

func (c *Cache) SetPolicy(p Policy) {
	if c.passThrough {
		return
	}
	c.mu.Lock()
	c.policy = p
	c.mu.Unlock()
	c.Sweep()
}

// RecordPlay counts actual playback admissions, never speculative reads. The
// metadata is local, contains no viewer identity, and survives restarts.
func (c *Cache) RecordPlay(id, title string, size int64) {
	c.RecordProvenance(core.CacheProvenance{ReleaseID: id, Title: title, Size: size, Play: true})
}

// Describe records a source's display metadata without counting a play.
func (c *Cache) Describe(id, title string, size int64) {
	c.RecordProvenance(core.CacheProvenance{ReleaseID: id, Title: title, Size: size})
}

// RecordProvenance merges observed reasons into the release's metadata. A
// write failure is logged and never blocks byte admission.
func (c *Cache) RecordProvenance(p core.CacheProvenance) {
	if c.passThrough || p.ReleaseID == "" {
		return
	}
	if c.shared != nil {
		c.shared.recordProvenance(p)
		return
	}
	c.mu.Lock()
	if c.closed || (p.Play && c.policy.Mode == "off") {
		c.mu.Unlock()
		return
	}
	r := c.releaseLocked(p.ReleaseID)
	now := c.now()
	c.mu.Unlock()
	r.metaMu.Lock()
	defer r.metaMu.Unlock()
	c.mu.Lock()
	e := &r.experience
	if e.CachedAt.IsZero() {
		e.CachedAt = now
	}
	if p.Title != "" {
		e.Title = p.Title
	}
	if p.File != "" {
		e.File = p.File
	}
	if p.Source != "" {
		e.Source = p.Source
	}
	if p.Indexer != "" {
		e.Indexer = p.Indexer
	}
	if p.Origin != "" {
		e.Origin = p.Origin
	}
	if p.RatingKey != 0 {
		e.RatingKey = p.RatingKey
	}
	if p.Size > 0 {
		e.Size = p.Size
	}
	if p.Play {
		e.Plays = min(e.Plays+1, 1000000)
		e.LastPlayed = now
	}
	if p.Cause != "" {
		e.Causes = mergeCause(e.Causes, core.CacheCause{Code: p.Cause, FirstSeen: now, Shelf: p.Shelf})
	}
	b, err := json.Marshal(e)
	c.mu.Unlock()
	if err != nil {
		c.logger.Warn("save cache provenance", "err", err)
		return
	}
	c.queueExperience(r.dir, b)
}

// Sweep expires idle releases, retaining live streams and owner/resume pins.
// Dropping entries and choosing victims happen under the index lock; unlinking
// uses the same striped locks as budget eviction, so concurrent Puts survive.
func (c *Cache) queueExperience(dir string, body []byte) {
	if c.expCond == nil {
		if err := os.MkdirAll(dir, 0755); err != nil {
			c.logger.Warn("save cache playback metadata", "err", err)
			return
		}
		if err := writeFileAtomic(filepath.Join(dir, "experience.json"), body, false); err != nil {
			c.logger.Warn("save cache playback metadata", "err", err)
		}
		return
	}
	c.expMu.Lock()
	if c.expPending == nil {
		c.expPending = map[string][]byte{}
	}
	c.expPending[dir] = append([]byte(nil), body...)
	if !c.expWriting {
		c.expWriting = true
		go c.drainExperience()
	}
	c.expMu.Unlock()
}

func (c *Cache) drainExperience() {
	for {
		c.expMu.Lock()
		batch := c.expPending
		c.expPending = nil
		if len(batch) == 0 {
			c.expWriting = false
			c.expCond.Broadcast()
			c.expMu.Unlock()
			return
		}
		c.expMu.Unlock()
		for dir, body := range batch {
			if err := os.MkdirAll(dir, 0755); err != nil {
				c.logger.Warn("save cache playback metadata", "err", err)
				continue
			}
			if err := writeFileAtomic(filepath.Join(dir, "experience.json"), body, false); err != nil {
				c.logger.Warn("save cache playback metadata", "err", err)
			}
		}
	}
}

func (c *Cache) flushExperience() {
	if c.expCond == nil {
		return
	}
	c.expMu.Lock()
	for c.expWriting {
		c.expCond.Wait()
	}
	c.expMu.Unlock()
}

func (c *Cache) Sweep() { _ = c.SweepContext(context.Background()) }

// SweepContext expires old releases and checks for cancellation between
// releases. Entries removed from the index are unlinked before yielding.
func (c *Cache) SweepContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.shared != nil {
		c.shared.sweep(true)
		c.trimPool()
		return ctx.Err()
	}
	prot, shrank := c.protected()
	c.evictMu.Lock() // a floor measurement must not see these bytes half-freed
	c.drainPendingUnlinks()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		c.evictMu.Unlock()
		return nil
	}
	if shrank || c.protShrank.Swap(false) {
		c.parkDirty = true
	}
	now := c.now()
	var victims []*entry
	for _, r := range c.rels {
		if ctx.Err() != nil {
			break
		}
		if c.pinnedLocked(r.id) || prot[r.id] {
			continue
		}
		expired := c.policy.Retention > 0 && now.Sub(time.Unix(0, r.lastUsed)) >= c.policy.Retention
		if c.policy.Mode != "off" && !expired {
			continue
		}
		for _, e := range r.segs {
			c.metrics.EvictedBytes += e.size
			c.dropLocked(e)
			victims = append(victims, e)
		}
	}
	c.mu.Unlock()
	if err := c.deleteFiles(victims, false); err != nil {
		c.logger.Warn("expire cache segments", "err", err)
	}
	c.evictMu.Unlock()
	if ctx.Err() == nil {
		c.evict()
	}
	return ctx.Err()
}

// Run expires idle bytes even when no new streams arrive.
func (c *Cache) Run(ctx context.Context) { c.run(ctx, true) }

// RunAccounting keeps the volume heartbeat and capacity enforcement live.
// The host invokes age-based expiration from scheduled maintenance.
func (c *Cache) RunAccounting(ctx context.Context) { c.run(ctx, false) }

func (c *Cache) run(ctx context.Context, expire bool) {
	if c.passThrough {
		return
	}
	if c.shared == nil {
		if err := c.indexDisk(ctx); err != nil && ctx.Err() == nil {
			c.logger.Warn("cache accounting directory", "err", err)
		}
		c.trimPool()
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if c.shared != nil {
				c.shared.heartbeat()
			}
			if expire {
				_ = c.SweepContext(ctx)
			} else {
				c.trimPool()
			}
		}
	}
}

// victimLocked picks the least valuable release, then its oldest segment.
// Per-release lists make selection independent of title size: a 100 GiB
// favourite cannot lose simply because its oldest segments fill a sample.
func (c *Cache) victimLocked(protected map[string]bool) *entry {
	if c.policy.Mode != "adaptive" || c.policy.ReplayBoost <= 0 {
		return c.lru.tail
	}
	var best *entry
	var bestScore int64
	for _, r := range c.rels {
		if r.tail == nil || c.pinnedLocked(r.id) || protected[r.id] {
			continue
		}
		score := c.victimAgeLocked(r.tail)
		if best == nil || score < bestScore || (score == bestScore && r.id < best.rel.id) {
			best, bestScore = r.tail, score
		}
	}
	return best
}

// victimAgeLocked is the comparable last-use timestamp after applying the
// configured replay boost. Adaptive mode scores a release as a whole.
func (c *Cache) victimAgeLocked(e *entry) int64 {
	if c.policy.Mode != "adaptive" || c.policy.ReplayBoost <= 0 {
		return e.lastUsed
	}
	r := e.rel
	boost := time.Duration(0)
	if c.now().Sub(r.experience.LastPlayed) < 30*24*time.Hour {
		boost = time.Duration(min(max(r.experience.Plays-1, 0), 8)) * c.policy.ReplayBoost
	}
	return r.lastUsed + int64(boost)
}

func (r *release) pushEntry(e *entry) {
	e.relPrev = nil
	e.relNext = r.head
	if r.head != nil {
		r.head.relPrev = e
	} else {
		r.tail = e
	}
	r.head = e
}
func (r *release) removeEntry(e *entry) {
	if e.relPrev != nil {
		e.relPrev.relNext = e.relNext
	} else {
		r.head = e.relNext
	}
	if e.relNext != nil {
		e.relNext.relPrev = e.relPrev
	} else {
		r.tail = e.relPrev
	}
	e.relPrev, e.relNext = nil, nil
}
