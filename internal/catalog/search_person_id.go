package catalog

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

const (
	PersonSearchLimit          = 40
	PersonSearchCandidateLimit = 200
)

type personSearchCandidatesKey struct{}

// WithPersonSearchCandidates lets a frontend apply its own filters before
// taking the final page of credits.
func WithPersonSearchCandidates(ctx context.Context) context.Context {
	return context.WithValue(ctx, personSearchCandidatesKey{}, true)
}

// PersonSearchCandidatesRequested reports whether the caller will filter the window.
func PersonSearchCandidatesRequested(ctx context.Context) bool {
	return ctx.Value(personSearchCandidatesKey{}) == true
}

func (c *Catalog) searchByPerson(ctx context.Context, id searchTitleID, wantMovie, wantTV bool, wait time.Duration) ([]core.Title, error) {
	deadline := time.Now().Add(wait)
	var types []core.MediaType
	if wantMovie {
		types = append(types, core.TypeMovie)
	}
	if wantTV {
		types = append(types, core.TypeShow)
	}
	if len(types) == 0 {
		return nil, nil
	}
	person := id.personTMDB
	if person == 0 {
		rows, err := c.db.QueryContext(ctx, `SELECT person_tmdb FROM catalog_people WHERE imdb=? AND imdb<>'' LIMIT 2`, id.personIMDB)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			if person != 0 {
				return nil, nil
			}
			if err := rows.Scan(&person); err != nil {
				return nil, err
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	var local []core.Title
	if person > 0 {
		keys, err := c.PersonCreditKeys(ctx, person, types, PersonSearchCandidateLimit)
		if err != nil {
			return nil, err
		}
		local, err = c.searchCandidateRows(ctx, keys, true, true)
		if err != nil || len(local) >= 8 {
			return local, err
		}
	}

	client := c.tmdb()
	pc, ok := client.(personCreditsTMDB)
	if !ok || !boundedExplicitTMDB(ctx) || !c.TMDBConfigured() {
		return local, nil
	}
	identity := id.personIMDB
	if person != 0 {
		identity = strconv.FormatInt(person, 10)
	}
	key := fmt.Sprintf("explicit-person:%s:%s", c.config().Language, identity)
	storeKey := key + ":store"
	hits, _ := c.cachedExplicitTMDBSearch(ctx, key, wait, func(work context.Context) ([]core.Title, error) {
		p := tmdb.Person{ID: person}
		if p.ID == 0 {
			found, err := client.FindByExternalID(work, "imdb_id", id.personIMDB)
			if err != nil || found == nil || len(found.PersonResults) != 1 {
				return nil, err
			}
			p = found.PersonResults[0]
			if p.ID <= 0 || p.ID >= core.AllocatedTitleBase {
				return nil, nil
			}
		}
		credits, err := pc.PersonCombinedCredits(work, p.ID)
		if err != nil || credits == nil || credits.ID != p.ID {
			return nil, err
		}
		titles, selected := c.selectPersonWorks(work, credits)
		c.persistSearchedPerson(work, storeKey, p, id.personIMDB, selected)
		return titles, nil
	})
	if len(hits) == 0 {
		return local, ctx.Err()
	}
	seen := make(map[core.RatingKey]bool, len(local))
	for _, title := range local {
		seen[title.Key] = true
	}
	var remote []core.Title
	for _, title := range hits {
		if !seen[title.Key] && ((wantMovie && title.Type == core.TypeMovie) || (wantTV && title.Type == core.TypeShow)) {
			remote = append(remote, title)
		}
	}
	if len(remote) > 0 {
		// A no-wait Get can serve a movie summary. A show needs its
		// mirrored row. Give Vela's supplemental worker a chance to join
		// the existing writer before checking the batch.
		if c.refreshing(storeKey) {
			if core.SearchOfferWork(ctx) {
				if remaining := time.Until(deadline); remaining > 0 {
					_ = c.hydrate(WithReadWaitBudget(ctx, remaining), storeKey, remaining, func(context.Context) error { return nil })
				}
			} else {
				core.SearchPendingFrom(ctx).Mark()
			}
		}
		stored, err := c.queryTitleRowsUnfiltered(ctx, "SELECT "+titleCols+" FROM catalog_titles WHERE key IN ("+placeholders(len(remote))+")", keyArgs(remote)...)
		if err != nil {
			return nil, err
		}
		byKey := make(map[core.RatingKey]core.Title, len(stored))
		for _, title := range stored {
			byKey[title.Key] = title
		}
		for _, title := range remote {
			if row, ok := byKey[title.Key]; ok {
				local = append(local, row)
			} else if title.Type != core.TypeShow || !noReadWait(ctx) {
				local = append(local, title)
			}
		}
	}
	return local, ctx.Err()
}

// selectPersonWorks retains a fixed window per media type, so the cache can
// serve both combined and type-specific searches from one provider response.
func (c *Catalog) selectPersonWorks(ctx context.Context, credits *tmdb.PersonCombinedCredits) ([]core.Title, *tmdb.PersonCombinedCredits) {
	type work struct {
		credit tmdb.PersonCredit
		key    core.RatingKey
		crew   bool
	}
	var movies, shows []work
	now, cfg := c.now(), c.config()
	add := func(credit tmdb.PersonCredit, crew bool) {
		if ctx.Err() != nil || credit.ID <= 0 || credit.ID >= core.AllocatedTitleBase || credit.Adult {
			return
		}
		var queue *[]work
		title := core.Title{Popularity: credit.Popularity, VoteCount: credit.VoteCount}
		switch credit.MediaType {
		case "movie":
			queue = &movies
			title.Key, title.Type, title.Released = core.MovieKey(credit.ID), core.TypeMovie, tmdb.ParseDate(credit.ReleaseDate)
			title.VideoRelease = credit.Video
		case "tv":
			queue = &shows
			title.Key, title.Type, title.Released = core.ShowKey(credit.ID), core.TypeShow, tmdb.ParseDate(credit.FirstAirDate)
		default:
			return
		}
		page := *queue
		i := sort.Search(len(page), func(i int) bool {
			w := page[i]
			return w.credit.Popularity < credit.Popularity || (w.credit.Popularity == credit.Popularity && w.key >= title.Key)
		})
		if i >= PersonSearchCandidateLimit {
			return
		}
		for _, kept := range page {
			if kept.key == title.Key {
				return
			}
		}
		if c.omitsVideo(title) || !title.IsReleased(now) || (!meetsBars(cfg, title) && !c.isOwnerIncluded(title.Key)) {
			return
		}
		if len(page) < PersonSearchCandidateLimit {
			page = append(page, work{})
		}
		copy(page[i+1:], page[i:])
		page[i] = work{credit: credit, key: title.Key, crew: crew}
		*queue = page
	}
	for _, credit := range credits.Cast {
		add(credit, false)
	}
	for _, credit := range credits.Crew {
		switch strings.ToLower(strings.TrimSpace(credit.Job)) {
		case "director", "writer", "screenplay", "author", "novel", "story", "teleplay", "creator":
			add(credit, true)
		}
	}
	selected := &tmdb.PersonCombinedCredits{ID: credits.ID}
	titles := make([]core.Title, 0, len(movies)+len(shows))
	for _, group := range [][]work{movies, shows} {
		for i, w := range group {
			if w.credit.MediaType == "movie" {
				titles = append(titles, c.movieToTitle(ctx, w.credit.AsMovie()))
			} else {
				titles = append(titles, c.tvToTitle(ctx, w.credit.AsTV()))
			}
			if i >= PersonSearchLimit {
				continue
			}
			if w.crew {
				selected.Crew = append(selected.Crew, w.credit)
			} else {
				selected.Cast = append(selected.Cast, w.credit)
			}
		}
	}
	return titles, selected
}

func (c *Catalog) persistSearchedPerson(ctx context.Context, key string, person tmdb.Person, imdb string, selected *tmdb.PersonCombinedCredits) {
	_ = c.hydrate(ctx, key, 0, func(work context.Context) error {
		if person.Name == "" {
			_ = c.db.QueryRowContext(work, `SELECT name, thumb FROM catalog_credits WHERE person_tmdb=? AND name<>'' LIMIT 1`, person.ID).Scan(&person.Name, &person.ProfilePath)
			if pd, ok := c.tmdb().(personDetailsSource); person.Name == "" && ok {
				detailsCtx, cancel := context.WithTimeout(work, explicitTMDBSearchWait)
				p, err := pd.PersonDetails(detailsCtx, person.ID)
				cancel()
				if err == nil && p != nil && p.ID == person.ID {
					c.savePersonMetadata(work, person.ID, p)
					person.Name, person.ProfilePath = p.Name, p.ProfilePath
					if imdb == "" && validPersonIMDB(p.IMDBID) {
						imdb = p.IMDBID
					}
				}
			}
		}
		return c.storePersonCredits(work, person.ID, person.Name, person.ProfilePath, imdb, selected)
	})
}
