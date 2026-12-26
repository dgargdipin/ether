package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"golang.org/x/text/cases"
)

const cardNameColumn = `ALTER TABLE collections_specs ADD COLUMN card_name_folded TEXT NOT NULL DEFAULT '';
DROP INDEX collections_card_name;`

func init() {
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		ddl := cardNameColumn +
			`CREATE INDEX collections_card_name ON collections_specs (` + cardNameOrder(dialect) + `,id)
			WHERE browse_mode<>0 AND owner_user_id=0;`
		store.RegisterDialect("collections", 33, dialect, ddl)
		apply := func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, ddl); err != nil {
				return err
			}
			return backfillFoldedCardNames(ctx, tx)
		}
		if dialect == store.Postgres {
			store.RegisterPostgresApply("collections", 33, apply)
		} else {
			store.RegisterSQLiteApply("collections", 33, apply)
		}
	}
}

var foldCardName = cases.Fold()

func foldedCardName(raw string) string {
	var doc struct {
		Name string `json:"name"`
	}
	if json.Unmarshal([]byte(raw), &doc) != nil {
		return ""
	}
	return foldCardName.String(doc.Name)
}

func backfillFoldedCardNames(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,spec_json FROM collections_specs`)
	if err != nil {
		return err
	}
	type entry struct {
		id   int64
		name string
	}
	var names []entry
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		if folded := foldedCardName(raw); folded != "" {
			names = append(names, entry{id, folded})
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range names {
		if _, err := tx.ExecContext(ctx, `UPDATE collections_specs SET card_name_folded=? WHERE id=?`, name.name, name.id); err != nil {
			return err
		}
	}
	return nil
}

func cardNameOrder(dialect store.Dialect) string {
	if dialect == store.Postgres {
		return `card_name_folded COLLATE "C"`
	}
	return `card_name_folded COLLATE BINARY`
}

func (s *Service) collectionCardPrefixKeys(ctx context.Context, prefix string, limit int, admission string, admittedArgs []any) ([]core.RatingKey, error) {
	name := cardNameOrder(store.DialectOf(s.db))
	seek := name + ">=?"
	args := []any{prefix}
	if upper := nextCollectionPrefix(prefix); upper != "" {
		seek += " AND " + name + "<?"
		args = append(args, upper)
	}
	if admission != "" {
		seek += " AND (" + admission + ")"
		args = append(args, admittedArgs...)
	}
	query := "SELECT id FROM collections_specs WHERE browse_mode<>0 AND owner_user_id=0 AND " + seek + " ORDER BY " + name + ",id"
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		keys = append(keys, core.SmartKey(id))
	}
	return keys, rows.Err()
}

// FindCollectionCardKeys returns the first batch of matching collection IDs.
func (s *Service) FindCollectionCardKeys(ctx context.Context, prefix string, limit int) ([]core.RatingKey, error) {
	if prefix == "" || limit <= 0 {
		return nil, nil
	}
	return s.collectionCardPrefixKeys(ctx, foldCardName.String(prefix), min(limit, core.MaxCollectionCards), "", nil)
}

// WithPluginCardPolicy installs the indexed plugin-library viewer predicate.
func WithPluginCardPolicy(policy func(context.Context, *core.User) (string, []any, error)) Option {
	return func(s *Service) { s.pluginCardPolicy = policy }
}

type cardMembershipPredicate interface {
	CollectionCardMemberExists(context.Context, core.Filter, int64) (string, []any, error)
	CollectionCardFacetExists(context.Context, core.Filter, string, string) (string, []any, error)
}

// Ether rows have no collection build. Resolve the authored placements once
// before selecting the SQL page. Their number is independent of title count.
func (s *Service) generatedPrefixCards(ctx context.Context, viewer *core.User, prefix, sourceKind string) (map[core.RatingKey]*core.Collection, error) {
	keys, err := s.collectionCardPrefixKeys(ctx, prefix, 0, sourceKind, nil)
	if err != nil {
		return nil, err
	}
	return s.CollectionCardHeaders(ctx, viewer, keys)
}

func (s *Service) cardPrefixAdmission(ctx context.Context, viewer *core.User, generated string, firstSource string) (string, []any, error) {
	source, ok := s.cat.(cardMembershipPredicate)
	if !ok {
		return "", nil, nil
	}
	d := store.DialectOf(s.db)
	doc := func(key string) string { return store.JSONText(d, "spec_json", key) }
	rule := func(key string) string { return "json_extract(spec_json,'$.rules[0]." + key + "')" }
	ruleString := "json_type(spec_json,'$.rules[0].value')='text'"
	rotateSize := "json_extract(spec_json,'$.rotate.size')"
	scopeRows := "json_each(spec_json,'$.contentScope')"
	count := func(key string) string { return "COALESCE(json_array_length(spec_json,'$." + key + "'),0)" }
	if d == store.Postgres {
		rule = func(key string) string { return "(CAST(spec_json AS json)->'rules'->0->>'" + key + "')" }
		ruleString = "json_typeof(CAST(spec_json AS json)->'rules'->0->'value')='string'"
		rotateSize = "CAST(CAST(spec_json AS json)->'rotate'->>'size' AS INTEGER)"
		scope := "CAST(spec_json AS json)->'contentScope'"
		scopeRows = "json_array_elements_text(CASE WHEN json_typeof(" + scope + ")='array' THEN " + scope + " ELSE CAST('[]' AS json) END)"
		count = func(key string) string {
			value := "CAST(spec_json AS json)->'" + key + "'"
			return "(CASE WHEN json_typeof(" + value + ")='array' THEN json_array_length(" + value + ") ELSE 0 END)"
		}
	}
	facet := "(COALESCE(CASE WHEN CAST(" + doc("localOnly") + " AS TEXT) IN ('true','1') AND " +
		doc("match") + "='all' AND " + doc("sort") + "='popularity' AND CAST(" + doc("sortDesc") + " AS TEXT) IN ('true','1') AND " +
		firstSource + "='catalog' AND " + count("sources") + "=1 AND " + count("rules") + "=1 AND " +
		count("exclude") + "=0 AND " + count("excludeKeys") + "=0 AND NOT EXISTS (SELECT 1 FROM " +
		scopeRows + " sc WHERE sc.value LIKE 'library:%') AND COALESCE(" + rotateSize + ",0)<=0 AND COALESCE(" + doc("releaseMode") + ",'') NOT IN ('mixed','upcoming') AND " +
		"browse_type<>'mixed' AND " + rule("field") + " IN ('genre','studio') AND " + rule("op") + " IN ('is','in') AND " +
		ruleString + " THEN 1 ELSE 0 END,0)=1)"
	predicates := []string{"0=1"}
	var args []any
	if s.pluginCardPolicy == nil {
		predicates = append(predicates, "EXISTS (SELECT 1 FROM collections_plugin_members p WHERE p.spec_id=collections_specs.id)")
	} else {
		policy, bind, err := s.pluginCardPolicy(ctx, viewer)
		if err != nil {
			return "", nil, err
		}
		var watchState *state.State
		if cur, ok := s.stateDep().(*state.State); ok {
			watchState = cur
		}
		watchJoin, watchArg := watchState.ViewerWatchLeftJoin("w", "cm.key", viewer.ID)
		mode := "COALESCE(" + doc("releaseMode") + ",'')"
		days := "COALESCE(" + store.JSONInt(d, "spec_json", "lookaheadDays") + ",0)"
		predicates = append(predicates, `(build_hash<>'' AND EXISTS (
			SELECT 1 FROM collections_plugin_members p
			JOIN plugin_items i ON i.item_ref=p.item_ref
			JOIN collections_members cm ON cm.spec_id=p.spec_id AND cm.pos=p.pos
			`+watchJoin+`
			WHERE p.spec_id=collections_specs.id AND `+catalog.CollectionCardPersonalPredicate(d, "p.shared")+`
			AND (`+mode+` NOT IN ('mixed','upcoming') OR (
				(i.released>0 OR `+mode+`='mixed') AND i.released<=?+86400*`+days+` AND
				(`+mode+`<>'upcoming' OR i.released>?)))
			AND (`+policy+`)))`)
		now := s.now().Unix()
		args = append(args, watchArg, now, now)
		args = append(args, bind...)
	}

	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		filter, fits, err := s.cardFilter(ctx, viewer, typ)
		if err != nil {
			return "", nil, err
		}
		if !fits {
			continue
		}
		filter.Group = nil
		member, bind, err := source.CollectionCardMemberExists(ctx, filter, viewer.ID)
		if err != nil {
			return "", nil, err
		}
		facetMember, facetArgs, err := source.CollectionCardFacetExists(ctx, filter, rule("field"), rule("value"))
		if err != nil {
			return "", nil, err
		}
		predicates = append(predicates, "(browse_type IN (?,'mixed') AND (("+facet+" AND "+facetMember+") OR (NOT "+facet+
			" AND build_hash<>'' AND "+member+")))")
		args = append(args, typ)
		args = append(args, facetArgs...)
		args = append(args, bind...)
	}
	return "NOT (" + generated + ") AND (" + strings.Join(predicates, " OR ") + ")", args, nil
}

// FindCollectionCards returns ordered, viewer-visible Home cards. The cap
// applies to usable cards, so empty or invisible matches cannot take slots.
func (s *Service) FindCollectionCards(ctx context.Context, viewer *core.User, prefix string, limit int) ([]core.Collection, error) {
	if prefix == "" || limit <= 0 || viewer == nil || s.cardFilter == nil {
		return nil, nil
	}
	if _, ok := s.cat.(cardSampleSource); !ok {
		return nil, nil
	}
	prefix = foldCardName.String(prefix)
	limit = min(limit, core.MaxCollectionCards)
	ctx = core.WithCatalogViewer(ctx, viewer)
	fail := func(err error) ([]core.Collection, error) {
		responseexpiry.Note(ctx, s.now())
		return nil, err
	}
	dialect := store.DialectOf(s.db)
	firstSource := "json_extract(spec_json,'$.sources[0].kind')"
	if dialect == store.Postgres {
		firstSource = "(CAST(spec_json AS json)->'sources'->0->>'kind')"
	}
	generated := "COALESCE(" + firstSource + ",'') LIKE '" + etherRowPrefix + "%'"
	generatedCards, err := s.generatedPrefixCards(ctx, viewer, prefix, generated)
	if err != nil {
		return fail(err)
	}
	admission, args, err := s.cardPrefixAdmission(ctx, viewer, generated, firstSource)
	if err != nil {
		return fail(err)
	}
	if len(generatedCards) != 0 && admission != "" {
		ids := make([]core.RatingKey, 0, len(generatedCards))
		for key := range generatedCards {
			ids = append(ids, core.RatingKey(key.TMDB()))
		}
		set, bind := store.IntegerKeyRows(dialect, ids)
		admission = "(" + admission + ") OR id IN (" + set + ")"
		args = append(args, bind)
	}
	keys, err := s.collectionCardPrefixKeys(ctx, prefix, limit, admission, args)
	if err != nil {
		return fail(err)
	}
	var persisted []core.RatingKey
	for _, key := range keys {
		if generatedCards[key] == nil {
			persisted = append(persisted, key)
		}
	}
	headers, err := s.CollectionCardHeaders(ctx, viewer, persisted)
	if err != nil {
		return fail(err)
	}
	// The SQL page owns admission. Header hydration can lose its artwork
	// sample when a member changes after selection. Retain the saved card
	// in that case; the card's item endpoint authorizes its own fresh page.
	var ids []int64
	if admission != "" && s.pluginCardPolicy != nil {
		for _, key := range persisted {
			ids = append(ids, key.TMDB())
		}
	}
	if len(ids) != 0 {
		rows, err := s.rowsByIDs(ctx, ids)
		if err != nil {
			return fail(err)
		}
		for _, row := range rows {
			if headers[row.key()] != nil {
				continue
			}
			card := s.collectionWithArt(ctx, row, "", nil, nil)
			card.ChildCount = 1
			if viewer.IsOwner {
				card.ChildCount = max(1, row.itemCount)
				if card.RankedTop10 {
					card.ChildCount = min(card.ChildCount, 10)
				}
			}
			headers[row.key()] = &card
		}
	}
	cards := make([]core.Collection, 0, len(keys))
	for _, key := range keys {
		card := headers[key]
		if generated := generatedCards[key]; generated != nil {
			card = generated
		}
		if card != nil {
			cards = append(cards, *card)
		}
	}

	return cards, nil
}

// nextCollectionPrefix gives the exclusive upper bound of a prefix in byte order.
func nextCollectionPrefix(prefix string) string {
	for prefix != "" {
		last, size := utf8.DecodeLastRuneInString(prefix)
		prefix = prefix[:len(prefix)-size]
		if last < utf8.MaxRune {
			last++
			if last == 0xD800 {
				last = 0xE000
			}
			return prefix + string(last)
		}
	}
	return ""
}
