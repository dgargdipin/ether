package catalog

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPersonCreditTitlesSortsBatchedCredits(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	const firstPerson, secondPerson = 1640, 1641
	lessPopular, morePopular := core.MovieKey(101), core.MovieKey(102)
	for _, title := range []core.Title{
		{Key: lessPopular, Type: core.TypeMovie, Title: "First Film", Popularity: 10, Cast: []core.Person{{TMDB: firstPerson, Name: "First Person"}}},
		{Key: morePopular, Type: core.TypeMovie, Title: "Second Film", Popularity: 120, Cast: []core.Person{{TMDB: firstPerson, Name: "First Person"}, {TMDB: secondPerson, Name: "Second Person"}}},
	} {
		title.IDs.TMDB = title.Key.TMDB()
		title.Released = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}

	types := []core.MediaType{core.TypeMovie}
	for _, people := range [][]int64{{firstPerson}, {secondPerson, firstPerson}} {
		credits, titles, err := c.PersonCreditTitles(ctx, people, types, 10, 0)
		if err != nil {
			t.Fatalf("credits for %v: %v", people, err)
		}
		first := credits[firstPerson]
		if len(first) != 2 || first[0].Key != morePopular || first[1].Key != lessPopular {
			t.Fatalf("first person's credits for %v: %+v", people, first)
		}
		if len(people) == 2 {
			second := credits[secondPerson]
			if len(second) != 1 || second[0].Key != morePopular {
				t.Fatalf("second person's credits: %+v", second)
			}
		}
		if titles[lessPopular].Title != "First Film" || titles[morePopular].Title != "Second Film" {
			t.Fatalf("credited title rows: %+v", titles)
		}
	}
}

func TestPostgresPersonCreditTitlesProbeOnlyMatchingCredits(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL credit lookup plan")
	}
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const firstPerson, secondPerson = 1640, 1641
	first, second, third, adult, alias := core.MovieKey(101), core.MovieKey(102), core.MovieKey(103), core.MovieKey(104), core.MovieKey(105)
	show := core.ShowKey(106)
	exec(`INSERT INTO catalog_titles(key,type,title,popularity,browsable,adult,released_ts,release_epoch) VALUES
		(?,'movie','First',90,1,0,100,1), (?,'movie','Second',90,1,0,100,1),
		(?,'movie','Third',10,1,0,100,1), (?,'movie','Adult',200,1,1,100,1),
		(?,'movie','Alias',180,1,0,100,1), (?,'show','Show',160,1,0,100,1)`, first, second, third, adult, alias, show)
	exec(`INSERT INTO catalog_identity_alias(old_key,canonical_key) VALUES (?,?)`, alias, first)
	exec(`INSERT INTO catalog_people(person_tmdb,imdb) VALUES (?,'nm0001640')`, firstPerson)
	exec(`INSERT INTO catalog_credits(key,person_tmdb,name,kind,role) VALUES
		(?,?,'Star','cast','Lead'), (?,?,'Star','director',''), (?,?,'Star','cast','Friend'),
		(?,?,'Star','cast',''), (?,?,'Star','cast',''), (?,?,'Star','cast',''),
		(?,?,'Star','cast',''), (?,?,'Other','cast','')`,
		first, firstPerson, first, firstPerson, second, firstPerson, third, firstPerson,
		adult, firstPerson, alias, firstPerson, show, firstPerson, second, secondPerson)
	exec(`INSERT INTO catalog_titles(key,type,title)
		SELECT 20000+i,'movie','Unrelated' FROM generate_series(1,1024) AS i`)
	exec(`INSERT INTO catalog_credits(key,person_tmdb,name)
		SELECT 20000+i,30000+i,'Unrelated' FROM generate_series(1,1024) AS i`)
	exec(`ANALYZE catalog_titles`)
	exec(`ANALYZE catalog_credits`)

	store.CaptureStatementArgs(true)
	t.Cleanup(func() { store.CaptureStatementArgs(false) })
	check := func(t *testing.T) {
		t.Helper()
		measured, stats := store.WithQueryStats(ctx)
		credits, titles, err := c.PersonCreditTitles(measured, []int64{firstPerson, secondPerson}, []core.MediaType{core.TypeMovie}, 2, 0)
		if err != nil {
			t.Fatal(err)
		}
		var keys, secondKeys []core.RatingKey
		var kinds []string
		for _, row := range credits[firstPerson] {
			if row.Person.IMDB != "nm0001640" || !row.Browsable {
				t.Fatalf("credit facts = %+v", row)
			}
			keys = append(keys, row.Key)
			kinds = append(kinds, row.Kind)
		}
		for _, row := range credits[secondPerson] {
			secondKeys = append(secondKeys, row.Key)
		}
		if !slices.Equal(keys, []core.RatingKey{first, first, second}) ||
			!slices.Equal(kinds, []string{"cast", "director", "cast"}) ||
			!slices.Equal(secondKeys, []core.RatingKey{second}) || len(titles) != 2 ||
			titles[first].Title != "First" || titles[second].Title != "Second" {
			t.Fatalf("credits = %+v, titles = %+v", credits, titles)
		}
		for _, stmt := range stats.Statements() {
			if !strings.Contains(stmt.SQL, "AS credit_popularity") {
				continue
			}
			if stmt.Count != 1 || len(stmt.Args) != 1 || !strings.Contains(stmt.SQL, "WHERE key=k.key OFFSET 0") {
				t.Fatalf("expected one credit batch driven by selected keys: %+v", stmt)
			}
			var raw []byte
			if err := c.db.QueryRowContext(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+stmt.SQL, stmt.Args[0]...).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			type planNode struct {
				Relation string  `json:"Relation Name"`
				Rows     float64 `json:"Actual Rows"`
				Rejected float64 `json:"Rows Removed by Filter"`
				Loops    int     `json:"Actual Loops"`
				Plans    []planNode
			}
			var plan []struct{ Plan planNode }
			if err := json.Unmarshal(raw, &plan); err != nil || len(plan) != 1 {
				t.Fatalf("plan = %s: %v", raw, err)
			}
			var visit func(planNode)
			visit = func(node planNode) {
				if (node.Relation == "catalog_credits" || node.Relation == "catalog_titles") &&
					(node.Rows+node.Rejected)*float64(node.Loops) > 32 {
					t.Fatalf("credit batch read unrelated %s rows: %s", node.Relation, raw)
				}
				for _, child := range node.Plans {
					visit(child)
				}
			}
			visit(plan[0].Plan)
			return
		}
		t.Fatal("credit batch statement was not captured")
	}
	t.Run("before rank backfill", check)
	c.RunPostgresPersonTitleRank(ctx)
	if !c.personRankComplete(ctx) {
		t.Fatal("person credit rank is still pending")
	}
	t.Run("after rank backfill", check)
}
