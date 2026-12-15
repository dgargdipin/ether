// Package discovery owns shared discovery enrichment and its bounded worker.
package discovery

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork/selection"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/llm"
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
	queue             chan discoveryJob
	cache             map[discoveryKey]discoveryEntry
	pending           map[discoveryKey]bool
}
type discoveryJob struct {
	key   discoveryKey
	title core.Title
	user  core.User
	lang  string
	recap bool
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

func (d *Features) init() {
	d.once.Do(func() {
		d.queue = make(chan discoveryJob, 128)
		d.cache = map[discoveryKey]discoveryEntry{}
		d.pending = map[discoveryKey]bool{}
	})
}
func (d *Features) cached(job discoveryJob) discoveryEntry {
	d.init()
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.cache[job.key]
	if time.Since(v.at) < 6*time.Hour {
		return v
	}
	if !d.pending[job.key] {
		select {
		case d.queue <- job:
			d.pending[job.key] = true
		default:
		}
	}
	return v
}

// Run is the sole metadata background worker, bounded and stopped with the app.
func (d *Features) Run(ctx context.Context) {
	if d == nil {
		return
	}
	d.init()
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-d.queue:
			bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
			var v discoveryEntry
			var e error
			if job.recap {
				v.recap, e = d.LLM.SeasonRecap(bounded, &job.user, job.title.Key, job.state)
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
				v.text = nil
				v.recap = ""
				v.at = time.Now().Add(-6*time.Hour + 5*time.Minute)
			}
			if len(d.cache) >= 256 {
				for k := range d.cache {
					delete(d.cache, k)
					break
				}
			}
			d.cache[job.key] = v
			d.mu.Unlock()
		}
	}
}

// CachedLocalized queues localization without delaying catalogue enumeration.
func (d *Features) CachedLocalized(t *core.Title, lang string) *core.Title {
	lang = selection.Locale(lang)
	if lang == "" {
		return nil
	}
	key := discoveryKey{
		item: t.Key, show: t.ShowKey, ids: t.IDs, showIDs: t.ShowIDs,
		mediaType: t.Type, order: t.EpisodeOrder, updated: t.UpdatedAt.UTC(),
		locale: lang, original: t.Language, season: t.Season, episode: t.Episode,
		fields: localizationFields(t),
	}
	fields := d.cached(discoveryJob{key: key, title: *t, lang: lang}).text
	if fields == nil {
		return nil
	}
	out := *t
	out.Title, out.Summary, out.Tagline = fields.title, fields.summary, fields.tagline
	out.PosterPath, out.BackdropPath, out.LogoPath = fields.poster, fields.backdrop, fields.logo
	return &out
}

func (d *Features) CachedRecap(user *core.User, t *core.Title, state core.State, now time.Time) string {
	key := discoveryKey{recap: true, user: user.ID, item: t.Key, hour: now.Unix() / 3600}
	return d.cached(discoveryJob{key: key, title: *t, user: *user, recap: true, state: state}).recap
}
