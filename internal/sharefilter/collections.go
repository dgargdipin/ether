package sharefilter

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// OwnerCollectionsAvailable allows the catalogue and safety service to run
// in binaries that omit the collections module.
func OwnerCollectionsAvailable(ctx context.Context, db *sql.DB) (bool, error) {
	var available bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM schema_migrations WHERE component='collections' AND version=3
	)`).Scan(&available)
	return available, err
}

// OwnerCollectionMatchSQL matches only shared members of collections
// created by the owner. keySQL is a trusted SQL expression for a movie or show.
func OwnerCollectionMatchSQL(d store.Dialect, keySQL string, labels []string) (string, []any) {
	name := "json_extract(cs.spec_json, '$.name')"
	if d == store.Postgres {
		name = "(cs.spec_json::jsonb->>'name')"
	}
	match, args := collectionMatchSQL(d, name, labels)
	return `EXISTS (
		SELECT 1 FROM collections_members cm JOIN collections_specs cs ON cs.id=cm.spec_id
		WHERE cm.key=` + keySQL + ` AND cm.shared=1
		AND cs.owner_user_id=0 AND cs.builtin=0 AND ` + match + ")", args
}

func collectionMatchSQL(d store.Dialect, name string, labels []string) (string, []any) {
	folded := make([]string, len(labels))
	for i, label := range labels {
		folded[i] = strings.ToLower(strings.TrimSpace(label))
	}
	return store.FoldInSQL(d, "TRIM("+name+")", folded)
}

// CollectionLabelPredicateSQL preserves matching against TMDB collection names
// and adds owner collection membership when keySQL is available.
func CollectionLabelPredicateSQL(d store.Dialect, name, keySQL string, labels []string, deny bool, tagKeys ...string) (string, []any) {
	match, args := collectionMatchSQL(d, name, labels)
	fallback := "TRIM(" + name + ")=''"
	var tagMatch string
	var tagArgs []any
	if len(tagKeys) > 0 {
		tagMatch, tagArgs = OwnerTagMatchSQL(tagKeys, labels)
		if !deny {
			inUse, bind := OwnerTagMatchSQL(nil, labels)
			fallback = "(" + fallback + " AND NOT " + inUse + ")"
			args = append(args, bind...)
		}
	}
	if deny {
		match = "NOT (" + match + ")"
	}
	predicate := "(" + match + " OR " + fallback + ")"
	if tagMatch != "" {
		predicate = joinLabelPredicate(predicate, tagMatch, deny)
		args = append(args, tagArgs...)
	}
	if keySQL != "" {
		ownerMatch, ownerArgs := OwnerCollectionMatchSQL(d, keySQL, labels)
		predicate = joinLabelPredicate(predicate, ownerMatch, deny)
		args = append(args, ownerArgs...)
	}
	return predicate, args
}

func joinLabelPredicate(predicate, match string, deny bool) string {
	if deny {
		return "(" + predicate + " AND NOT " + match + ")"
	}
	return "(" + predicate + " OR " + match + ")"
}

// OwnerTagMatchSQL probes the owner-tag index. With no key expressions it
// reports whether any of the labels is in use as a tag.
func OwnerTagMatchSQL(keys []string, labels []string) (string, []any) {
	where := "ot.tag IN (?" + strings.Repeat(",?", len(labels)-1) + ")"
	var args []any
	if len(keys) > 0 {
		where += " AND ot.key IN (" + strings.Join(keys, ",") + ")"
	}
	for _, label := range labels {
		args = append(args, strings.ToLower(strings.TrimSpace(label)))
	}
	return "EXISTS (SELECT 1 FROM catalog_owner_tags ot WHERE " + where + ")", args
}
