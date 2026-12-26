// Package discovery owns shared discovery enrichment and its bounded worker.
package discovery

import (
	"context"
	"sync"
	"time"
	"unsafe"

	"github.com/braedonsaunders/ether/internal/artwork/selection"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/ratings"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

// Features is optional. Viewers use these features through ordinary
// Plex metadata, Home, search and continue-watching endpoints.
type Features struct {
	Watchlist *watchlist.Service
	Ratings   *ratings.Service
	Overlays  *overlays.Service
	Personal  *personalize.Discovery
	LLM       *llm.Service
	Localize  func(context.Context, *core.Title, string) (*core.Title, error)
	// OverviewTranslate is optional. detail is true only when a viewer opened
	// the item. A library row passes false and must not call a model.
	OverviewTranslate func(ctx context.Context, t *core.Title, lang string, detail bool) (summary, tagline string, ok bool)
	once              sync.Once
	mu                sync.Mutex
	queue             []*discoveryJob // oldest first; nil when drained
	wake              chan struct{}
	cache             *lru.Cache[discoveryKey, discoveryEntry]
	headroomBudget    int64
	pending           map[discoveryKey]bool
}
type discoveryJob struct {
	key   discoveryKey
	title core.Title
	lang  string
	recap *recapInput // nil for a localization
}
type recapInput struct {
	user  core.User
	state core.State
}
type discoveryEntry struct {
	text  *localizedFields
	recap string
	at    time.Time
}

// Cache only presentation fields. Identity and other catalogue fields always
// come from the current title.
type localizedFields struct {
	title, summary, tagline, poster, backdrop, logo string
}

func localizationFields(t *core.Title) localizedFields {
	return localizedFields{t.Title, t.Summary, t.Tagline, t.PosterPath, t.BackdropPath, t.LogoPath}
}

type discoveryKey struct {
	item, show       core.RatingKey
	ids, showIDs     core.IDs
	mediaType        core.MediaType
	order            core.EpisodeOrder
	updated          time.Time
	locale, original string
	season, episode  int
	fields           localizedFields
	recap            bool
	user, hour       int64
}

// A Home with many rows shows well over a thousand titles, each needing its
// localized poster, backdrop and logo on every read. A title that is dropped
// falls back to its catalogue artwork, so its image address changes and
// clients download it again.
const (
	// discoveryCacheMax holds several such pages.
	discoveryCacheMax = 16 << 20
	// discoveryQueueJobs lets one such page queue in a single read. A title
	// beyond it queues on a later read. Slots exist only while jobs wait.
	discoveryQueueJobs = 2048
	// discoveryEntryCost is an entry without its text: the key is held by both
	// the map and the list, beside the value, the fields and the bookkeeping.
	discoveryEntryCost = int64(2*unsafe.Sizeof(discoveryKey{}) + unsafe.Sizeof(discoveryEntry{}) + unsafe.Sizeof(localizedFields{}) + 128)
)

// discoveryCacheBudget keeps the cache small on small hosts and under memory
// pressure.
func discoveryCacheBudget() int64 {
	return min(discoveryCacheMax, hoststat.OptionalMemoryLimit()/64)
}

func discoveryCost(k discoveryKey, v discoveryEntry) int64 {
	cost := discoveryEntryCost + int64(len(v.recap)) + k.fields.size()
	if v.text != nil {
		cost += v.text.size()
	}
	return cost
}

func (f *localizedFields) size() int64 {
	return int64(len(f.title) + len(f.summary) + len(f.tagline) + len(f.poster) + len(f.backdrop) + len(f.logo))
}

func (d *Features) init() {
	d.once.Do(func() {
		d.wake = make(chan struct{}, 1)
		d.cache = lru.New(lru.Options[discoveryKey, discoveryEntry]{MaxCost: discoveryCacheMax, Cost: discoveryCost})
		d.headroomBudget = discoveryCacheMax
		d.pending = map[discoveryKey]bool{}
	})
}

// cached returns key's last answer, even a stale one, and queues the job that
// fill describes when that answer needs a refresh.
func (d *Features) cached(key discoveryKey, fill func(*discoveryJob)) discoveryEntry {
	d.init()
	d.mu.Lock()
	defer d.mu.Unlock()
	v, _ := d.cache.Get(key)
	if time.Since(v.at) < 6*time.Hour || d.pending[key] || len(d.queue) >= discoveryQueueJobs {
		return v
	}
	job := &discoveryJob{key: key}
	fill(job)
	d.queue = append(d.queue, job)
	d.pending[key] = true
	select {
	case d.wake <- struct{}{}:
	default:
	}
	return v
}

// next takes the oldest job, or nil. A drained queue gives its memory back.
func (d *Features) next() *discoveryJob {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.queue) == 0 {
		return nil
	}
	job := d.queue[0]
	d.queue[0] = nil
	if d.queue = d.queue[1:]; len(d.queue) == 0 {
		d.queue = nil
		d.pending = map[discoveryKey]bool{job.key: true}
	}
	return job
}

// Run is the sole metadata background worker, bounded and stopped with the app.
func (d *Features) Run(ctx context.Context) {
	if d == nil {
		return
	}
	d.init()
	memory := hoststat.NewCacheMemory()
	measure := func() {
		_, available := memory.Budget()
		d.resizeCache(available)
	}
	measure()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			measure()
		default:
		}
		job := d.next()
		if job == nil {
			select {
			case <-ctx.Done():
				return
			case <-d.wake:
			case <-ticker.C:
				measure()
			}
			continue
		}
		if ctx.Err() != nil {
			return
		}
		bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
		var v discoveryEntry
		var e error
		if job.recap != nil {
			v.recap, e = d.LLM.SeasonRecap(bounded, &job.recap.user, job.title.Key, job.recap.state)
		} else {
			var t *core.Title
			t, e = d.Localize(bounded, &job.title, job.lang)
			if t != nil {
				fields := localizationFields(t)
				v.text = &fields
			}
		}
		cancel()
		d.mu.Lock()
		delete(d.pending, job.key)
		v.at = time.Now()
		if e != nil {
			// Keep the last answer over a failed refresh, so the artwork
			// does not switch back to the catalogue's language.
			v, _ = d.cache.Peek(job.key)
			v.at = time.Now().Add(-6*time.Hour + 5*time.Minute)
		}
		d.store(job.key, v)
		d.mu.Unlock()
	}
}

// store keeps v and drops the least recently used answers over the budget,
// which follows the memory available now. d.mu is held.
func (d *Features) store(key discoveryKey, v discoveryEntry) {
	d.cache.Add(key, v)
	d.trimCache()
}

func (d *Features) resizeCache(headroom int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.headroomBudget = max(0, headroom) / 64
	d.trimCache()
}

func (d *Features) trimCache() {
	for budget := min(discoveryCacheBudget(), d.headroomBudget); d.cache.Cost() > budget; {
		oldest, _, ok := d.cache.Oldest()
		if !ok {
			return
		}
		d.cache.Remove(oldest)
	}
}

// CachedLocalized queues localization without delaying catalogue enumeration.
func (d *Features) CachedLocalized(t *core.Title, lang string) *core.Title {
	lang = selection.Locale(lang)
	if lang == "" {
		return nil
	}
	fields := d.cached(localizedKey(t, lang), func(job *discoveryJob) {
		job.title, job.lang = *t, lang
	}).text
	if fields == nil {
		return nil
	}
	return fields.apply(t)
}

func localizedKey(t *core.Title, lang string) discoveryKey {
	return discoveryKey{
		item: t.Key, show: t.ShowKey, ids: t.IDs, showIDs: t.ShowIDs,
		mediaType: t.Type, order: t.EpisodeOrder, updated: t.UpdatedAt.UTC(),
		locale: lang, original: t.Language, season: t.Season, episode: t.Episode,
		fields: localizationFields(t),
	}
}

func (fields localizedFields) apply(t *core.Title) *core.Title {
	out := *t
	out.Title, out.Summary, out.Tagline = fields.title, fields.summary, fields.tagline
	out.PosterPath, out.BackdropPath, out.LogoPath = fields.poster, fields.backdrop, fields.logo
	return &out
}

func (d *Features) CachedRecap(user *core.User, t *core.Title, state core.State, now time.Time) string {
	key := discoveryKey{recap: true, user: user.ID, item: t.Key, hour: now.Unix() / 3600}
	return d.cached(key, func(job *discoveryJob) {
		job.title, job.recap = *t, &recapInput{user: *user, state: state}
	}).recap
}
