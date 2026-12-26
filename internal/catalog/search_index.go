package catalog

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/namematch"
	"github.com/braedonsaunders/ether/internal/store"
)

// Title search uses a trigram index. SQLite maintains FTS5 with triggers.
// PostgreSQL uses the original GIN indexes for ASCII queries and folded GIN
// keys for Unicode queries once those indexes are ready.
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
	store.RegisterDialect("catalog", 16, store.Postgres, store.PostgresTrigramDDL(
		`CREATE INDEX IF NOT EXISTS catalog_titles_title_trgm ON catalog_titles USING gin (title %1$s, original_title %1$s)`,
		`CREATE INDEX IF NOT EXISTS catalog_alt_titles_title_trgm ON catalog_alt_titles USING gin (title %1$s)`,
	))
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
CREATE TRIGGER catalog_person_names_credit AFTER INSERT OR DELETE OR UPDATE OF name ON catalog_credits FOR EACH ROW EXECUTE FUNCTION catalog_person_names_credit_fn();`+
		store.PostgresTrigramDDL(`CREATE INDEX IF NOT EXISTS catalog_person_names_trgm ON catalog_person_names USING gin (name %1$s)`))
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

// Keep stale index entries and SQL fallback results from returning a redirect.
func searchWithoutAlias(keyColumn string) string {
	return "NOT EXISTS (SELECT 1 FROM catalog_identity_alias a WHERE a.old_key=" + keyColumn + " LIMIT 1 OFFSET 0)"
}

// titleMatch is the substring match of query against a title's name,
// original name or one of its alternative titles (romanized and regional
// names, so "Sousou no Frieren" finds Frieren). alias qualifies the
// catalogue's columns ("t." or "", meaning catalog_titles itself). For queries
// that provide trigrams, PostgreSQL splits the alternatives into a UNION so
// each leg can use its GIN index. SQLite uses FTS5 for plain terms of three or
// more characters.
func (c *Catalog) titleMatch(alias, query string) (string, []any) {
	return titleMatchForDialect(store.DialectOf(c.db), alias, query, c.pgSearchReady.Load())
}

func titleMatchForDialect(d store.Dialect, alias, query string, postgresFold bool) (string, []any) {
	if alias == "" {
		// Qualified, so the alternative-title subquery's key never binds to
		// its own table.
		alias = "catalog_titles."
	}
	like := "%" + escapeLike(query) + "%"
	if d == store.SQLite && sqliteTrigramMatch(query) {
		return alias + `key IN (SELECT rowid FROM catalog_titles_fts WHERE title LIKE ? UNION SELECT rowid FROM catalog_titles_fts WHERE original_title LIKE ?
			UNION SELECT a.key FROM catalog_alt_titles a WHERE a.rowid IN (SELECT rowid FROM catalog_alt_titles_fts WHERE title LIKE ?))`, []any{like, like, like}
	}
	if d == store.Postgres {
		if postgresTitleHasTrigrams(query, postgresFold) {
			primary, alternate, primaryArgs, alternateArgs := postgresTitlePredicates("", query, postgresFold)
			return alias + `key IN (SELECT key FROM catalog_titles WHERE ` + primary + `
				UNION SELECT a.key FROM catalog_alt_titles a WHERE ` + alternate + `)`, append(primaryArgs, alternateArgs...)
		}
	}
	return titleMatchRow(d, alias, query, postgresFold)
}

func titleMatchRow(d store.Dialect, alias, query string, postgresFold bool) (string, []any) {
	if d == store.Postgres {
		return postgresTitleMatchRow(alias, query, postgresFold)
	}
	like := "%" + escapeLike(query) + "%"
	op := store.Like(d)
	return "(" + alias + "title " + op + ` ? ESCAPE '\' OR ` + alias + "original_title " + op + ` ? ESCAPE '\' OR EXISTS (SELECT 1 FROM catalog_alt_titles a WHERE a.key=` + alias + "key AND a.title " + op + ` ? ESCAPE '\'))`, []any{like, like, like}
}

func postgresTitleHasTrigrams(query string, folded bool) bool {
	if folded && !store.IsASCII(query) {
		// Two UTF-8 bytes give four hex digits, even for a single non-ASCII rune.
		return len(strings.ToLower(query)) >= 2
	}
	return utf8.RuneCountInString(query) >= 3
}

func postgresTitlePredicates(alias, query string, folded bool) (primary, alternate string, primaryArgs, alternateArgs []any) {
	if !folded || store.IsASCII(query) {
		like := "%" + escapeLike(query) + "%"
		return `(` + alias + `title ILIKE ? ESCAPE '\' OR ` + alias + `original_title ILIKE ? ESCAPE '\')`,
			`a.title ILIKE ? ESCAPE '\'`, []any{like, like}, []any{like}
	}
	needle := strings.ToLower(query)
	match := func(col string) (string, []any) {
		value := `ether_search_lower(` + col + `)`
		if len(needle) >= 2 {
			return `(ether_search_key(` + value + `) LIKE ? AND strpos(` + value + `,?)>0)`, []any{store.PostgresSearchPattern(needle), needle}
		}
		return `strpos(` + value + `,?)>0`, []any{needle}
	}
	title, titleArgs := match(alias + "title")
	original, originalArgs := match(alias + "original_title")
	alternate, alternateArgs = match("a.title")
	return `(` + title + ` OR ` + original + `)`, alternate, append(titleArgs, originalArgs...), alternateArgs
}

func postgresTitleMatchRow(alias, query string, folded bool) (string, []any) {
	primary, alternate, primaryArgs, alternateArgs := postgresTitlePredicates(alias, query, folded)
	return `(` + primary + ` OR EXISTS (SELECT 1 FROM catalog_alt_titles a WHERE a.key=` + alias + `key AND ` + alternate + `))`, append(primaryArgs, alternateArgs...)
}

// sqliteTrigramMatch reports whether titleMatch uses the SQLite FTS key set.
func sqliteTrigramMatch(query string) bool {
	return utf8.RuneCountInString(query) >= 3 && !strings.ContainsAny(query, `%_\`)
}

// PersonMatch is a credited person a people search may return.
type PersonMatch struct {
	TMDB    int64
	Name    string
	Credits int
}

// MatchPeople returns credited people ranked by name match and credit count.
// With no name, it returns the most credited people.
func (c *Catalog) MatchPeople(ctx context.Context, terms []string, limit int) ([]PersonMatch, error) {
	if limit <= 0 {
		return nil, nil
	}
	if len(terms) > 0 {
		matches, err := c.matchPeople(ctx, namematch.Parse(strings.Join(terms, " ")), limit)
		if err != nil {
			return nil, err
		}
		var out []PersonMatch
		for _, match := range matches {
			out = append(out, match.PersonMatch)
		}
		return out, nil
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
	return c.personPrefixSQL(namematch.Parse(strings.Join(terms, " ")), limit)
}

func (c *Catalog) personPrefixSQL(terms namematch.Terms, limit int) (string, []any) {
	const people = `SELECT p.person_tmdb,p.name,p.credits FROM catalog_person_names p`
	if len(terms.Split) == 0 {
		return people + ` WHERE FALSE LIMIT ?`, []any{limit}
	}
	if store.DialectOf(c.db) == store.Postgres {
		expr := personPrefixExpression(terms, "'", ":*", " & ", " | ")
		predicate := ` WHERE p.credits>0 AND ` + postgresPersonLexemes + ` @@ CAST(? AS tsquery)`
		if len(terms.Split) > 1 && c.pgSearchReady.Load() {
			// The longest split token is also present in the compact and joined
			// forms, so the trigram can narrow the probe without filtering out
			// valid prefix matches. The tsquery still decides which names match.
			var longest string
			for _, token := range terms.Split {
				if !postgresShortPersonToken(token) && len(token) > len(longest) {
					longest = token
				}
			}
			if utf8.RuneCountInString(longest) >= 3 {
				return people + predicate + ` AND ether_search_key(p.search_terms) LIKE ? LIMIT ?`,
					[]any{expr, store.PostgresSearchPattern(longest), limit}
			}
		}
		// A single token already gives the lexeme GIN index the exact prefix.
		// A hex substring can collect many unrelated postings before the
		// lexeme recheck, even when the caller only needs one candidate page.
		return people + predicate + ` LIMIT ?`, []any{expr, limit}
	}
	expr := personPrefixExpression(terms, `"`, "*", " ", " OR ")
	return `SELECT p.person_tmdb,p.name,p.credits FROM catalog_person_names_fts f
		CROSS JOIN catalog_person_names p NOT INDEXED
		WHERE p.person_tmdb=f.rowid AND catalog_person_names_fts MATCH ? AND p.credits>0 ORDER BY f.rank LIMIT ?`, []any{expr, limit}
}

func postgresShortPersonToken(token string) bool {
	return len(token) < 4 && store.IsASCII(token)
}

func personPrefixExpression(terms namematch.Terms, quote, prefix, and, or string) string {
	var groups []string
	for _, words := range [][]string{terms.Split, terms.Compact} {
		if len(words) == 0 {
			continue
		}
		parts := make([]string, len(words))
		for i, word := range words {
			parts[i] = quote + word + quote + prefix
		}
		groups = append(groups, "("+strings.Join(parts, and)+")")
	}
	if len(terms.Split) > 1 {
		groups = append(groups, quote+terms.Joined+quote+prefix)
	}
	return strings.Join(groups, or)
}

// MatchLibraryPeople selects people from indexed credits on titles matching
// the same catalogue predicate as a library page. The returned key is a
// representative in-scope credit, chosen deterministically for each person.
func (c *Catalog) MatchLibraryPeople(ctx context.Context, f core.Filter, terms []string, limit int) ([]core.LibraryPersonCredit, error) {
	if err := c.ensureCatalogueSources(ctx, f); err != nil {
		return nil, err
	}
	where, args, err := c.browseWhere(ctx, c.viewerPaging(ctx, f))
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
	var reader Queryer = c.db
	if len(terms) > 0 {
		customReader, cleanup, err := store.CustomPlanReader(ctx, c.db)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		reader = customReader
	}
	rows, err := reader.QueryContext(ctx, query, args...)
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

// SearchPeople returns up to limit credited people matching terms, ordered by relevance.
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
	q, args := c.personCreditKeysQuery(ctx, person, types, limit)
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
		WHERE cr.person_tmdb=? AND t.adult=0 AND `+searchWithoutAlias("t.key")+` AND t.type IN (`+in+`)`, args...)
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
		WHERE cr.person_tmdb=? AND t.adult=0 AND `+searchWithoutAlias("t.key")+` AND t.type IN (`+in+`) AND (`+strings.Join(match, " OR ")+`) AND cr.key>?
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

// personCreditKeysQuery is personCreditKeysSQL, or until the rank table is
// complete after an upgrade (RunPostgresPersonTitleRank on PostgreSQL,
// catalog_person_title_rank_backfill on SQLite), the credit walk it replaced.
func (c *Catalog) personCreditKeysQuery(ctx context.Context, person int64, types []core.MediaType, limit int) (string, []any) {
	if c.personRankComplete(ctx) {
		return personCreditKeysSQL(person, types, limit)
	}
	return personCreditWalkSQL("?", []any{person}, types, limit, store.DialectOf(c.db) == store.Postgres)
}

// personCreditWalkSQL is personTopCreditsSQL read from the credits and the
// titles, for while the rank table is not complete.
func personCreditWalkSQL(person string, personArgs []any, types []core.MediaType, limit int, postgres bool) (string, []any) {
	in := strings.TrimSuffix(strings.Repeat("?,", len(types)), ",")
	args := append([]any{}, personArgs...)
	for _, t := range types {
		args = append(args, string(t))
	}
	admission := `t.adult=0 AND ` + searchWithoutAlias("t.key") + ` AND t.type IN (` + in + `)`
	order := ` ORDER BY t.popularity DESC,t.key LIMIT ?`
	args = append(args, limit)
	if postgres {
		// The fallback still ranks all eligible credits for this person.
		// Deduplicate roles before probing each title by its key.
		return `SELECT t.key,t.popularity FROM (
			SELECT DISTINCT cr.key FROM catalog_credits cr WHERE cr.person_tmdb=` + person + `
		) AS credited CROSS JOIN LATERAL (
			SELECT t.key,t.popularity FROM catalog_titles t WHERE t.key=credited.key AND ` + admission + ` OFFSET 0
		) AS t` + order, args
	}
	return `SELECT DISTINCT t.key,t.popularity FROM catalog_credits cr JOIN catalog_titles t ON t.key=cr.key
		WHERE cr.person_tmdb=` + person + ` AND ` + admission + order, args
}

func (c *Catalog) personRankComplete(ctx context.Context) bool {
	if store.DialectOf(c.db) == store.Postgres {
		return c.personRankReady.Load()
	}
	if c.personRankReady.Load() {
		return true
	}
	applied, err := store.Applied(ctx, c.db, personTitleRankComponent, 1)
	if err == nil && applied {
		c.personRankReady.Store(true)
	}
	return err == nil && applied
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
	// Keep the fallback inside the same read even when a fixture or an
	// imported credit has a blank name or no portrait for the primary role.
	err = c.db.QueryRowContext(ctx, `SELECT
		COALESCE((SELECT name FROM catalog_credits WHERE person_tmdb=? AND name<>'' LIMIT 1),
			(SELECT name FROM catalog_credits WHERE person_tmdb=? LIMIT 1), ''),
		COALESCE(portrait.thumb,''), COALESCE(portrait.key,0)
		FROM (SELECT 1 AS anchor) name_lookup LEFT JOIN (
			SELECT thumb,key FROM catalog_credits
			WHERE person_tmdb=? AND kind=? AND kind<>'crew' AND thumb<>'' LIMIT 1
		) portrait ON 1=1`, person, person, person, kinds[0]).Scan(&name, &thumb, &key)
	if err != nil {
		return core.Person{}, nil, 0, err
	}
	return core.Person{TMDB: person, Name: name, ThumbPath: thumb}, kinds, core.RatingKey(key), nil
}
