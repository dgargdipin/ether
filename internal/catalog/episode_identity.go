package catalog

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("catalog_episode_identity", 1, `CREATE INDEX IF NOT EXISTS catalog_titles_type_lower_original ON catalog_titles(type, LOWER(original_title), year);`)
}

// EpisodeIdentity reads the local mirror only. Every lookup uses a title or
// show index and a fixed row limit, independent of the library's size. It
// neither fetches missing episodes nor schedules background work.
func (c *Catalog) EpisodeIdentity(ctx context.Context, show core.RatingKey, order core.EpisodeOrder, season, episode int, names []string) (core.EpisodeIdentity, error) {
	if len(names) > 8 {
		names = names[:8]
	}
	var key strings.Builder
	fmt.Fprintf(&key, "catalog:episode-identity:%p:", c)
	for _, n := range []int64{int64(show), int64(season), int64(episode)} {
		key.WriteString(strconv.FormatInt(n, 10))
		key.WriteByte(':')
	}
	key.WriteString(strconv.Quote(string(order.Source)))
	key.WriteString(strconv.Quote(order.Kind))
	for _, name := range names {
		key.WriteString(strconv.Quote(name))
	}
	if reads, ok := ctx.Value(episodeTitleReadsKey{}).(*episodeTitleReads); ok {
		reads.identityMu.Lock()
		defer reads.identityMu.Unlock()
		if facts, ok := reads.identities[key.String()]; ok {
			return facts, nil
		}
		facts, err := c.episodeIdentity(ctx, show, order, season, episode, names)
		if err == nil {
			reads.identities[key.String()] = facts
		}
		return facts, err
	}
	return reqmemo.Do(ctx, key.String(), func() (core.EpisodeIdentity, error) {
		return c.episodeIdentity(ctx, show, order, season, episode, names)
	})
}

func (c *Catalog) episodeIdentity(ctx context.Context, show core.RatingKey, order core.EpisodeOrder, season, episode int, names []string) (core.EpisodeIdentity, error) {
	request := EpisodeIdentityRequest{Show: show, Order: order, Season: season, Episode: episode, Names: names}
	page, _ := ctx.Value(episodeIdentityPageKey{}).(*episodeIdentityPage)
	if page != nil && page.catalog == c && page.generation == c.ContentGeneration() {
		if out, ok := page.facts.identityWithoutNames(request); ok {
			// A release may supply an exact spelling the page did not have.
			// Keep the show's page facts and read only its missing names.
			err := c.addEpisodeIdentityNames(ctx, request, page.facts, &out)
			if _, read := page.facts.stored[show]; err == nil && season > 0 && !read {
				out.StoredTitles, _ = c.StoredEpisodeTitles(ctx, show)
			}
			return out, err
		}
	}
	facts, err := c.readEpisodeIdentityFacts(ctx, []EpisodeIdentityRequest{request})
	if err != nil {
		return core.EpisodeIdentity{}, err
	}
	out, _ := facts.identityWithoutNames(request)
	if err := c.addEpisodeIdentityNames(ctx, request, facts, &out); err != nil {
		return out, err
	}
	// The existing namesake facts remain usable if the subtitle lookup fails.
	if season > 0 {
		out.StoredTitles, _ = c.StoredEpisodeTitles(ctx, show)
	}
	return out, nil
}

type episodeTitleReadsKey struct{}

type episodeTitleReadKey struct {
	catalog *Catalog
	show    core.RatingKey
}

type episodeTitleReads struct {
	mu         sync.Mutex
	identityMu sync.Mutex
	identities map[string]core.EpisodeIdentity
	byShow     map[episodeTitleReadKey]episodeTitleRead
}

type episodeTitleRead struct {
	titles map[core.RatingKey][]string
	err    error
}

// WithEpisodeTitleReads shares local identity facts across an operation's ranking
// and admission checks. The caller owns the scope.
func WithEpisodeTitleReads(ctx context.Context) context.Context {
	if ctx.Value(episodeTitleReadsKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, episodeTitleReadsKey{}, &episodeTitleReads{
		identities: make(map[string]core.EpisodeIdentity),
		byShow:     make(map[episodeTitleReadKey]episodeTitleRead),
	})
}

// StoredEpisodeTitles reads only names already stored for episodes of show.
// Provider order rows use the same canonical keys as the episode mirror.
// Treat the returned map as read-only.
func (c *Catalog) StoredEpisodeTitles(ctx context.Context, show core.RatingKey) (map[core.RatingKey][]string, error) {
	if reads, ok := ctx.Value(episodeTitleReadsKey{}).(*episodeTitleReads); ok {
		key := episodeTitleReadKey{catalog: c, show: show}
		reads.mu.Lock()
		defer reads.mu.Unlock()
		if read, ok := reads.byShow[key]; ok {
			return read.titles, read.err
		}
		titles, err := c.storedEpisodeTitles(ctx, show)
		reads.byShow[key] = episodeTitleRead{titles: titles, err: err}
		return titles, err
	}
	return c.storedEpisodeTitles(ctx, show)
}

func (c *Catalog) storedEpisodeTitles(ctx context.Context, show core.RatingKey) (map[core.RatingKey][]string, error) {
	rows, err := c.db.QueryContext(ctx, c.episodeIdentityStoredTitlesSQL(), show, episodeIdentityMaxTitles+1, show, episodeIdentityMaxTitles+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	titles := make(map[core.RatingKey][]string)
	for n := 0; rows.Next(); n++ {
		// An incomplete result could omit a title of the requested episode.
		if n == episodeIdentityMaxTitles {
			return nil, nil
		}
		var key core.RatingKey
		var title string
		if err := rows.Scan(&key, &title); err != nil {
			return nil, err
		}
		if title != "" {
			titles[key] = append(titles[key], title)
		}
	}
	return titles, rows.Err()
}
