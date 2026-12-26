package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The catalogue parity harness checks the catalogue filter (the SQL form of
// a spec's rules, catalogue_filter.go) against the in-memory index: for every
// rule template, at 1x and 10x the catalogue, the titles read through the
// filter and then matched must be the index's matches, in the same order and
// with the same facts. It also reports, per template, how many titles the
// filter read (scanned) against how many matched (kept), and fails a
// template whose overscan grows with the catalogue unless it is listed in
// unboundedTemplates with the reason it cannot be bounded yet.
//
// The fixture gives every "rare" value the same few titles at every scale,
// so a bounded read keeps a constant number of titles while a read of the
// whole catalogue grows tenfold.
//
// ETHER_COLLECTIONS_PARITY_REPORT names a file for the markdown report.

// unboundedTemplates are the templates whose filter still reads the whole
// catalogue (or a share of it that grows with it), with the reason.
var unboundedTemplates = map[string]string{
	"titleText search, unresolved": "without the title search's keys resolved before the read",
	"watchProvider, unresolved":    "without the provider's titles resolved before the read",
	"latestEpisode, unresolved":    "without the air-date matches resolved before the read",
	"any: genre western | search":  "match any with an unbounded rule reads every title",
}

// These predicates still bound the candidate rows, but the planner may walk
// the browsable titles to find them. On the same 500,000-title SQLite fixture,
// warm medians before and after retiring their indexes were 0.013–0.877 ms
// and 3.196–4.851 ms with sqlite_stat1, and 0.012–0.967 ms and 3.384–4.594 ms
// without it. The slowest first read after retirement was 11.447 ms. Keep
// checking candidate growth and result parity for these templates. SQLite only,
// and only as long as they walk.
var browsableWalkTemplates = map[string]bool{
	"language in is":                 true,
	"contentRating is pg+r":          true,
	"contentRating in unknown label": true,
	"votes gte 1000000":              true,
	"votes in 1234567":               true,
	"addedAt within 7d":              true,
	"etherAdded gte -7d":             true,
}

type parityTemplate struct {
	name  string
	match string
	// resolved gives title searches, providers and air dates their key
	// sets before the read, as an evaluation does.
	resolved bool
	rules    []core.CollectionRule
	exclude  []core.CollectionRule
}

type parityRow struct {
	scanned, kept, catalogue int
	exact, bounded           bool
	// plan is the key read's plan; walks, that it visits every title.
	plan  string
	walks bool
}

func pr(field, op string, v any) core.CollectionRule {
	b, _ := json.Marshal(v)
	return core.CollectionRule{Field: field, Op: op, Value: b}
}

func parityTemplates() []parityTemplate {
	one := func(name string, r core.CollectionRule) parityTemplate {
		return parityTemplate{name: name, match: MatchAll, rules: []core.CollectionRule{r}}
	}
	ref := func(kv ...any) map[string]any {
		m := map[string]any{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	return []parityTemplate{
		one("genre is western", pr("genre", "is", []string{"Western"})),
		one("genre in western|ação", pr("genre", "in", []string{"western", "AÇÃO"})),
		one("genre is action+drama", pr("genre", "is", []string{"Action", "Drama"})),
		one("genre isNot action", pr("genre", "isNot", []string{"Action"})),
		one("genre notIn every genre", pr("genre", "notIn", parityGenres)),
		one("country in IS", pr("country", "in", []string{"IS"})),
		one("country in iceland", pr("country", "in", []string{"Iceland"})),
		one("country is sweden", pr("country", "is", []string{"sweden"})),
		one("country notIn US", pr("country", "notIn", []string{"US"})),
		one("language in is", pr("language", "in", []string{"is"})),
		one("language isNot en", pr("language", "isNot", []string{"en"})),
		one("contentRating in nc-17", pr("contentRating", "in", []string{"NC-17"})),
		one("contentRating gte r", pr("contentRating", "gte", []string{"R"})),
		one("contentRating lte pg", pr("contentRating", "lte", []string{"PG"})),
		one("contentRating in pg-13", pr("contentRating", "in", []string{"PG-13"})),
		one("contentRating in nr", pr("contentRating", "in", []string{"NR"})),
		one("contentRating in tv-ma|g", pr("contentRating", "in", []string{"TV-MA", "G"})),
		one("contentRating notIn r", pr("contentRating", "notIn", []string{"R"})),
		one("contentRating is pg+r", pr("contentRating", "is", []string{"PG", "R"})),
		one("contentRating in unknown label", pr("contentRating", "in", []string{"Banana"})),
		one("keyword in time travel", pr("keyword", "in", []any{ref("name", "time travel")})),
		one("keyword is Time Travel+novel", pr("keyword", "is", []any{ref("name", "Time Travel"), ref("name", "based on novel")})),
		one("keyword in é-volution", pr("keyword", "in", []any{ref("name", "É-VOLUTION")})),
		one("keyword notIn novel", pr("keyword", "notIn", []any{ref("name", "based on novel")})),
		one("person director 900001", pr("person", "in", []any{ref("id", 900001, "role", "director")})),
		one("person any 900002", pr("person", "in", []any{ref("id", 900002)})),
		one("person director 900002", pr("person", "in", []any{ref("id", 900002, "role", "director")})),
		one("person crew 900001", pr("person", "in", []any{ref("id", 900001, "role", "crew")})),
		one("person name only", pr("person", "in", []any{ref("name", "Nobody Known")})),
		one("person isNot 900002", pr("person", "isNot", []any{ref("id", 900002)})),
		one("studio in estúdio ñ", pr("studio", "in", []any{ref("name", "ESTÚDIO Ñ")})),
		one("network in ghibli", pr("network", "in", []any{ref("name", "ghibli studio")})),
		one("collection in 777", pr("collection", "in", []any{ref("id", 777)})),
		one("year lte 1930", pr("year", "lte", 1930)),
		one("year between 1925-1930", pr("year", "between", []int{1925, 1930})),
		one("year in 1927", pr("year", "in", []int{1927})),
		one("year in 1927.5", pr("year", "in", []float64{1927.5})),
		one("year isNot 2000", pr("year", "isNot", []int{2000})),
		one("decade in 1920", pr("decade", "in", []int{1920})),
		one("decade lte 1925", pr("decade", "lte", 1925)),
		one("rating gte 9.6", pr("rating", "gte", 9.6)),
		one("rating in 9.7", pr("rating", "in", []float64{9.7})),
		one("rating between 9.5-10", pr("rating", "between", []float64{9.5, 10})),
		one("rating isNot 5", pr("rating", "isNot", []float64{5})),
		one("votes gte 1000000", pr("votes", "gte", 1000000)),
		one("votes in 1234567", pr("votes", "in", []int{1234567})),
		one("runtime gte 300", pr("runtime", "gte", 300)),
		one("runtime lte 1", pr("runtime", "lte", 1)),
		one("runtime gte 299.5", pr("runtime", "gte", 299.5)),
		one("popularity gte 5000", pr("popularity", "gte", 5000)),
		one("released within 30d", pr("released", "within", "30d")),
		one("released lte 1930", pr("released", "lte", []string{"1930"})),
		one("released between 1925-1930", pr("released", "between", []string{"1925-01-01", "1930-12-31"})),
		one("released gte -14d", pr("released", "gte", []string{"-14d"})),
		one("addedAt within 7d", pr("addedAt", "within", "7d")),
		one("etherAdded gte -7d", pr("etherAdded", "gte", []string{"-7d"})),
		one("displayAddedAt within 7d", pr("displayAddedAt", "within", "7d")),
		one("displayAddedAt lte 1930", pr("displayAddedAt", "lte", []string{"1930"})),
		one("latestEpisode, unresolved", pr("latestEpisode", "within", "7d")),
		{name: "latestEpisode within 7d", match: MatchAll, resolved: true, rules: []core.CollectionRule{pr("latestEpisode", "within", "7d")}},
		one("title in picks", pr("title", "in", []string{core.MovieKey(2).String(), core.ShowKey(6).String()})),
		one("title is pick", pr("title", "is", []string{core.MovieKey(2).String()})),
		one("title isNot pick", pr("title", "isNot", []string{core.MovieKey(2).String()})),
		one("titleText search, unresolved", pr("titleText", "is", "Saga")),
		{name: "titleText search", match: MatchAll, resolved: true, rules: []core.CollectionRule{pr("titleText", "is", "Saga")}},
		one("watchProvider, unresolved", pr("watchProvider", "in", []any{ref("id", 8, "region", "US")})),
		{name: "watchProvider in netflix", match: MatchAll, resolved: true, rules: []core.CollectionRule{pr("watchProvider", "in", []any{ref("id", 8, "region", "US")})}},
		{name: "watchProvider notIn netflix", match: MatchAll, resolved: true, rules: []core.CollectionRule{pr("watchProvider", "notIn", []any{ref("id", 8, "region", "US")})}},
		one("watched is true", pr("watched", "is", true)),
		one("group rating+votes", pr("group", "is", []core.CollectionRule{pr("rating", "gte", 9.6), pr("votes", "gte", 1000000)})),
		{name: "all: genre western + year lte 1930", match: MatchAll, rules: []core.CollectionRule{pr("genre", "is", []string{"Western"}), pr("year", "lte", 1930)}},
		{name: "all: common genre + rare person", match: MatchAll, rules: []core.CollectionRule{pr("genre", "is", []string{"Drama"}), pr("person", "in", []any{ref("id", 900002)})}},
		{name: "all: content r + rare keyword", match: MatchAll, rules: []core.CollectionRule{pr("contentRating", "gte", []string{"R"}), pr("keyword", "in", []any{ref("name", "time travel")})}},
		{name: "any: genre western | person 900001", match: MatchAny, rules: []core.CollectionRule{pr("genre", "is", []string{"Western"}), pr("person", "in", []any{ref("id", 900001, "role", "director")})}},
		{name: "any: genre western | content r", match: MatchAny, rules: []core.CollectionRule{pr("genre", "is", []string{"Western"}), pr("contentRating", "gte", []string{"R"})}},
		{name: "any: genre western | nc-17", match: MatchAny, rules: []core.CollectionRule{pr("genre", "is", []string{"Western"}), pr("contentRating", "in", []string{"NC-17"})}},
		{name: "any: genre western | search", match: MatchAny, rules: []core.CollectionRule{pr("genre", "is", []string{"Western"}), pr("titleText", "is", "Saga")}},
		{name: "exclude: western minus iceland", match: MatchAll, rules: []core.CollectionRule{pr("genre", "is", []string{"Western"})}, exclude: []core.CollectionRule{pr("country", "in", []string{"IS"})}},
		{name: "exclude: western minus content r", match: MatchAll, rules: []core.CollectionRule{pr("genre", "is", []string{"Western"})}, exclude: []core.CollectionRule{pr("contentRating", "gte", []string{"R"})}},
	}
}

var parityGenres = []string{"Action", "Drama", "Comedy", "Science Fiction", "Ação", "Documentary", "Thriller", "Romance", "Western"}

// parityRare is the fixed set of titles (by index) that carry every rare
// value, whatever the scale.
var parityRare = []int{3, 17, 42}

// seedParityCatalogue stores n titles. Common values are spread by index;
// the rare ones go to parityRare only.
func seedParityCatalogue(t *testing.T, ctx context.Context, cat *catalog.Catalog, clock *time.Time, now time.Time, n int) {
	t.Helper()
	certs := []string{"G", "PG", "PG-13", "R", "TV-MA", "", "TV-14", "15", "gb/15", "FSK 16", "Approved", "X", "MA15+", "NR", ""}
	adultKeyword := contentrating.StrongAdultKeywords()[0]
	countries := []string{"United States of America", "US", "Sweden", "SE", "France"}
	langs := []string{"en", "fr", "ja", "en", "es"}
	studios := []string{"Warner Bros.", "Universal", "A24"}
	rare := func(i int) bool { return slices.Contains(parityRare, i) }
	var batch, recent, hidden []core.Title
	for i := range n {
		id := int64(i + 1)
		key, typ := core.MovieKey(id), core.TypeMovie
		if i%5 == 0 {
			key, typ = core.ShowKey(id), core.TypeShow
		}
		x := core.Title{Key: key, Type: typ, IDs: core.IDs{TMDB: id}, Title: fmt.Sprintf("Title %d", i),
			Language: langs[i%len(langs)], ContentRating: certs[i%len(certs)],
			Rating: float64(10+i%80) / 10, VoteCount: 10 + i*7%5000, Popularity: float64(i%97) + float64(i%13)/10,
			Runtime: time.Duration(80+i%60) * time.Minute, CollectionID: int64(100 + i%20),
			PosterPath: fmt.Sprintf("/p%d.jpg", i), BackdropPath: fmt.Sprintf("/b%d.jpg", i)}
		year := 1950 + i%70
		x.Released = time.Date(year, time.Month(1+i%12), 1+i%28, 0, 0, 0, 0, time.UTC)
		x.Year = year
		for j, g := range parityGenres[:len(parityGenres)-1] {
			if (i>>j)&1 == 1 && j != 4 {
				x.Genres = append(x.Genres, g)
			}
		}
		x.Countries = []string{countries[i%len(countries)]}
		x.Studios = []string{studios[i%len(studios)]}
		if i%3 == 0 {
			x.Keywords = []string{"based on novel"}
		}
		switch {
		case i%7 == 0:
			x.EnforcementRating = "R"
		case i%11 == 0:
			x.EnforcementRating = contentrating.UncertifiedAdult
		case i%13 == 0:
			x.EnforcementRating = "pg-13" // not canonical
		case i%19 == 0:
			x.EnforcementRating = "G"
		}
		if x.ContentRating == "" && i%4 == 1 {
			x.Keywords = append(x.Keywords, adultKeyword)
		}
		for p := range 3 {
			x.Cast = append(x.Cast, core.Person{TMDB: int64(1 + (i+p)%50)})
		}
		x.Directors = []core.Person{{TMDB: int64(100 + i%30)}}
		x.Writers = []core.Person{{TMDB: int64(200 + i%30)}}
		if i%4 == 0 {
			x.Crew = []core.Person{{TMDB: int64(300 + i%10)}}
		}
		if rare(i) {
			x.Genres = append(x.Genres, "Western", "Ação")
			x.Countries = append(x.Countries, "Iceland")
			x.Language = "is"
			x.ContentRating = "NC-17"
			x.Keywords = append(x.Keywords, "Time Travel", "é-volution")
			x.Directors = append(x.Directors, core.Person{TMDB: 900001})
			x.Cast = append(x.Cast, core.Person{TMDB: 900002})
			x.Studios = append(x.Studios, "Estúdio Ñ", "Ghibli Studio")
			x.CollectionID = 777
			x.Rating, x.VoteCount, x.Popularity = 9.7, 1234567, 6000
			x.Runtime = 300 * time.Minute
			x.Released = time.Date(1927, 10, 6, 0, 0, 0, 0, time.UTC)
			x.Year = 1927
		}
		switch {
		case i == parityRare[1]:
			// A year known only from the release date.
			x.Year = 0
		case i == 9:
			// Neither a year nor a release date: not browsable as released.
			x.Released, x.Year = time.Time{}, 0
		case i == 11 || i == 23:
			x.Released = now.AddDate(0, 0, -3)
			x.Year = x.Released.Year()
		}
		switch {
		case i == 7 || i == 8:
			recent = append(recent, x)
		case i == 13:
			hidden = append(hidden, x)
		default:
			batch = append(batch, x)
		}
	}
	*clock = now.AddDate(-1, 0, 0)
	if err := cat.UpsertDetailedTitles(ctx, batch); err != nil {
		t.Fatal(err)
	}
	*clock = now.AddDate(0, 0, -2)
	if err := cat.UpsertDetailedTitles(ctx, recent); err != nil {
		t.Fatal(err)
	}
	for _, x := range hidden {
		if err := cat.UpsertTitle(ctx, x, false); err != nil {
			t.Fatal(err)
		}
	}
	*clock = now
}

func TestCatalogueFilterParity(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	templates := parityTemplates()
	rows := map[string][]parityRow{}
	scales := []int{1, 10}
	var dialect store.Dialect
	for _, scale := range scales {
		ctx := t.Context()
		db := store.OpenTest(t)
		dialect = store.DialectOf(db)
		clock := now
		cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return clock }))
		if err != nil {
			t.Fatal(err)
		}
		seedParityCatalogue(t, ctx, cat, &clock, now, 240*scale)
		// Plans are read with statistics, as the server keeps them.
		if _, err := db.ExecContext(ctx, "ANALYZE"); err != nil {
			t.Fatal(err)
		}
		mirror := catalog.NewMirror(db, func() time.Time { return now })
		snap, err := wholeCatalogue(ctx, mirror, now)
		if err != nil {
			t.Fatal(err)
		}
		// The popularity hint is read from a fixed sample; it must sit
		// inside the scores it estimates.
		sample, err := mirror.PopularitySample(ctx, popularitySample)
		if err != nil || len(sample) == 0 {
			t.Fatalf("popularity sample: %d scores, %v", len(sample), err)
		}
		var lowest, highest float64
		for _, e := range snap.order {
			if e.pop > 0 {
				lowest = e.pop
				highest = max(highest, e.pop)
			}
		}
		for _, p := range sample {
			if p < lowest || p > highest {
				t.Fatalf("popularity sample %v is outside the catalogue's %v..%v", p, lowest, highest)
			}
		}
		t.Logf("scale %dx: popularity sample of %d scores", scale, len(sample))
		d := store.DialectOf(db)
		for _, tpl := range templates {
			rules, err := compileRules(tpl.rules)
			if err != nil {
				t.Fatalf("%s: %v", tpl.name, err)
			}
			excludes, err := compileRules(tpl.exclude)
			if err != nil {
				t.Fatalf("%s: %v", tpl.name, err)
			}
			ec := &evalCtx{now: now}
			if tpl.resolved {
				resolveParitySets(ec, append(append([]*rule{}, rules...), excludes...))
			}
			keep := func(e *entry) bool {
				if !matchesRules(&cand{e: e}, rules, tpl.match, ec) {
					return false
				}
				return !slices.ContainsFunc(excludes, func(x *rule) bool { return x.match(e, ec) })
			}
			var want []*entry
			for _, e := range snap.order {
				if keep(e) {
					want = append(want, e)
				}
			}
			f := catalogueRulesFilter(d, rules, excludes, tpl.match, ec)
			items, err := mirror.SnapshotWhere(ctx, now, f.where, f.args, true)
			if err != nil {
				t.Fatalf("%s: %v\n%s", tpl.name, err, f.where)
			}
			var got []*entry
			in := newInterner()
			for _, item := range items {
				e := entryFromTitle(item.Title, in, now)
				e.detail = e.detail || item.Detailed
				if keep(e) {
					got = append(got, e)
				}
			}
			if diff := entriesDiff(want, got); diff != "" {
				t.Errorf("%dx %s: %s\nfilter: %s %v", scale, tpl.name, diff, f.where, f.args)
			}
			if f.exact && len(items) != len(got) {
				t.Errorf("%dx %s: an exact filter read %d titles for %d matches: %s", scale, tpl.name, len(items), len(got), f.where)
			}
			plan, walks := planCatalogueRead(t, db, f)
			rows[tpl.name] = append(rows[tpl.name], parityRow{scanned: len(items), kept: len(got), catalogue: len(snap.order), exact: f.exact, bounded: f.bounded, plan: plan, walks: walks})
		}
	}
	var report strings.Builder
	report.WriteString("| Template | Filter | 1x kept/scanned | 10x kept/scanned | Overscan 1x | Overscan 10x | Grows | Walks the catalogue | Plan |\n|---|---|---|---|---|---|---|---|---|\n")
	for _, tpl := range templates {
		r := rows[tpl.name]
		if len(r) != len(scales) {
			continue
		}
		over := func(p parityRow) float64 { return float64(p.scanned) / float64(max(p.kept, 1)) }
		// The kept count is constant for rare values, so an overscan that
		// grows tenfold means the read follows the catalogue.
		grows := over(r[1]) > 2*over(r[0]) && r[1].scanned > r[1].kept+r[1].catalogue/20
		kind := "superset"
		switch {
		case r[1].exact:
			kind = "exact"
		case !r[1].bounded:
			kind = "whole catalogue"
		}
		// A plan that visits every title is a whole read whatever it
		// returns; it matters where the matches stay few.
		walks := r[1].walks && r[1].kept <= 10*max(r[0].kept, 1)/2
		fmt.Fprintf(&report, "| %s | %s | %d/%d | %d/%d | %.1f | %.1f | %v | %v | %s |\n", tpl.name, kind, r[0].kept, r[0].scanned, r[1].kept, r[1].scanned, over(r[0]), over(r[1]), grows, r[1].walks, r[1].plan)
		reason, listed := unboundedTemplates[tpl.name]
		allowWalk := dialect == store.SQLite && r[1].bounded && browsableWalkTemplates[tpl.name]
		if allowWalk && !walks {
			t.Errorf("%s: allowed to visit every title but no longer does; take it off the list", tpl.name)
		}
		switch {
		case grows && !listed:
			t.Errorf("%s: the read grows with the catalogue (%d of %d titles read at 10x for %d matches)", tpl.name, r[1].scanned, r[1].catalogue, r[1].kept)
		case walks && !listed && !allowWalk:
			t.Errorf("%s: the read visits every title for %d matches: %s", tpl.name, r[1].kept, r[1].plan)
		case !grows && !walks && listed:
			t.Errorf("%s: listed as unbounded (%s) but its read no longer grows; take it off the list", tpl.name, reason)
		}
	}
	t.Logf("catalogue filter parity:\n%s", report.String())
	if path := os.Getenv("ETHER_COLLECTIONS_PARITY_REPORT"); path != "" {
		if err := os.WriteFile(path, []byte(report.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCatalogueFilterPersonAndDisplayAdded(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(clock))
	if err != nil {
		t.Fatal(err)
	}
	person := core.Person{TMDB: 900002, Name: "Alex North"}
	premiere := now.AddDate(-1, 0, 0)
	recent := now.AddDate(0, 0, -2)
	aired, upcoming, hidden := core.ShowKey(1), core.ShowKey(2), core.ShowKey(3)
	for _, item := range []core.Title{
		{Key: aired, Type: core.TypeShow, Title: "Aired", Released: premiere, Cast: []core.Person{person}},
		{Key: upcoming, Type: core.TypeShow, Title: "Upcoming", Released: premiere, Cast: []core.Person{person}},
		{Key: hidden, Type: core.TypeShow, Title: "Hidden", Released: premiere, Cast: []core.Person{person}},
		{Key: core.MovieKey(4), Type: core.TypeMovie, Title: "Directed", Released: recent, Directors: []core.Person{person}},
		{Key: core.EpisodeKey(1, 1, 1), Type: core.TypeEpisode, ShowKey: aired, Season: 1, Episode: 1, Released: recent},
		{Key: core.EpisodeKey(2, 1, 1), Type: core.TypeEpisode, ShowKey: upcoming, Season: 1, Episode: 1, Released: now.AddDate(0, 0, 1)},
		{Key: core.EpisodeKey(3, 1, 1), Type: core.TypeEpisode, ShowKey: hidden, Season: 1, Episode: 1, Released: recent},
	} {
		browsable := item.Type != core.TypeEpisode && item.Key != hidden
		if err := cat.UpsertTitle(ctx, item, browsable); err != nil {
			t.Fatal(err)
		}
	}
	rules, err := compileRules([]core.CollectionRule{
		pr("displayAddedAt", "within", "7d"),
		pr("person", "in", []map[string]any{{"id": person.TMDB, "role": "cast"}}),
	})
	if err != nil {
		t.Fatal(err)
	}
	ec := &evalCtx{now: now}
	f := catalogueRulesFilter(store.DialectOf(db), rules, nil, MatchAll, ec)
	mirror := catalog.NewMirror(db, clock)
	items, err := mirror.SnapshotWhere(ctx, now, f.where, f.args, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Title.Key != aired {
		t.Fatalf("want only the browsable show with a recent episode and the cast credit, got %+v", items)
	}
	e := entryFromTitle(items[0].Title, newInterner(), now)
	if !matchesRules(&cand{e: e}, rules, MatchAll, ec) {
		t.Fatalf("show %v failed rule evaluation after the candidate read", aired)
	}
}

// planCatalogueRead plans the filter's key read and reports whether it
// visits every title: a SQLite scan of catalog_titles or a search on the
// browsable columns alone, or a PostgreSQL sequential scan of it with
// sequential scans discouraged (the fixture is small; this asks whether an
// index path exists).
func planCatalogueRead(t *testing.T, db *sql.DB, f catalogueFilter) (string, bool) {
	t.Helper()
	ctx := t.Context()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	query := catalog.SnapshotWhereKeys(f.where)
	var lines []string
	if store.DialectOf(db) == store.Postgres {
		if _, err := conn.ExecContext(ctx, "SET enable_seqscan=off"); err != nil {
			t.Fatal(err)
		}
		defer conn.ExecContext(context.WithoutCancel(ctx), "RESET enable_seqscan")
		rows, err := conn.QueryContext(ctx, "EXPLAIN "+query, f.args...)
		if err != nil {
			t.Fatalf("explain %s: %v", query, err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, strings.TrimSpace(line))
		}
		rows.Close()
		walks := slices.ContainsFunc(lines, func(l string) bool {
			return strings.Contains(l, "Seq Scan on catalog_titles t ")
		})
		return compactPlan(lines), walks
	}
	rows, err := conn.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, f.args...)
	if err != nil {
		t.Fatalf("explain %s: %v", query, err)
	}
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	rows.Close()
	walks := slices.ContainsFunc(lines, func(l string) bool {
		if l == "SCAN t" || strings.HasPrefix(l, "SCAN t USING") {
			return true
		}
		m := planSearchT.FindStringSubmatch(l)
		if m == nil {
			return false
		}
		for _, c := range strings.Split(m[1], " AND ") {
			if c != "type=?" && c != "browsable=?" && c != "adult=?" {
				return false
			}
		}
		return true
	})
	return compactPlan(lines), walks
}

var planSearchT = regexp.MustCompile(`^SEARCH t USING (?:COVERING )?INDEX \S+ \((.*)\)$`)

func compactPlan(lines []string) string {
	return strings.ReplaceAll(strings.Join(lines, "; "), "|", "/")
}

// resolveParitySets stands in for the title search, the provider lookup and
// the air-date check: the rare titles match the first two, two shows the
// third.
func resolveParitySets(ec *evalCtx, rules []*rule) {
	rare := map[core.RatingKey]bool{}
	for _, i := range parityRare {
		rare[core.MovieKey(int64(i+1))] = true
	}
	for _, r := range rules {
		switch {
		case r.class == classTitleText:
			if ec.titleMatches == nil {
				ec.titleMatches = map[string]map[core.RatingKey]bool{}
			}
			ec.titleMatches[r.text] = rare
		case r.field == "watchProvider":
			if ec.providers == nil {
				ec.providers = map[*rule]map[core.RatingKey]bool{}
			}
			ec.providers[r] = rare
		case r.airDateRule():
			if ec.airMatches == nil {
				ec.airMatches = map[*rule]map[core.RatingKey]bool{}
			}
			ec.airMatches[r] = map[core.RatingKey]bool{core.ShowKey(1): true, core.ShowKey(6): true}
		}
	}
}

// entriesDiff names the first difference between the index's matches and
// the filter path's.
func entriesDiff(want, got []*entry) string {
	if len(want) != len(got) || !slices.Equal(entryKeys(want), entryKeys(got)) {
		return fmt.Sprintf("the filter path kept %v, the index kept %v", entryKeys(got), entryKeys(want))
	}
	for i := range want {
		w, g := reflect.ValueOf(*want[i]), reflect.ValueOf(*got[i])
		for f := 0; f < w.NumField(); f++ {
			// Unexported fields cannot be compared as interfaces; their
			// printed forms can.
			if fmt.Sprintf("%#v", w.Field(f)) != fmt.Sprintf("%#v", g.Field(f)) {
				return fmt.Sprintf("%v: %s is %v through the filter, %v in the index", want[i].key, w.Type().Field(f).Name, g.Field(f), w.Field(f))
			}
		}
	}
	return ""
}

func entryKeys(es []*entry) []core.RatingKey {
	out := make([]core.RatingKey, len(es))
	for i, e := range es {
		out[i] = e.key
	}
	return out
}

// wholeCatalogue reads every browsable title the way an evaluation reads
// its candidates: the reference the filtered reads must agree with.
func wholeCatalogue(ctx context.Context, m *catalog.Mirror, now time.Time) (*snapshot, error) {
	items, err := m.SnapshotAt(ctx, now)
	if err != nil {
		return nil, err
	}
	in := newInterner()
	snap := &snapshot{entries: make(map[core.RatingKey]*entry, len(items)), builtAt: now}
	for _, item := range items {
		e := entryFromTitle(item.Title, in, now)
		e.detail = e.detail || item.Detailed
		snap.entries[e.key] = e
		snap.order = append(snap.order, e)
	}
	return snap, nil
}
