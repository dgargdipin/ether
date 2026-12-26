package catalog

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("catalog", 38, `CREATE TABLE catalog_owner_tags (key BIGINT NOT NULL, tag TEXT NOT NULL, PRIMARY KEY(key,tag)); CREATE INDEX catalog_owner_tags_value ON catalog_owner_tags(tag,key);`)
}

// maxTitleTags is the most owner tags one title carries.
const maxTitleTags = 16

// maxBulkTagTitles bounds one bulk tag request.
const maxBulkTagTitles = 5000

const ownerTagWriteLock = "catalog-owner-tags"

// NormalizeTag folds an owner tag the way it is stored: trimmed and
// lower-cased. It reports false for an empty or over-long tag.
func NormalizeTag(tag string) (string, bool) {
	tag = strings.ToLower(strings.TrimSpace(tag))
	if tag == "" || strings.ContainsRune(tag, 0) || utf8.RuneCountInString(tag) > 64 {
		return "", false
	}
	return tag, true
}

func normalizeTags(tags []string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		clean, ok := NormalizeTag(tag)
		if !ok {
			return nil, errors.New("invalid tag")
		}
		if !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	slices.Sort(out)
	return out, nil
}

func ownerTagPredicate(tags []string) (string, []any) {
	return ownerTagMatch(tags, "t.key", "t.show_key")
}

func ownerTagMatch(tags []string, keys ...string) (string, []any) {
	condition := ""
	args := make([]any, 0, len(keys)*len(tags))
	if len(tags) > 0 {
		condition = " AND ot.tag IN (" + placeholders(len(tags)) + ")"
	}
	var predicates []string
	for _, key := range keys {
		if key == "" {
			continue
		}
		predicates = append(predicates, "EXISTS (SELECT 1 FROM catalog_owner_tags ot WHERE ot.key="+key+condition+" LIMIT 1 OFFSET 0)")
		for _, tag := range tags {
			args = append(args, strings.ToLower(strings.TrimSpace(tag)))
		}
	}
	return "(" + strings.Join(predicates, " OR ") + ")", args
}

func safetyTagConds(f core.Filter, keys ...string) ([]string, []any) {
	var conds []string
	var args []any
	for _, part := range []struct {
		tags []string
		deny bool
	}{{f.RequireViewerTags, false}, {f.ExcludeTags, true}} {
		if len(part.tags) == 0 {
			continue
		}
		pred, bind := ownerTagMatch(part.tags, keys...)
		if part.deny {
			pred = "NOT " + pred
		}
		conds = append(conds, pred)
		args = append(args, bind...)
	}
	return conds, args
}

// OwnerTagsOf reads only the requested keys using the owner-tag primary key.
// Reading committed tags directly also covers rematches and cluster writes.
func (c *Catalog) OwnerTagsOf(key, showKey core.RatingKey) ([]string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	rows, err := c.db.QueryContext(ctx, `SELECT tag FROM catalog_owner_tags WHERE key IN (?,?)`, int64(key), int64(showKey))
	if err != nil {
		return nil, false
	}
	defer rows.Close()
	var tags []string
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			return nil, false
		}
		tags = append(tags, tag)
	}
	return tags, rows.Err() == nil
}

// OwnerTagCount is one owner tag and how many titles carry it.
type OwnerTagCount struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

// OwnerTagCounts lists every owner tag in use, most used first.
func (c *Catalog) OwnerTagCounts(ctx context.Context) ([]OwnerTagCount, error) {
	query := `SELECT tag,n FROM catalog_owner_tag_counts WHERE n>0 ORDER BY n DESC,tag ASC`
	if ready, err := store.Applied(ctx, c.db, ownerTagCountsBackfill, 1); err != nil {
		return nil, err
	} else if !ready { // An upgrade is still counting the tags.
		query = `SELECT ot.tag, COUNT(*) AS n FROM catalog_owner_tags ot JOIN catalog_titles t ON t.key=ot.key
 GROUP BY ot.tag ORDER BY n DESC, ot.tag ASC`
	}
	rows, err := c.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OwnerTagCount{}
	for rows.Next() {
		var row OwnerTagCount
		if err := rows.Scan(&row.Tag, &row.Count); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (c *Catalog) TitleTags(ctx context.Context, key core.RatingKey) ([]string, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT tag FROM catalog_owner_tags WHERE key=? ORDER BY tag`, int64(key))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tags := []string{}
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			return nil, err
		}
		tags = append(tags, tag)
	}
	return tags, rows.Err()
}

func readTitleTags(ctx context.Context, tx *sql.Tx, key core.RatingKey) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT tag FROM catalog_owner_tags WHERE key=? ORDER BY tag`, int64(key))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tags []string
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			return nil, err
		}
		tags = append(tags, tag)
	}
	return tags, rows.Err()
}

func writeTitleTags(ctx context.Context, tx *sql.Tx, key core.RatingKey, tags []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_owner_tags WHERE key=?`, int64(key)); err != nil {
		return err
	}
	for _, tag := range tags {
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES(?,?)`, int64(key), tag); err != nil {
			return err
		}
	}
	return nil
}

// SetTitleTags writes bounded owner annotations without changing provider facts.
func (c *Catalog) SetTitleTags(ctx context.Context, key core.RatingKey, tags []string) error {
	if len(tags) > maxTitleTags {
		return errors.New("use at most 16 tags")
	}
	clean, err := normalizeTags(tags)
	if err != nil {
		return err
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(c.db), tx, ownerTagWriteLock); err != nil {
		return err
	}
	var present int
	if err = tx.QueryRowContext(ctx, `SELECT 1 FROM catalog_titles WHERE key=?`, int64(key)).Scan(&present); errors.Is(err, sql.ErrNoRows) {
		return core.ErrNotFound
	} else if err != nil {
		return err
	}
	old, err := readTitleTags(ctx, tx, key)
	if err != nil {
		return err
	}
	if slices.Equal(old, clean) {
		return nil
	}
	if err = writeTitleTags(ctx, tx, key, clean); err != nil {
		return err
	}
	if err := store.MaintainPluginShelves(ctx, tx, store.DialectOf(c.db), key); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	c.writeGen.Add(1)
	return nil
}

// BulkTagResult reports a bulk tag edit.
type BulkTagResult struct {
	Changed int `json:"changed"`
	// Skipped lists titles that would carry more than 16 tags or that are
	// not in the catalogue.
	Skipped []string `json:"skipped,omitempty"`
}

// BulkTags adds and removes owner tags on many titles in one transaction.
// A title that would end up with more than 16 tags keeps its tags and is
// reported in Skipped.
func (c *Catalog) BulkTags(ctx context.Context, keys []core.RatingKey, add, remove []string) (BulkTagResult, error) {
	var changed []core.RatingKey
	var out BulkTagResult
	if len(keys) == 0 {
		return out, nil
	}
	if len(keys) > maxBulkTagTitles {
		return out, errors.New("choose at most 5000 titles")
	}
	if len(add) == 0 && len(remove) == 0 {
		return out, errors.New("choose a tag to add or remove")
	}
	if len(add) > maxTitleTags || len(remove) > maxTitleTags {
		return out, errors.New("use at most 16 tags")
	}
	adds, err := normalizeTags(add)
	if err != nil {
		return out, err
	}
	removes, err := normalizeTags(remove)
	if err != nil {
		return out, err
	}
	drop := map[string]bool{}
	for _, tag := range removes {
		drop[tag] = true
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(c.db), tx, ownerTagWriteLock); err != nil {
		return out, err
	}
	seen := map[core.RatingKey]bool{}
	for _, key := range keys {
		if seen[key] {
			continue
		}
		seen[key] = true
		var present int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM catalog_titles WHERE key=?`, int64(key)).Scan(&present); errors.Is(err, sql.ErrNoRows) {
			out.Skipped = append(out.Skipped, key.String())
			continue
		} else if err != nil {
			return BulkTagResult{}, err
		}
		old, err := readTitleTags(ctx, tx, key)
		if err != nil {
			return BulkTagResult{}, err
		}
		var next []string
		for _, tag := range old {
			if !drop[tag] {
				next = append(next, tag)
			}
		}
		next = append(next, adds...)
		slices.Sort(next)
		next = slices.Compact(next)
		if len(next) > maxTitleTags {
			out.Skipped = append(out.Skipped, key.String())
			continue
		}
		if slices.Equal(old, next) {
			continue
		}
		if err := writeTitleTags(ctx, tx, key, next); err != nil {
			return BulkTagResult{}, err
		}
		changed = append(changed, key)
		out.Changed++
	}
	if out.Changed == 0 {
		return out, nil
	}
	if err := store.MaintainPluginShelves(ctx, tx, store.DialectOf(c.db), changed...); err != nil {
		return BulkTagResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return BulkTagResult{}, err
	}
	c.writeGen.Add(1)
	return out, nil
}

// OwnerTagsMany reads committed tags for a batch of title and parent keys.
func (c *Catalog) OwnerTagsMany(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey][]string, error) {
	tags := make(map[core.RatingKey][]string, len(keys))
	if len(keys) == 0 {
		return tags, nil
	}
	filter, args := c.keyMembership("key", false, keys)
	rows, err := c.db.QueryContext(ctx, "SELECT key,tag FROM catalog_owner_tags WHERE "+filter, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var tag string
		if err := rows.Scan(&key, &tag); err != nil {
			return nil, err
		}
		tags[key] = append(tags[key], tag)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tags, nil
}
