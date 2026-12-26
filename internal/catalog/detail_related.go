package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("catalog", 102, `CREATE TABLE catalog_detail_lists (
		source TEXT NOT NULL,
		id BIGINT NOT NULL,
		fetched_at BIGINT NOT NULL,
		name TEXT NOT NULL,
		items TEXT NOT NULL,
		PRIMARY KEY(source, id)
	);`)
}

// saveDetailList publishes membership only once its summaries can be read.
func (c *Catalog) saveDetailList(ctx context.Context, source string, id int64, name string, items []core.Title) error {
	list := fmt.Sprintf("detail:%s:%d", source, id)
	stored, err := c.storedKeys(ctx, items, false)
	if err != nil {
		return err
	}
	if source == "collection" || len(stored) < len(items) || c.listMirrorDue(list) {
		if err := c.upsertSummaryBatch(ctx, items, false, true); err != nil {
			return err
		}
		c.stampListMirrored(list)
	}
	_, err = c.db.ExecContext(ctx, `INSERT INTO catalog_detail_lists(source,id,fetched_at,name,items) VALUES(?,?,?,?,?)
		ON CONFLICT(source,id) DO UPDATE SET fetched_at=excluded.fetched_at, name=excluded.name, items=excluded.items`,
		source, id, c.now().Unix(), name, ratingKeyJSON(keyList(items)))
	return err
}

// PostPlayTitle reads the watched title's published ranking inputs. Missing
// credit enrichment must not hide the collection ID or other stored facts.
func (c *Catalog) PostPlayTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	key, err := c.ResolveTitleAlias(ctx, key)
	if err != nil {
		return nil, err
	}
	items, err := c.readPostPlayTitles(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE key=?`, int64(key))
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, core.ErrNotFound
	}
	t := &items[0]
	if !c.visibleTitleAt(ctx, t) && !c.hasPinnedChild(ctx, t) && !c.ArrLibraryDownloaded(ctx, t.Key) {
		return nil, core.ErrNotFound
	}
	return t, nil
}

type postPlayListsKey struct{}

func (c *Catalog) readDetailTitles(ctx context.Context, query string, args ...any) ([]core.Title, error) {
	if ctx.Value(postPlayListsKey{}) != true {
		return c.queryTitlesUnfiltered(ctx, query, args...)
	}
	return c.readPostPlayTitles(ctx, query, args...)
}

func (c *Catalog) readPostPlayTitles(ctx context.Context, query string, args ...any) ([]core.Title, error) {
	items, err := c.queryTitleRowsUnfiltered(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	items = slices.DeleteFunc(items, func(t core.Title) bool { return t.Adult })
	if err := c.hydrateTitleFacts(ctx, items, factsVisibility); err != nil {
		return nil, err
	}
	// Keep the policy facts intact if an optional fact read fails.
	if err := c.hydrateStoredFacts(ctx, items, factsFull&^factsVisibility); err != nil {
		core.ReportIncompleteDetailRows(ctx)
	}
	return items, nil
}

func (c *Catalog) readDetailListTitles(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	where, args := c.keyMembership("key", false, keys)
	postPlay := ctx.Value(postPlayListsKey{}) == true
	items, err := reqmemo.Do(ctx, fmt.Sprintf("catalog:detail-list-titles:%p:%t:%s", c, postPlay, ratingKeyJSON(keys)), func() ([]core.Title, error) {
		return c.readDetailTitles(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE `+where, args...)
	})
	if err != nil {
		return nil, err
	}
	byKey := make(map[core.RatingKey]core.Title, len(items))
	for _, item := range items {
		byKey[item.Key] = item
	}
	out := make([]core.Title, 0, len(items))
	for _, key := range keys {
		if item, ok := byKey[key]; ok {
			out = append(out, item)
		}
	}
	if len(out) < len(keys) {
		core.ReportIncompleteDetailRows(ctx)
	}
	return out, nil
}

// DetailCollection reads the last TMDB membership. Older mirrors can serve
// their known members while the existing collection fill obtains the parts.
func (c *Catalog) DetailCollection(ctx context.Context, viewer *core.User, id int64) (string, []core.Title, error) {
	type detailCollection struct {
		name  string
		items []core.Title
	}
	key := fmt.Sprintf("catalog:detail-collection:%p:%p:%d", c, viewer, id)
	result, err := reqmemo.Do(ctx, key, func() (detailCollection, error) {
		name, items, err := c.readDetailCollection(ctx, id)
		if err != nil {
			return detailCollection{name: name}, err
		}
		return detailCollection{name, c.visibleDetailCollection(ctx, viewer, items)}, nil
	})
	return result.name, slices.Clone(result.items), err
}

// ReleasedDetailCollection reads stored franchise members under discovery policy.
func (c *Catalog) ReleasedDetailCollection(ctx context.Context, viewer *core.User, id int64) ([]core.Title, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	_, items, err := c.readDetailCollection(context.WithValue(ctx, postPlayListsKey{}, true), id)
	if err != nil {
		return nil, err
	}
	ctx = c.PrepareVisibilityEvidence(ctx, viewer, items)
	return c.releasedTitles(ctx, items), ctx.Err()
}

func (c *Catalog) readDetailCollection(ctx context.Context, id int64) (string, []core.Title, error) {
	var at sql.NullInt64
	var name string
	var encoded sql.NullString
	err := c.metadataReader(ctx).QueryRowContext(ctx, `SELECT d.fetched_at,d.items,COALESCE(d.name,c.name,'')
		FROM (SELECT CAST(? AS BIGINT) AS id) k
		LEFT JOIN catalog_detail_lists d ON d.source='collection' AND d.id=k.id
		LEFT JOIN catalog_collections c ON d.id IS NULL AND c.tmdb_id=k.id`, id).
		Scan(&at, &encoded, &name)
	if err != nil {
		return "", nil, err
	}
	var keys []core.RatingKey
	var decodeErr error
	if encoded.Valid {
		decodeErr = json.Unmarshal([]byte(encoded.String), &keys)
	}
	missing := !at.Valid || !encoded.Valid || decodeErr != nil
	refreshKey := fmt.Sprintf("collection-refresh:%d", id)
	if c.TMDBConfigured() {
		if missing {
			core.ReportIncompleteDetailRows(ctx)
		}
		if (missing || c.now().Sub(time.Unix(at.Int64, 0)) >= collectionRefreshAfter) && !c.refreshMissed(refreshKey) {
			_ = c.hydrate(ctx, refreshKey, 0, func(bg context.Context) error {
				_, _, err := c.fetchCollection(core.WithoutCatalogViewer(bg), id, true)
				return err
			})
		}
	}
	if !missing {
		items, err := c.readDetailListTitles(ctx, keys)
		return name, items, err
	}
	items, err := c.readDetailTitles(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE collection_id=? AND type='movie'`, id)
	if err != nil {
		return name, nil, err
	}
	if name == "" && len(items) > 0 {
		name = items[0].CollectionName
	}
	return name, items, nil
}

func (c *Catalog) visibleDetailCollection(ctx context.Context, viewer *core.User, items []core.Title) []core.Title {
	ctx = core.WithDetailCollectionPolicy(c.PrepareVisibilityEvidence(ctx, viewer, items))
	policy := c.visibilityFor(ctx)
	out := items[:0]
	for _, item := range items {
		if c.visibleFor(ctx, policy, &item) {
			out = append(out, item)
		}
	}
	return out
}

// DetailNextEpisode serves the published successor. A cold successor can
// still be filled by the existing episode-order lookup behind the response.
func (c *Catalog) DetailNextEpisode(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	next, err := c.NextStoredEpisode(ctx, key)
	if !errors.Is(err, core.ErrNotFound) {
		if err != nil {
			core.ReportIncompleteDetailRows(ctx)
		}
		return next, err
	}
	refreshKey := "detail-next:" + key.String()
	if !c.refreshMissed(refreshKey) {
		_ = c.hydrate(ctx, refreshKey, 0, func(bg context.Context) error {
			bg = WithReadWaitBudget(core.WithoutLocalResponse(bg), hydrateBudget)
			_, err := c.NextEpisode(bg, key)
			return err
		})
	}
	return nil, err
}

// PostPlayMatches retains available candidates if optional credits cannot be read.
func (c *Catalog) PostPlayMatches(ctx context.Context, viewer *core.User, key core.RatingKey) ([]core.Title, []core.Title, error) {
	return c.DetailMatches(context.WithValue(ctx, postPlayListsKey{}, true), viewer, key)
}

// DetailMatches reads both published sources and the legacy recommendation
// fallback together. A cold or stale shelf queues the asynchronous fill.
func (c *Catalog) DetailMatches(ctx context.Context, viewer *core.User, key core.RatingKey) (similar, recommendations []core.Title, err error) {
	type matches struct {
		similar, recommendations []core.Title
	}
	memoKey := fmt.Sprintf("catalog:detail-matches:%p:%p:%d", c, viewer, key)
	result, err := reqmemo.Do(ctx, memoKey, func() (matches, error) {
		similar, recommendations, err := c.detailMatches(ctx, viewer, key)
		return matches{similar, recommendations}, err
	})
	return slices.Clone(result.similar), slices.Clone(result.recommendations), err
}

func (c *Catalog) detailMatches(ctx context.Context, viewer *core.User, key core.RatingKey) (similar, recommendations []core.Title, err error) {
	key, ok := crowdKey(key)
	if !ok {
		return nil, nil, core.ErrNotFound
	}
	type detailLists struct {
		similarAt, recAt             sql.NullInt64
		similarJSON, recJSON, legacy sql.NullString
	}
	memoKey := fmt.Sprintf("catalog:detail-lists:%p:%d", c, key)
	published, err := reqmemo.Do(ctx, memoKey, func() (detailLists, error) {
		var lists detailLists
		err := c.metadataReader(ctx).QueryRowContext(ctx, `SELECT s.fetched_at,s.items,r.fetched_at,r.items,l.recs
			FROM (SELECT CAST(? AS BIGINT) AS id) k
			LEFT JOIN catalog_detail_lists s ON s.source='similar' AND s.id=k.id
			LEFT JOIN catalog_detail_lists r ON r.source='recommendations' AND r.id=k.id
			LEFT JOIN catalog_crowd l ON r.id IS NULL AND l.key=k.id`, int64(key)).
			Scan(&lists.similarAt, &lists.similarJSON, &lists.recAt, &lists.recJSON, &lists.legacy)
		return lists, err
	})
	if err != nil {
		return nil, nil, err
	}
	stale := func(at sql.NullInt64) bool {
		return !at.Valid || c.now().Sub(time.Unix(at.Int64, 0)) >= c.listTTL
	}
	var similarKeys, recKeys []core.RatingKey
	var simErr, recErr error
	if published.similarJSON.Valid {
		simErr = json.Unmarshal([]byte(published.similarJSON.String), &similarKeys)
	}
	if published.recJSON.Valid {
		recErr = json.Unmarshal([]byte(published.recJSON.String), &recKeys)
	} else if published.legacy.Valid {
		recKeys = decodeCrowdKeys(published.legacy.String)
	}
	if key.TMDB() > 0 && c.TMDBConfigured() {
		if !published.similarJSON.Valid || !published.recJSON.Valid && !published.legacy.Valid {
			core.ReportIncompleteDetailRows(ctx)
		}
		if !c.refreshMissed("similar:"+key.String()) &&
			(simErr != nil || recErr != nil || stale(published.similarAt) || stale(published.recAt)) {
			_, _ = c.refreshSimilar(ctx, key, 0)
		}
	}
	if simErr != nil {
		similarKeys = nil
	}
	if recErr != nil {
		recKeys = nil
	}
	items, err := c.readDetailListTitles(ctx, append(append([]core.RatingKey(nil), similarKeys...), recKeys...))
	if err != nil {
		return nil, nil, err
	}
	ctx = c.PrepareVisibilityEvidence(ctx, viewer, items)
	byKey := make(map[core.RatingKey]core.Title, len(items))
	for _, item := range c.releasedTitles(ctx, items) {
		byKey[item.Key] = item
	}
	selectItems := func(keys []core.RatingKey) []core.Title {
		var out []core.Title
		for _, key := range keys {
			if item, ok := byKey[key]; ok {
				out = append(out, item)
			}
		}
		return out
	}
	return selectItems(similarKeys), selectItems(recKeys), errors.Join(simErr, recErr, ctx.Err())
}

// DetailPersonWorks reads the popularity window for each requested credit
// using the same filters and tie order as a person's browse page. Resolve
// title facts once even when several rows contain the same titles.
func (c *Catalog) DetailPersonWorks(ctx context.Context, people []int64, maxRating string, limit int) (map[int64][]core.Title, error) {
	keysByPerson := make(map[int64][]core.RatingKey, len(people))
	result := make(map[int64][]core.Title, len(people))
	if len(people) == 0 || limit <= 0 {
		return result, nil
	}
	var queries []string
	var args []any
	for _, person := range people {
		f := c.viewerPaging(ctx, core.Filter{Person: person, MaxContentRating: maxRating})
		c.ensureBrowseCredits(ctx, f)
		f.Person = 0 // The credited keys drive the query below.
		where, filterArgs, err := c.browseWhere(ctx, f)
		if err != nil {
			return nil, err
		}
		queries = append(queries, `SELECT CAST(? AS BIGINT) AS person, page.key, page.popularity
			FROM (SELECT t.key,t.popularity FROM
				(SELECT DISTINCT key FROM catalog_credits WHERE person_tmdb=?) credited
				CROSS JOIN catalog_titles t
			WHERE t.key=credited.key AND `+where+` ORDER BY t.popularity DESC,t.key LIMIT ?) page`)
		args = append(args, person, person)
		args = append(args, filterArgs...)
		args = append(args, min(limit, 500)) // same maximum as Browse
	}
	gen, minute := c.writeGen.Load(), c.minuteBucket()
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx),
		"WITH works AS MATERIALIZED ("+strings.Join(queries, " UNION ALL ")+") SELECT "+prefixedCols("t")+
			",w.person FROM works w JOIN catalog_titles t ON t.key=w.key ORDER BY w.person,w.popularity DESC,w.key", args...)
	if err != nil {
		return nil, err
	}
	var titles []core.Title
	seen := make(map[core.RatingKey]bool)
	for rows.Next() {
		var person int64
		st, err := scanTitle(rows, &person)
		if err != nil {
			rows.Close()
			return nil, err
		}
		keysByPerson[person] = append(keysByPerson[person], st.t.Key)
		if !seen[st.t.Key] {
			seen[st.t.Key] = true
			titles = append(titles, st.t)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	titles, err = c.hydrateTitleRows(ctx, titles, gen, minute, true, false)
	if err != nil {
		return nil, err
	}
	if err := c.ProjectEpisodeTitles(ctx, titles); err != nil {
		return nil, err
	}
	byKey := make(map[core.RatingKey]core.Title, len(titles))
	for _, title := range titles {
		byKey[title.Key] = title
	}
	for person, keys := range keysByPerson {
		for _, key := range keys {
			if title, ok := byKey[key]; ok {
				result[person] = append(result[person], title)
			}
		}
	}
	return result, nil
}
