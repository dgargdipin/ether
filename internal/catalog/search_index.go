package catalog

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Title search uses a trigram index, so a substring match costs a lookup of
// the query's trigrams instead of a LIKE over every catalogue row. On SQLite
// it is an external-content FTS5 table kept in step by triggers; on
// PostgreSQL a pg_trgm GIN index, which the planner applies to the same
// ILIKE predicate, when the server has the extension (otherwise searches
// fall back to a scan, as before).
func init() {
	store.Register("catalog", 16, `
CREATE VIRTUAL TABLE catalog_titles_fts USING fts5(title, original_title, content='catalog_titles', content_rowid='key', tokenize='trigram');
INSERT INTO catalog_titles_fts(catalog_titles_fts) VALUES('rebuild');
CREATE TRIGGER catalog_titles_fts_insert AFTER INSERT ON catalog_titles BEGIN
 INSERT INTO catalog_titles_fts(rowid, title, original_title) VALUES (new.key, new.title, new.original_title);
END;
CREATE TRIGGER catalog_titles_fts_delete AFTER DELETE ON catalog_titles BEGIN
 INSERT INTO catalog_titles_fts(catalog_titles_fts, rowid, title, original_title) VALUES ('delete', old.key, old.title, old.original_title);
END;
CREATE TRIGGER catalog_titles_fts_update AFTER UPDATE OF title, original_title ON catalog_titles
WHEN old.title IS NOT new.title OR old.original_title IS NOT new.original_title BEGIN
 INSERT INTO catalog_titles_fts(catalog_titles_fts, rowid, title, original_title) VALUES ('delete', old.key, old.title, old.original_title);
 INSERT INTO catalog_titles_fts(rowid, title, original_title) VALUES (new.key, new.title, new.original_title);
END;
CREATE VIRTUAL TABLE catalog_alt_titles_fts USING fts5(title, content='catalog_alt_titles', tokenize='trigram');
INSERT INTO catalog_alt_titles_fts(catalog_alt_titles_fts) VALUES('rebuild');
CREATE TRIGGER catalog_alt_titles_fts_insert AFTER INSERT ON catalog_alt_titles BEGIN
 INSERT INTO catalog_alt_titles_fts(rowid, title) VALUES (new.rowid, new.title);
END;
CREATE TRIGGER catalog_alt_titles_fts_delete AFTER DELETE ON catalog_alt_titles BEGIN
 INSERT INTO catalog_alt_titles_fts(catalog_alt_titles_fts, rowid, title) VALUES ('delete', old.rowid, old.title);
END;
CREATE TRIGGER catalog_alt_titles_fts_update AFTER UPDATE OF title ON catalog_alt_titles WHEN old.title IS NOT new.title BEGIN
 INSERT INTO catalog_alt_titles_fts(catalog_alt_titles_fts, rowid, title) VALUES ('delete', old.rowid, old.title);
 INSERT INTO catalog_alt_titles_fts(rowid, title) VALUES (new.rowid, new.title);
END;`)
	store.RegisterDialect("catalog", 16, store.Postgres, `
DO $$
BEGIN
 CREATE EXTENSION IF NOT EXISTS pg_trgm;
 CREATE INDEX IF NOT EXISTS catalog_titles_title_trgm ON catalog_titles USING gin (title gin_trgm_ops, original_title gin_trgm_ops);
 CREATE INDEX IF NOT EXISTS catalog_alt_titles_title_trgm ON catalog_alt_titles USING gin (title gin_trgm_ops);
EXCEPTION WHEN OTHERS THEN
 RAISE NOTICE 'catalog: pg_trgm unavailable, title search scans: %', SQLERRM;
END
$$;`)
}

// People search uses a word-prefix index over every credited person's name.
// catalog_person_names holds one row per person (their latest credited name
// and how many credits they have), kept in step with catalog_credits by
// triggers. On SQLite an FTS5 table over it answers "every query word is a
// prefix of a name word"; on PostgreSQL a pg_trgm index serves the same
// candidate lookup.
func init() {
	store.Register("catalog", 17, `
CREATE TABLE catalog_person_names (person_tmdb INTEGER PRIMARY KEY, name TEXT NOT NULL DEFAULT '', credits INTEGER NOT NULL DEFAULT 0);
INSERT INTO catalog_person_names(person_tmdb, name, credits)
 SELECT person_tmdb, MAX(name), COUNT(*) FROM catalog_credits WHERE person_tmdb>0 GROUP BY person_tmdb;
CREATE VIRTUAL TABLE catalog_person_names_fts USING fts5(name, content='catalog_person_names', content_rowid='person_tmdb', tokenize='unicode61 remove_diacritics 0', prefix='1 2 3');
INSERT INTO catalog_person_names_fts(catalog_person_names_fts) VALUES('rebuild');
CREATE TRIGGER catalog_person_names_fts_insert AFTER INSERT ON catalog_person_names BEGIN
 INSERT INTO catalog_person_names_fts(rowid, name) VALUES (new.person_tmdb, new.name);
END;
CREATE TRIGGER catalog_person_names_fts_delete AFTER DELETE ON catalog_person_names BEGIN
 INSERT INTO catalog_person_names_fts(catalog_person_names_fts, rowid, name) VALUES ('delete', old.person_tmdb, old.name);
END;
CREATE TRIGGER catalog_person_names_fts_update AFTER UPDATE OF name ON catalog_person_names WHEN old.name IS NOT new.name BEGIN
 INSERT INTO catalog_person_names_fts(catalog_person_names_fts, rowid, name) VALUES ('delete', old.person_tmdb, old.name);
 INSERT INTO catalog_person_names_fts(rowid, name) VALUES (new.person_tmdb, new.name);
END;
CREATE TRIGGER catalog_person_names_credit_insert AFTER INSERT ON catalog_credits WHEN new.person_tmdb>0 BEGIN
 INSERT INTO catalog_person_names(person_tmdb, name, credits) VALUES (new.person_tmdb, new.name, 1)
 ON CONFLICT(person_tmdb) DO UPDATE SET credits=catalog_person_names.credits+1,
  name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE catalog_person_names.name END;
END;
CREATE TRIGGER catalog_person_names_credit_delete AFTER DELETE ON catalog_credits WHEN old.person_tmdb>0 BEGIN
 UPDATE catalog_person_names SET credits=credits-1 WHERE person_tmdb=old.person_tmdb;
END;
CREATE TRIGGER catalog_person_names_credit_rename AFTER UPDATE OF name ON catalog_credits WHEN new.person_tmdb>0 AND new.name<>'' AND old.name IS NOT new.name BEGIN
 UPDATE catalog_person_names SET name=new.name WHERE person_tmdb=new.person_tmdb;
END;`)
	store.RegisterDialect("catalog", 17, store.Postgres, `
CREATE TABLE catalog_person_names (person_tmdb BIGINT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', credits BIGINT NOT NULL DEFAULT 0);
INSERT INTO catalog_person_names(person_tmdb, name, credits)
 SELECT person_tmdb, MAX(name), COUNT(*) FROM catalog_credits WHERE person_tmdb>0 GROUP BY person_tmdb;
CREATE FUNCTION catalog_person_names_credit_fn() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 IF TG_OP = 'INSERT' THEN
  IF NEW.person_tmdb > 0 THEN
   INSERT INTO catalog_person_names(person_tmdb, name, credits) VALUES (NEW.person_tmdb, NEW.name, 1)
   ON CONFLICT(person_tmdb) DO UPDATE SET credits=catalog_person_names.credits+1,
    name=CASE WHEN EXCLUDED.name<>'' THEN EXCLUDED.name ELSE catalog_person_names.name END;
  END IF;
 ELSIF TG_OP = 'DELETE' THEN
  IF OLD.person_tmdb > 0 THEN
   UPDATE catalog_person_names SET credits=credits-1 WHERE person_tmdb=OLD.person_tmdb;
  END IF;
 ELSIF NEW.person_tmdb > 0 AND NEW.name<>'' AND OLD.name IS DISTINCT FROM NEW.name THEN
  UPDATE catalog_person_names SET name=NEW.name WHERE person_tmdb=NEW.person_tmdb;
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_person_names_credit AFTER INSERT OR DELETE OR UPDATE OF name ON catalog_credits FOR EACH ROW EXECUTE FUNCTION catalog_person_names_credit_fn();
DO $$
BEGIN
 CREATE EXTENSION IF NOT EXISTS pg_trgm;
 CREATE INDEX IF NOT EXISTS catalog_person_names_trgm ON catalog_person_names USING gin (name gin_trgm_ops);
EXCEPTION WHEN OTHERS THEN
 RAISE NOTICE 'catalog: pg_trgm unavailable, people search scans: %', SQLERRM;
END
$$;`)
}

// Browse totals count from an index alone: every browse filters on type,
// browsable, adult and a released date, and the visibility rules probe key
// sets by rowid, so a library-wide count reads one narrow index instead of
// every title row.
func init() {
	store.Register("catalog", 18, `CREATE INDEX catalog_titles_type_browse_count ON catalog_titles(type, browsable, adult, released_ts);`)
}

// Every browse now filters on release_known=1 as well (pre-1970 dates are
// known), and release_known is a generated column the count index did not
// hold, so a library-wide count read every title row again. The index now holds
// it, and sort_title, so the Plex jump bar's per-letter counts read the
// index alone too.
func init() {
	store.Register("catalog", 23, `DROP INDEX IF EXISTS catalog_titles_type_browse_count;
CREATE INDEX catalog_titles_type_browse_count ON catalog_titles(type, browsable, adult, release_known, released_ts, sort_title);`)
}

// titleMatch is the substring match of query against a title's name,
// original name or one of its alternative titles (romanized and regional
// names, so "Sousou no Frieren" finds Frieren). alias qualifies the
// catalogue's columns ("t." or "", meaning catalog_titles itself). On SQLite
// a query of three or more characters with no LIKE metacharacters is answered from
// the trigram index (FTS5 uses the index only without an ESCAPE clause);
// anything else keeps the plain LIKE.
func (c *Catalog) titleMatch(alias, query string) (string, []any) {
	if alias == "" {
		// Qualified, so the alternative-title subquery's key never binds to
		// its own table.
		alias = "catalog_titles."
	}
	like := "%" + escapeLike(query) + "%"
	d := store.DialectOf(c.db)
	if d == store.SQLite && utf8.RuneCountInString(query) >= 3 && !strings.ContainsAny(query, `%_\`) {
		return alias + `key IN (SELECT rowid FROM catalog_titles_fts WHERE title LIKE ? UNION SELECT rowid FROM catalog_titles_fts WHERE original_title LIKE ?
			UNION SELECT a.key FROM catalog_alt_titles a WHERE a.rowid IN (SELECT rowid FROM catalog_alt_titles_fts WHERE title LIKE ?))`, []any{like, like, like}
	}
	op := store.Like(d)
	return "(" + alias + "title " + op + ` ? ESCAPE '\' OR ` + alias + "original_title " + op + ` ? ESCAPE '\' OR EXISTS (SELECT 1 FROM catalog_alt_titles a WHERE a.key=` + alias + "key AND a.title " + op + ` ? ESCAPE '\'))`, []any{like, like, like}
}

// PersonMatch is a credited person a people search may return.
type PersonMatch struct {
	TMDB    int64
	Name    string
	Credits int
}

// MatchPeople returns up to limit credited people, most credited first,
// whose name has a word starting with each of terms (lower-case words, as
// split by the caller). The match is a candidate set: on PostgreSQL it is a
// substring match, so callers recheck names with their own word rules.
func (c *Catalog) MatchPeople(ctx context.Context, terms []string, limit int) ([]PersonMatch, error) {
	if limit <= 0 {
		return nil, nil
	}
	if len(terms) > 0 {
		return c.matchPeople(ctx, terms, limit)
	}
	// No name: the most credited people, from catalog_person_names_credits.
	rows, err := c.db.QueryContext(ctx, `SELECT person_tmdb, name, credits FROM catalog_person_names WHERE credits>0 ORDER BY credits DESC, person_tmdb LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PersonMatch
	for rows.Next() {
		var m PersonMatch
		if err := rows.Scan(&m.TMDB, &m.Name, &m.Credits); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (c *Catalog) matchPeopleSQL(terms []string, limit int) (string, []any) {
	var q string
	var args []any
	if store.DialectOf(c.db) == store.Postgres {
		var conds []string
		for _, term := range terms {
			folded := foldPersonQueryTerm(term)
			if folded == "" {
				continue
			}
			if utf8.RuneCountInString(folded) < 3 {
				conds = append(conds, `(catalog_fold_person_name(name) COLLATE "C") LIKE ? ESCAPE '\'`)
				args = append(args, escapeLike(folded)+"%")
			} else {
				conds = append(conds, `catalog_fold_person_name(name) LIKE ? ESCAPE '\'`)
				args = append(args, "%"+escapeLike(folded)+"%")
			}
		}
		if len(conds) == 0 {
			return `SELECT person_tmdb, name, credits FROM catalog_person_names WHERE FALSE LIMIT ?`, []any{limit}
		}
		q = `SELECT person_tmdb, name, credits FROM catalog_person_names WHERE credits>0 AND ` + strings.Join(conds, " AND ") + ` LIMIT ?`
	} else {
		// The index keeps no positions (detail=none), so every quoted
		// string must be one token: a term the tokenizer would split, such
		// as "o’brien" typed with a curly apostrophe, becomes a prefix per
		// word instead of a phrase FTS5 refuses. Splitting on more than
		// unicode61 does only widens the candidate set callers recheck.
		// Sorting happens in Go on the bounded candidate set so SQLite never
		// materializes a temp B-tree over all FTS postings for broad terms.
		var parts []string
		for _, term := range terms {
			for _, word := range strings.FieldsFunc(term, func(r rune) bool {
				return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.Is(unicode.Co, r)
			}) {
				parts = append(parts, `"`+word+`"*`)
			}
		}
		if len(parts) == 0 {
			return `SELECT person_tmdb, name, credits FROM catalog_person_names WHERE 0 LIMIT ?`, []any{limit}
		}
		args = append(args, strings.Join(parts, " "))
		q = `SELECT p.person_tmdb, p.name, p.credits FROM catalog_person_names_fts f JOIN catalog_person_names p ON p.person_tmdb=f.rowid
			WHERE catalog_person_names_fts MATCH ? AND p.credits>0 LIMIT ?`
	}
	args = append(args, limit)
	return q, args
}

// MatchLibraryPeople selects people from indexed credits on titles matching
// the same catalogue predicate as a library page. The returned key is a
// representative in-scope credit, chosen deterministically for each person.
func (c *Catalog) MatchLibraryPeople(ctx context.Context, f core.Filter, terms []string, limit int) ([]core.LibraryPersonCredit, error) {
	if err := c.ensureCatalogueSources(ctx, f); err != nil {
		return nil, err
	}
	where, args, err := c.browseWhere(c.viewerPaging(ctx, f))
	if err != nil {
		return nil, err
	}
	var query string
	if f.CollectionMembers != 0 || f.IncludeKeys != nil {
		// Join the fixed membership or the personal shelf's title keys
		// against indexed credits before applying the person limit.
		nameMatch := ""
		if len(terms) > 0 {
			names, nameArgs := c.matchPeopleSQL(terms, limit)
			nameMatch = " AND cr.person_tmdb IN (SELECT names.person_tmdb FROM (" + strings.TrimSuffix(names, " LIMIT ?") + ") names)"
			args = append(args, nameArgs[:len(nameArgs)-1]...)
		}
		query = `SELECT cr.person_tmdb, MIN(t.key)
			FROM catalog_titles t JOIN catalog_credits cr ON cr.key=t.key
			WHERE ` + where + ` AND cr.person_tmdb>0 AND cr.name<>''` + nameMatch + `
			GROUP BY cr.person_tmdb ORDER BY COUNT(DISTINCT t.key) DESC, cr.person_tmdb LIMIT ?`
	} else {
		// As with global people search, bound the name-index candidate
		// window independently of the number of titles in the library.
		const candidateLimit = 500
		names := `SELECT person_tmdb, name, credits FROM catalog_person_names
			WHERE credits>0 ORDER BY credits DESC, person_tmdb LIMIT ?`
		nameArgs := []any{candidateLimit}
		if len(terms) > 0 {
			names, nameArgs = c.matchPeopleSQL(terms, candidateLimit)
		}
		query = `WITH names AS (` + names + `), proofs AS (
			SELECT names.person_tmdb, names.credits, (
				SELECT cr.key FROM catalog_credits cr JOIN catalog_titles t ON t.key=cr.key
				WHERE cr.person_tmdb=names.person_tmdb AND cr.name<>'' AND ` + where + `
				ORDER BY cr.key LIMIT 1
			) AS credit_key FROM names
		) SELECT person_tmdb, credit_key FROM proofs WHERE credit_key IS NOT NULL
		ORDER BY credits DESC, person_tmdb LIMIT ?`
		args = append(nameArgs, args...)
	}
	args = append(args, limit)
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.LibraryPersonCredit
	for rows.Next() {
		var credit core.LibraryPersonCredit
		if err := rows.Scan(&credit.PersonID, &credit.Key); err != nil {
			return nil, err
		}
		out = append(out, credit)
	}
	return out, rows.Err()
}

// SearchPeople returns up to limit credited people matching terms, most credited first.
func (c *Catalog) SearchPeople(ctx context.Context, terms []string, limit int) ([]core.Person, error) {
	if len(terms) == 0 {
		return nil, nil
	}
	matches, err := c.MatchPeople(ctx, terms, limit)
	if err != nil || len(matches) == 0 {
		return nil, err
	}
	out := make([]core.Person, len(matches))
	for i, m := range matches {
		out[i] = core.Person{TMDB: m.TMDB, Name: m.Name}
	}
	return out, nil
}

// PersonCreditKeys returns up to limit titles of types that credit person,
// most popular first. Like the credit walk it replaces, it includes titles
// opened on demand (not browsable); callers apply the viewer's visibility.
func (c *Catalog) PersonCreditKeys(ctx context.Context, person int64, types []core.MediaType, limit int) ([]core.RatingKey, error) {
	if person <= 0 || limit <= 0 || len(types) == 0 {
		return nil, nil
	}
	q, args := personCreditKeysSQL(person, types, limit)
	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.RatingKey
	for rows.Next() {
		var key int64
		var popularity float64
		if err := rows.Scan(&key, &popularity); err != nil {
			return nil, err
		}
		out = append(out, core.RatingKey(key))
	}
	return out, rows.Err()
}

// PersonCreditForms returns the distinct forms (name, and whether a
// portrait is attached) a person's credits take on titles of types, with
// PersonCreditKeys' title gate. It reads the person's own credit index,
// never the library, and returns a handful of rows however many titles
// credit them.
func (c *Catalog) PersonCreditForms(ctx context.Context, person int64, types []core.MediaType) ([]core.PersonCreditForm, error) {
	if person <= 0 || len(types) == 0 {
		return nil, nil
	}
	in, args := personTypeArgs(person, types)
	rows, err := c.db.QueryContext(ctx, `SELECT DISTINCT cr.name, CASE WHEN cr.thumb<>'' THEN 1 ELSE 0 END FROM catalog_credits cr JOIN catalog_titles t ON t.key=cr.key
		WHERE cr.person_tmdb=? AND t.adult=0 AND t.type IN (`+in+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.PersonCreditForm
	for rows.Next() {
		var form core.PersonCreditForm
		var portrait int
		if err := rows.Scan(&form.Name, &portrait); err != nil {
			return nil, err
		}
		form.Portrait = portrait != 0
		out = append(out, form)
	}
	return out, rows.Err()
}

// PersonFormKeys returns up to limit keys after after, ascending, of the
// titles of types that credit person in one of forms, with
// PersonCreditKeys' title gate.
func (c *Catalog) PersonFormKeys(ctx context.Context, person int64, types []core.MediaType, forms []core.PersonCreditForm, after core.RatingKey, limit int) ([]core.RatingKey, error) {
	if person <= 0 || len(types) == 0 || len(forms) == 0 || limit <= 0 {
		return nil, nil
	}
	in, args := personTypeArgs(person, types)
	var portrait, plain []string
	var portraitArgs, plainArgs []any
	for _, form := range forms {
		if form.Portrait {
			portrait, portraitArgs = append(portrait, "?"), append(portraitArgs, form.Name)
		} else {
			plain, plainArgs = append(plain, "?"), append(plainArgs, form.Name)
		}
	}
	var match []string
	if len(portrait) > 0 {
		match = append(match, `(cr.thumb<>'' AND cr.name IN (`+strings.Join(portrait, ",")+`))`)
		args = append(args, portraitArgs...)
	}
	if len(plain) > 0 {
		match = append(match, `(cr.thumb='' AND cr.name IN (`+strings.Join(plain, ",")+`))`)
		args = append(args, plainArgs...)
	}
	args = append(args, int64(after), limit)
	rows, err := c.db.QueryContext(ctx, `SELECT DISTINCT cr.key FROM catalog_credits cr JOIN catalog_titles t ON t.key=cr.key
		WHERE cr.person_tmdb=? AND t.adult=0 AND t.type IN (`+in+`) AND (`+strings.Join(match, " OR ")+`) AND cr.key>?
		ORDER BY cr.key LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.RatingKey
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out = append(out, core.RatingKey(key))
	}
	return out, rows.Err()
}

func personTypeArgs(person int64, types []core.MediaType) (string, []any) {
	in := make([]string, 0, len(types))
	args := []any{person}
	for _, t := range types {
		in = append(in, "?")
		args = append(args, string(t))
	}
	return strings.Join(in, ","), args
}

// PersonByTMDB resolves one TMDB person from their credits: the person's
// name and portrait, the credit kinds they hold ("cast", "director",
// "writer", "crew", in that order) and a title key carrying the portrait
// credit (for per-title person image routes). It returns core.ErrNotFound
// when the catalogue credits nobody under that id. Both reads ride the
// catalog_credits_person index, so the cost scales with the person's own
// credits, never with the library.
func (c *Catalog) PersonByTMDB(ctx context.Context, person int64) (core.Person, []string, core.RatingKey, error) {
	if person <= 0 {
		return core.Person{}, nil, 0, core.ErrNotFound
	}
	rows, err := c.db.QueryContext(ctx, `SELECT DISTINCT kind FROM catalog_credits WHERE person_tmdb=?`, person)
	if err != nil {
		return core.Person{}, nil, 0, err
	}
	kindSet := map[string]bool{}
	for rows.Next() {
		var kind string
		if err := rows.Scan(&kind); err != nil {
			_ = rows.Close()
			return core.Person{}, nil, 0, err
		}
		kindSet[kind] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return core.Person{}, nil, 0, err
	}
	_ = rows.Close()
	if len(kindSet) == 0 {
		return core.Person{}, nil, 0, core.ErrNotFound
	}
	kinds := make([]string, 0, len(kindSet))
	for _, k := range []string{"cast", "director", "writer", "crew"} {
		if kindSet[k] {
			kinds = append(kinds, k)
		}
	}
	if len(kinds) == 0 {
		return core.Person{}, nil, 0, core.ErrNotFound
	}
	// The portrait must come from a credit of the primary kind, because
	// per-title person image routes only serve a portrait for the kind
	// that title credits. Crew portraits have no such route.
	var name, thumb string
	var key int64
	if kinds[0] != "crew" {
		_ = c.db.QueryRowContext(ctx, `SELECT thumb, key FROM catalog_credits WHERE person_tmdb=? AND kind=? AND thumb<>'' LIMIT 1`, person, kinds[0]).Scan(&thumb, &key)
	}
	err = c.db.QueryRowContext(ctx, `SELECT name FROM catalog_credits WHERE person_tmdb=? AND name<>'' LIMIT 1`, person).Scan(&name)
	if err != nil {
		err = c.db.QueryRowContext(ctx, `SELECT name FROM catalog_credits WHERE person_tmdb=? LIMIT 1`, person).Scan(&name)
	}
	if err != nil {
		return core.Person{}, nil, 0, err
	}
	return core.Person{TMDB: person, Name: name, ThumbPath: thumb}, kinds, core.RatingKey(key), nil
}

func personCreditKeysSQL(person int64, types []core.MediaType, limit int) (string, []any) {
	in := make([]string, 0, len(types))
	args := []any{person}
	for _, t := range types {
		in = append(in, "?")
		args = append(args, string(t))
	}
	args = append(args, limit)
	q := `SELECT DISTINCT t.key, t.popularity FROM catalog_credits cr CROSS JOIN catalog_titles t
		WHERE t.key=cr.key AND cr.person_tmdb=? AND t.adult=0 AND t.type IN (` + strings.Join(in, ",") + `)
		ORDER BY t.popularity DESC, t.key LIMIT ?`
	return q, args
}
