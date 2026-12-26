package catalog

import (
	"context"
	"encoding/gob"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	// Two 256-key heads for each of at most 3,500 phrases fit in 14 MiB.
	shortChildHeadSize = 256
	shortChildPhrases  = 3500
)

type shortChildMatches struct {
	Seasons  []core.RatingKey
	Episodes []core.RatingKey
}

type shortChildIndex map[string]*shortChildMatches

func (ix shortChildIndex) candidates(query string, seasons, episodes bool) ([]core.RatingKey, bool) {
	if ix == nil || utf8.RuneCountInString(query) > 2 {
		return nil, false
	}
	if head := ix[strings.ToLower(query)]; head != nil {
		if !seasons {
			return head.Episodes, true
		}
		if !episodes {
			return head.Seasons, true
		}
		out := make([]core.RatingKey, 0, len(head.Seasons)+len(head.Episodes))
		out = append(out, head.Seasons...)
		out = append(out, head.Episodes...)
		return out, true
	}
	return nil, true
}

func (ix shortChildIndex) add(phrase string, season bool, key core.RatingKey) {
	head := ix[phrase]
	if head == nil {
		if len(ix) >= shortChildPhrases {
			return
		}
		head = &shortChildMatches{}
		ix[strings.Clone(phrase)] = head
	}
	keys := &head.Episodes
	if season {
		keys = &head.Seasons
	}
	if n := len(*keys); n < shortChildHeadSize && (n == 0 || (*keys)[n-1] != key) {
		*keys = append(*keys, key)
	}
}

func (ix shortChildIndex) addName(name string, season bool, key core.RatingKey) {
	name = strings.ToLower(name)
	for i := range name {
		_, width := utf8.DecodeRuneInString(name[i:])
		end := i + width
		ix.add(name[i:end], season, key)
		if end < len(name) {
			_, width := utf8.DecodeRuneInString(name[end:])
			ix.add(name[i:end+width], season, key)
		}
	}
}

// buildShortChildIndex ranks the literal season and episode substrings at
// snapshot build time. Serving search only reads the selected key heads.
func (c *Catalog) buildShortChildIndex(ctx context.Context) (shortChildIndex, error) {
	altTitles := `LEFT JOIN catalog_alt_titles a ON a.key=t.key`
	if store.DialectOf(c.db) == store.Postgres {
		// Keep the alternate-title read keyed by each eligible child. OFFSET 0
		// prevents PostgreSQL from flattening it into a whole-table hash join.
		altTitles = `LEFT JOIN LATERAL (
			SELECT title FROM catalog_alt_titles WHERE key=t.key OFFSET 0
		) a ON TRUE`
	}
	rows, err := c.db.QueryContext(ctx, `
		SELECT t.key, t.type, t.title, t.original_title, COALESCE(a.title, '')
			FROM catalog_titles t `+altTitles+`
		WHERE t.type IN ('season','episode') AND t.adult=0 AND `+searchWithoutAlias("t.key")+`
		ORDER BY t.popularity DESC, t.key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ix := make(shortChildIndex)
	for rows.Next() {
		var key core.RatingKey
		var typ, title, original, alias string
		if err := rows.Scan(&key, &typ, &title, &original, &alias); err != nil {
			return nil, err
		}
		season := typ == string(core.TypeSeason)
		ix.addName(title, season, key)
		if original != title {
			ix.addName(original, season, key)
		}
		if alias != title && alias != original {
			ix.addName(alias, season, key)
		}
	}
	return ix, rows.Err()
}

// The heads are derived from the same local catalogue and stored beside its
// tail snapshot. A changed catalogue or a missing file rebuilds them off the
// request path.
const shortChildSnapshotName = "search-children-v1.gob"
const maxShortChildSnapshotBytes = 16 << 20

type shortChildSnapshot struct {
	Revision int64
	Heads    shortChildIndex
}

func (c *Catalog) loadShortChildIndex(ctx context.Context) (shortChildIndex, error) {
	if c.tail.dir == "" {
		return c.buildShortChildIndex(ctx)
	}
	var revision int64
	readRevision := func(rev *int64) error {
		return c.db.QueryRowContext(ctx, "SELECT generation FROM viewer_policy_generation WHERE id=1").Scan(rev)
	}
	if err := readRevision(&revision); err != nil {
		return c.buildShortChildIndex(ctx)
	}
	name := filepath.Join(c.tail.dir, shortChildSnapshotName)
	if ix := readShortChildSnapshot(name, revision); ix != nil {
		return ix, nil
	}
	ix, err := c.buildShortChildIndex(ctx)
	if err != nil {
		return nil, err
	}
	var after int64
	if err := readRevision(&after); err == nil && after == revision {
		if err := writeShortChildSnapshot(name, shortChildSnapshot{Revision: revision, Heads: ix}); err != nil {
			c.log.Debug("catalog: persist short child search snapshot", "err", err)
		}
	}
	return ix, nil
}

func readShortChildSnapshot(name string, revision int64) shortChildIndex {
	f, err := os.Open(name)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() > maxShortChildSnapshotBytes {
		return nil
	}
	var snap shortChildSnapshot
	if err := gob.NewDecoder(io.LimitReader(f, maxShortChildSnapshotBytes)).Decode(&snap); err != nil || snap.Revision != revision || len(snap.Heads) > shortChildPhrases {
		return nil
	}
	for phrase, head := range snap.Heads {
		if head == nil || phrase == "" || utf8.RuneCountInString(phrase) > 2 || len(head.Seasons) > shortChildHeadSize || len(head.Episodes) > shortChildHeadSize {
			return nil
		}
	}
	return snap.Heads
}

func writeShortChildSnapshot(name string, snap shortChildSnapshot) error {
	dir := filepath.Dir(name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".search-children-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = gob.NewEncoder(f).Encode(snap)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), name)
}

// childSearchAnchors returns two disjoint title fragments suitable for the
// literal trigram indexes. A single spelling error can leave either intact.
func childSearchAnchors(words []string) []string {
	var first, second []rune
	for _, word := range words {
		runes := []rune(word)
		if len(runes) > len(first) {
			first, second = runes, first
		} else if len(runes) > len(second) {
			second = runes
		}
	}
	if len(first) >= 6 {
		mid := len(first) / 2
		return []string{string(first[:mid]), string(first[mid:])}
	}
	if len(second) >= 3 {
		return []string{string(first), string(second)}
	}
	return nil
}
