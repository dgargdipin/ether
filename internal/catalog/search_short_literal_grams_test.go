package catalog

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// literalPrefixGramsBeforeV5 is ether_literal_prefix_grams as
// catalog_short_literal/1 and /3 created it, copied verbatim. The GIN
// indexes catalog_title_short_search and catalog_alt_short_search were built
// with this body, and replacing an IMMUTABLE function does not rebuild them.
const literalPrefixGramsBeforeV5 = `DO $qualify$ BEGIN EXECUTE format($fn$CREATE FUNCTION ether_literal_prefix_grams_before_v5(text) RETURNS tsvector
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT to_tsvector('simple', COALESCE(string_agg(
  'a' || %1$I.ether_search_key(substr(folded, i, 1)) || ' b' || %1$I.ether_search_key(substr(folded, i, 2)), ' '), ''))
 FROM (SELECT %1$I.ether_search_lower($1) AS folded) name
 CROSS JOIN LATERAL generate_series(1, char_length(folded)) AS n(i)
$$$fn$, current_schema()); END $qualify$;`

// The index keys of the replaced function must be the old ones for every
// title, or rows indexed before the upgrade stop matching. Lexemes are
// compared, not positions: GIN indexes the lexemes, and the short-search
// query is a single lexeme.
func TestShortLiteralGramsMatchOldBody(t *testing.T) {
	db := store.OpenTest(t)
	full := os.Getenv("ETHER_SHORT_LITERAL_GRAMS_FULL") != ""
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL short literal grams")
	}
	ctx := t.Context()
	// The indexed body costs 0.6 ms a call and is quadratic in the length
	// of text with a multibyte character, 80 ms for a 56-character title.
	// Longer multibyte inputs are checked against the same body with the
	// fence version 5 adds, and one search-gate title in fifty is checked,
	// unless ETHER_SHORT_LITERAL_GRAMS_FULL asks for every title against
	// the indexed body.
	fenced := strings.NewReplacer("_before_v5(", "_before_v5_fenced(", "AS folded)", "AS folded OFFSET 0)").Replace(literalPrefixGramsBeforeV5)
	for _, ddl := range []string{literalPrefixGramsBeforeV5, fenced} {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}
	verbatimMultibyte := 3
	if full {
		verbatimMultibyte = 1 << 30
	}
	// Text with a multibyte character takes the indexed body, renamed and
	// fenced.
	var sameBody bool
	if err := db.QueryRowContext(ctx, `SELECT (SELECT prosrc FROM pg_proc WHERE oid=to_regproc('ether_literal_prefix_grams_chars'))
		= (SELECT prosrc FROM pg_proc WHERE oid=to_regproc('ether_literal_prefix_grams_before_v5_fenced'))
		AND (SELECT prosrc FROM pg_proc WHERE oid=to_regproc('ether_literal_prefix_grams_before_v5_fenced'))
		= replace((SELECT prosrc FROM pg_proc WHERE oid=to_regproc('ether_literal_prefix_grams_before_v5')), 'AS folded)', 'AS folded OFFSET 0)')`).Scan(&sameBody); err != nil {
		t.Fatal(err)
	}
	if !sameBody {
		t.Error("ether_literal_prefix_grams_chars is not the body the short-search indexes were built with")
	}
	var nulls bool
	if err := db.QueryRowContext(ctx, `SELECT ether_literal_prefix_grams(NULL) IS NULL AND ether_literal_prefix_grams_before_v5(NULL) IS NULL`).Scan(&nulls); err != nil || !nulls {
		t.Fatalf("NULL: both NULL = %v, %v", nulls, err)
	}

	corpus := shortLiteralGramsCorpus(t, full)
	var total, ascii, verbatim int
	for start := 0; start < len(corpus); start += 20000 {
		batch, err := json.Marshal(corpus[start:min(start+20000, len(corpus))])
		if err != nil {
			t.Fatal(err)
		}
		rows, err := db.QueryContext(ctx, `SELECT v, ascii, indexed, strip(ether_literal_prefix_grams(v)) IS NOT DISTINCT FROM
			strip(CASE WHEN indexed THEN ether_literal_prefix_grams_before_v5(v) ELSE ether_literal_prefix_grams_before_v5_fenced(v) END)
			FROM (SELECT v, octet_length(v)=char_length(v) AS ascii, octet_length(v)=char_length(v) OR char_length(v)<=? AS indexed
				FROM jsonb_array_elements_text(CAST(? AS jsonb)) e(v)) s`, verbatimMultibyte, string(batch))
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var value string
			var fast, indexed, same bool
			if err := rows.Scan(&value, &fast, &indexed, &same); err != nil {
				t.Fatal(err)
			}
			total++
			if fast {
				ascii++
			}
			if indexed {
				verbatim++
			}
			if !same {
				t.Errorf("%q: the replaced function gives other lexemes than the indexed body", value)
			}
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d inputs (%d ASCII on the fast path, %d against the indexed body verbatim), lexemes identical: %v",
		total, ascii, verbatim, !t.Failed())
}

// shortLiteralGramsCorpus is every one- and two-character ASCII string,
// three-character strings over letters, digits, spaces and punctuation, edge
// cases, lengths at the tsvector limits, random text and the titles of the
// search-gate library and TMDB samples: one in fifty, or all of them.
func shortLiteralGramsCorpus(t *testing.T, full bool) []string {
	t.Helper()
	seen := map[string]bool{}
	var corpus []string
	add := func(s string) {
		if !seen[s] && !strings.ContainsRune(s, 0) {
			seen[s] = true
			corpus = append(corpus, s)
		}
	}
	for a := rune(1); a < 128; a++ {
		add(string(a))
		for b := rune(1); b < 128; b++ {
			add(string([]rune{a, b}))
		}
	}
	const alphabet = "aZ09 -.:'&é\u0301İı水😀"
	for _, a := range alphabet {
		for _, b := range alphabet {
			for _, c := range alphabet {
				add(string([]rune{a, b, c}))
			}
		}
	}
	for _, s := range []string{
		"", " ", "   ", "\t", "\n", "\r\n", "a", "A", "Az", "AZ", "ab12", "X-Men", "Mr. & Mrs. Smith", "  leading", "trailing  ",
		"multi    space", "tab\there", "WALL·E", "M*A*S*H", "9½ Weeks", "Se7en", "100%", "$9.99", "C++", "#1", "@home", "\x7f\x01",
		"ÉTÉ", "été", "Ångström", "naïve", "été", "Amélie 2", "Les Misérables", "Smörgåsbord",
		"İstanbul", "ISTANBUL", "ıi Iİ", "IĞDIR", "Straße", "STRASSE", "ẞ", "ǅungla", "ﬁle", "Ⅻ", "ＡＢＣ ａｂｃ", "​zero​width",
		"ΟΔΟΣ", "Σίσυφος", "Ελλάδα", "НОВОСТИ", "Ёлки", "水曜どうでしょう", "東京物語", "한국어", "שלום", "مرحبا", "ภาษาไทย",
		"😀 Smile", "👨‍👩‍👧 Family", "🏳️‍🌈", "a😀", "😀a", "Z̈", "\U0001F600\U0001F601",
	} {
		add(s)
	}
	// ASCII lengths around the byte and tsvector position limits the test
	// can afford: the indexed body is quadratic in the length of a title.
	for _, n := range []int{127, 128, 255, 256, 257, 511, 512} {
		add(strings.Repeat("a", n))
		add(strings.Repeat("Ab", n/2) + "c")
		add(strings.Repeat("The Movie ", n/10))
	}
	// Multibyte text runs that same body, renamed, so a few lengths do.
	add(strings.Repeat("é", 128))
	add(strings.Repeat("x", 127) + "é")
	rng := rand.New(rand.NewPCG(5, 5))
	pool := []rune("abcxyzABCXYZ0123456789 .,:;'\"-_!?()[]&/\\éÉüÜıİßçÇøØ水東京한😀́ \t")
	for range 1500 {
		var b strings.Builder
		ascii := rng.IntN(2) == 0
		for range rng.IntN(48) {
			r := pool[rng.IntN(len(pool))]
			if ascii {
				r = rune(1 + rng.IntN(127))
			}
			b.WriteRune(r)
		}
		add(b.String())
	}
	dir := filepath.Join("testdata", "searchgate")
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl*"))
	if err != nil || len(files) == 0 {
		t.Fatalf("search-gate titles: %v, %d files", err, len(files))
	}
	lineNo := 0
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var r io.Reader = f
		if strings.HasSuffix(path, ".gz") {
			if r, err = gzip.NewReader(f); err != nil {
				t.Fatal(err)
			}
		}
		lines := bufio.NewScanner(r)
		lines.Buffer(nil, 16<<20)
		for lines.Scan() {
			var value any
			if err := json.Unmarshal(lines.Bytes(), &value); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			collectTitleStrings(value, func(title string) {
				if lineNo++; full || lineNo%50 == 0 {
					add(title)
				}
			})
		}
		f.Close()
		if err := lines.Err(); err != nil {
			t.Fatal(err)
		}
	}
	return corpus
}

// collectTitleStrings adds every title, original title, name and query.
func collectTitleStrings(value any, add func(string)) {
	switch v := value.(type) {
	case map[string]any:
		for key, field := range v {
			switch key {
			case "t", "o", "title", "original_title", "name", "original_name", "query":
				if s, ok := field.(string); ok {
					add(s)
				}
			}
			collectTitleStrings(field, add)
		}
	case []any:
		for _, field := range v {
			collectTitleStrings(field, add)
		}
	}
}
