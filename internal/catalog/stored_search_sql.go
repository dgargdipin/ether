package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type storedLexemeSourceKey struct{}

type storedLexemeRankSource struct {
	sql  string
	args []any
}

type lexemeRankQuery struct {
	Words                     []string
	WordsText                 string
	Edits                     []int
	Join, NoArticle, Last     string
	WholeEdits, Year, Content int
	Whole, Relax, Substring   bool
	LowerText                 string
	ChildAnchors              []string
	Yearless                  *lexemeRankQuery
}

func newLexemeRankQuery(text string, q searchQuery) lexemeRankQuery {
	data := lexemeRankQuery{
		Words: q.words, WordsText: strings.Join(q.words, " "), Join: q.join, NoArticle: q.noArticle,
		Edits: make([]int, len(q.words)), WholeEdits: spellDistance(q.join), Year: q.year,
		Relax: q.relax() != nil, LowerText: strings.ToLower(text),
		ChildAnchors: append([]string{}, childSearchAnchors(q.words)...),
		Substring:    len(q.words) == 1 && slices.ContainsFunc(q.runes, isUnspacedSearchRune),
	}
	if len(q.words) > 0 {
		data.Last = q.words[len(q.words)-1]
		data.Whole = len(q.words) == 1 || len(data.Last) >= 3
	}
	for i, word := range q.words {
		data.Edits[i] = q.spell(word)
		if !isSearchFiller(word) {
			data.Content++
		}
	}
	if q.yearless != nil {
		yearless := newLexemeRankQuery(text, *q.yearless)
		data.Yearless = &yearless
	}
	return data
}

// storedPageNameRanks supplies exact-name evidence to the rendered page.
// Its input is the selected display keys, never the posting match set.
func (c *Catalog) storedPageNameRanks(ctx context.Context, query string, keys []core.RatingKey) (map[core.RatingKey]core.TitleNameRank, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	parsed := parseSearchQuery(query)
	if parsed.join == "" {
		return nil, nil
	}
	scoped := core.ScopedSearch(ctx)
	rankData := "rank_data"
	queryArg := "CAST(? AS TEXT)"
	// The first name for each distinct word sequence, in (field,id) order.
	// The title's lexemes are read in index order: no sort.
	topLexemes := `SELECT n.field,n.name,n.words,n.id FROM catalog_search_lexemes n
		WHERE n.key=t.key AND n.field<4 AND NOT EXISTS (SELECT 1 FROM catalog_search_lexemes o
			WHERE o.key=n.key AND o.field<4 AND o.words=n.words AND (o.field<n.field OR o.field=n.field AND o.id<n.id) LIMIT 1 OFFSET 0)
		ORDER BY n.field,n.id LIMIT ` + fmt.Sprint(searchMaxNames)
	names := "(SELECT json_group_array(json_object('Field',field,'Name',name,'Words',words)) FROM (" + topLexemes + ") names)"
	joinNames := ""
	if store.DialectOf(c.db) == store.Postgres {
		rankData = "CAST(rank_data AS JSONB)"
		data := newLexemeRankQuery(query, parsed)
		encoded, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		query = string(encoded)
		queryArg += postgresLexemeCollation
		names = "lexemes.names"
		joinNames = ` CROSS JOIN LATERAL (
			SELECT COALESCE(json_agg(json_build_object('Field',field,'Name',name,'Words',words COLLATE "C")
				ORDER BY field,id)::text,'[]') AS names
			FROM (` + topLexemes + `) title_names
		) lexemes`
	}
	where, keyArgs := c.keyMembership("t.key", false, keys)
	args := append([]any{query, flagInt(scoped)}, keyArgs...)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `
		SELECT key,CAST(`+rankData+`->>2 AS INTEGER) FROM (
			SELECT t.key,ether_stored_title_rank(`+queryArg+`,t.type,CAST(t.year AS INTEGER),CAST(t.popularity AS DOUBLE PRECISION),CAST(t.vote_count AS INTEGER),
				CASE WHEN t.type='movie' THEN COALESCE((SELECT COALESCE(NULLIF(t.collection_name,''),f.name) FROM catalog_franchises f
					WHERE f.collection_id=t.collection_id AND f.member_count>=2 LIMIT 1 OFFSET 0),'') ELSE '' END,
				`+names+`, CAST(? AS INTEGER)) AS rank_data
			FROM catalog_titles t`+joinNames+`
			WHERE `+where+`
		) page_lexemes`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[core.RatingKey]core.TitleNameRank, len(keys))
	for rows.Next() {
		var key core.RatingKey
		var rank core.TitleNameRank
		if err := rows.Scan(&key, &rank); err != nil {
			return nil, err
		}
		out[key] = rank
	}
	return out, rows.Err()
}

func (c *Catalog) storedLexemeRanks(ctx context.Context, query string, types []core.MediaType, exactOnly bool) (storedLexemeRankSource, error) {
	arms, err := c.storedPostingArms(ctx, parseSearchQuery(query), types, core.ScopedSearch(ctx), exactOnly)
	if err != nil {
		return storedLexemeRankSource{}, err
	}
	return c.renderStoredPostingRanks(ctx, arms, "", nil, 0, false).groupTitles(), nil
}

// Compound recognition can use a bounded prefix of exact name keys without
// transferring the lexicon rows used to score them.
func (c *Catalog) readStoredLexemeRanks(ctx context.Context, query string, types []core.MediaType, minimum core.TitleNameRank, limit int) ([]core.TitleSearchKey, error) {
	source, err := c.storedLexemeRanks(ctx, query, types, minimum == ExactTitleName)
	if err != nil {
		return nil, err
	}
	return c.readLexemeRankSource(ctx, source, minimum, limit)
}

func (c *Catalog) readLexemeRankSource(ctx context.Context, source storedLexemeRankSource, minimum core.TitleNameRank, limit int) ([]core.TitleSearchKey, error) {
	if source.sql == "" {
		return nil, nil
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), "SELECT key,name_rank,score FROM ("+source.sql+
		") matches WHERE name_rank>=? ORDER BY name_rank DESC,score DESC,key LIMIT ?", append(source.args, int(minimum), limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []core.TitleSearchKey
	for rows.Next() {
		var hit core.TitleSearchKey
		if err := rows.Scan(&hit.Key, &hit.NameRank, &hit.Score); err != nil {
			return nil, err
		}
		hits = append(hits, hit)
	}
	return hits, rows.Err()
}

// A show-only Vela search can match the exact name of one of its episodes.
// Compile the episode's own admission first. The resulting parent keys then
// pass the ordinary show admission alongside matching show names.
func (c *Catalog) episodeParentSearchRanks(ctx context.Context, query string, filters []core.Filter) (storedLexemeRankSource, error) {
	var episodeFilters []core.Filter
	for _, filter := range filters {
		if filter.Type == core.TypeShow {
			filter.Type = core.TypeEpisode
			episodeFilters = append(episodeFilters, filter)
		}
	}
	if len(episodeFilters) == 0 {
		return storedLexemeRankSource{}, nil
	}
	source, err := c.storedLexemeRanks(ctx, query, []core.MediaType{core.TypeEpisode}, true)
	if err != nil || source.sql == "" {
		return source, err
	}
	where, args, err := c.searchRootAdmission(ctx, episodeFilters, "r.key")
	if err != nil {
		return storedLexemeRankSource{}, err
	}
	source.sql = "SELECT DISTINCT t.show_key AS key,r.name_rank,CAST(1 AS DOUBLE PRECISION) AS score FROM (" +
		source.sql + ") r JOIN catalog_titles t ON t.key=r.key WHERE t.show_key<>0 AND r.name_rank=" +
		fmt.Sprint(ExactTitleName) + " AND " + where
	source.args = append(source.args, args...)
	return source, nil
}
