package libraryfilter

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func libraryRule(op string, id core.LibraryID) core.CollectionRule {
	raw, _ := json.Marshal(id)
	return core.CollectionRule{Field: core.RuleFieldLibrary, Op: op, Value: raw}
}

func groupRule(op string, children ...core.CollectionRule) core.CollectionRule {
	raw, _ := json.Marshal(children)
	return core.CollectionRule{Field: "group", Op: op, Value: raw}
}

func bindAllMembers(t *testing.T, f *Filter, memberKeys map[core.RatingKey]bool) *Filter {
	t.Helper()
	bound, err := f.BindCatalogue(nil, nil, func(id core.LibraryID, op string) (string, []any, func(context.Context, *core.Title) bool) {
		sql := "EXISTS (SELECT 1 FROM arr_downloaded_titles d WHERE d.key=t.key)"
		if op == "isNot" {
			sql = "NOT " + sql
		}
		return sql, nil, func(_ context.Context, title *core.Title) bool {
			in := title != nil && memberKeys[title.Key]
			if op == "isNot" {
				return !in
			}
			return in
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return bound
}

func TestForArrLibraryHandlesMixedConditionsAndGroups(t *testing.T) {
	const arrLibID core.LibraryID = 7
	inArr := libraryRule("is", arrLibID)
	horror := textRule("genre", "in", `["Horror"]`)
	comedy := textRule("genre", "in", `["Comedy"]`)
	drama := textRule("genre", "in", `["Drama"]`)
	ratedR := core.CollectionRule{Field: "contentRating", Op: "gte", Value: json.RawMessage(`"R"`)}
	oldYear := core.CollectionRule{Field: "year", Op: "lte", Value: json.RawMessage(`1999`)}

	inArrDrama := &core.Title{Key: 101, Type: core.TypeMovie, Genres: []string{"Drama"}, ContentRating: "PG-13", Year: 2020}
	inArrHorror := &core.Title{Key: 102, Type: core.TypeMovie, Genres: []string{"Horror"}, ContentRating: "PG-13", Year: 2020}
	inArrOldHorror := &core.Title{Key: 103, Type: core.TypeMovie, Genres: []string{"Horror"}, ContentRating: "PG-13", Year: 1995}
	inArrRatedR := &core.Title{Key: 104, Type: core.TypeMovie, Genres: []string{"Drama"}, ContentRating: "R", Year: 2020}
	inArrComedy := &core.Title{Key: 105, Type: core.TypeMovie, Genres: []string{"Comedy"}, ContentRating: "PG", Year: 2020}
	members := map[core.RatingKey]bool{101: true, 102: true, 103: true, 104: true, 105: true}

	t.Run("no library hide rules returns original pointer", func(t *testing.T) {
		f, err := CompilePolicy([]core.LibraryExclusion{
			{Action: "show", MediaType: "movie", Match: "all", Rules: []core.CollectionRule{inArr}},
			{Action: "hide", MediaType: "movie", Match: "all", Rules: []core.CollectionRule{horror}},
		}, "show")
		if err != nil {
			t.Fatal(err)
		}
		got, indices := f.ForArrLibrary()
		if got != f || indices != nil {
			t.Fatalf("got (%p, %v), want (%p, nil)", got, indices, f)
		}
	})

	t.Run("all rule with membership and genre drops whole rule without widening to genre", func(t *testing.T) {
		f, err := CompilePolicy([]core.LibraryExclusion{
			{Action: "hide", MediaType: "movie", Match: "all", Rules: []core.CollectionRule{inArr, horror}},
		}, "show")
		if err != nil {
			t.Fatal(err)
		}
		f = bindAllMembers(t, f, members)
		arr, indices := f.ForArrLibrary()
		if arr == f {
			t.Fatal("expected distinct Filter pointer")
		}
		if len(indices) != 0 {
			t.Fatalf("indices = %v, want empty", indices)
		}
		if !f.Hidden(context.Background(), inArrHorror) {
			t.Fatal("original policy should still hide in-Arr horror")
		}
		if arr.Hidden(context.Background(), inArrHorror) {
			t.Fatal("ForArrLibrary widened AND rule to hide genre Horror")
		}
		if q, _ := arr.SQLHidden(); q != "0=1" {
			t.Fatalf("SQLHidden = %q, want 0=1", q)
		}
	})

	t.Run("any rule keeps non-membership hide branches and original index", func(t *testing.T) {
		f, err := CompilePolicy([]core.LibraryExclusion{
			{Action: "hide", MediaType: "movie", Match: "all", Rules: []core.CollectionRule{inArr}},
			{Action: "hide", MediaType: "movie", Match: "any", Rules: []core.CollectionRule{inArr, horror}},
		}, "show")
		if err != nil {
			t.Fatal(err)
		}
		f = bindAllMembers(t, f, members)
		arr, indices := f.ForArrLibrary()
		if arr == f {
			t.Fatal("expected distinct Filter pointer when OR rule is rewritten")
		}
		if !slices.Equal(indices, []int{1}) {
			t.Fatalf("indices = %v, want [1]", indices)
		}
		if arr.Hidden(context.Background(), inArrDrama) {
			t.Fatal("non-Horror in-Arr title should be visible")
		}
		if hidden, idx, _ := arr.MatchedHideRule(context.Background(), inArrHorror); !hidden || idx != 0 {
			t.Fatalf("Horror title matched (%v, %d), want (true, 0)", hidden, idx)
		}
		// Original filter must not be mutated.
		if !f.Hidden(context.Background(), inArrDrama) {
			t.Fatal("original filter was mutated")
		}
		q, _ := arr.SQLHidden()
		if strings.Contains(q, "arr_downloaded_titles") {
			t.Fatalf("rewritten SQL still references library membership: %s", q)
		}
		if !strings.Contains(q, "catalog_genres") {
			t.Fatalf("rewritten SQL dropped Horror branch: %s", q)
		}
	})

	t.Run("any rule with AND group drops AND group and keeps sibling hide branch", func(t *testing.T) {
		f, err := CompilePolicy([]core.LibraryExclusion{
			{
				Action:    "hide",
				MediaType: "movie",
				Match:     "any",
				Rules: []core.CollectionRule{
					groupRule("is", inArr, comedy),
					ratedR,
				},
			},
		}, "show")
		if err != nil {
			t.Fatal(err)
		}
		f = bindAllMembers(t, f, members)
		arr, indices := f.ForArrLibrary()
		if arr == f || !slices.Equal(indices, []int{0}) {
			t.Fatalf("got (%p==%p, %v), want distinct pointer and [0]", arr, f, indices)
		}
		if arr.Hidden(context.Background(), inArrComedy) {
			t.Fatal("AND group (In Arr AND Comedy) must not widen to Comedy")
		}
		if !arr.Hidden(context.Background(), inArrRatedR) {
			t.Fatal("R-rated sibling branch in OR rule must still hide")
		}
	})

	t.Run("all rule with OR group strips membership inside OR group", func(t *testing.T) {
		f, err := CompilePolicy([]core.LibraryExclusion{
			{
				Action:    "hide",
				MediaType: "movie",
				Match:     "all",
				Rules: []core.CollectionRule{
					groupRule("in", inArr, horror),
					oldYear,
				},
			},
		}, "show")
		if err != nil {
			t.Fatal(err)
		}
		f = bindAllMembers(t, f, members)
		arr, indices := f.ForArrLibrary()
		if arr == f || !slices.Equal(indices, []int{0}) {
			t.Fatalf("got (%p==%p, %v), want distinct pointer and [0]", arr, f, indices)
		}
		oldDrama := &core.Title{Key: 106, Type: core.TypeMovie, Genres: []string{"Drama"}, Year: 1995}
		if arr.Hidden(context.Background(), oldDrama) {
			t.Fatal("old non-Horror title must be visible after stripping In Arr from OR group")
		}
		if arr.Hidden(context.Background(), inArrHorror) {
			t.Fatal("new Horror title must be visible because year < 2000 is false")
		}
		if !arr.Hidden(context.Background(), inArrOldHorror) {
			t.Fatal("old Horror title must remain hidden")
		}
	})

	t.Run("negated group containing membership is dropped rather than inverted", func(t *testing.T) {
		// In an all-rule: dropping the isNot group drops the whole rule (does not widen to Drama).
		allF, err := CompilePolicy([]core.LibraryExclusion{
			{
				Action:    "hide",
				MediaType: "movie",
				Match:     "all",
				Rules: []core.CollectionRule{
					groupRule("isNot", inArr, comedy),
					drama,
				},
			},
		}, "show")
		if err != nil {
			t.Fatal(err)
		}
		allF = bindAllMembers(t, allF, members)
		allArr, allIdx := allF.ForArrLibrary()
		if allArr == allF || len(allIdx) != 0 {
			t.Fatalf("all isNot: got indices %v, want empty", allIdx)
		}
		if allArr.Hidden(context.Background(), inArrDrama) {
			t.Fatal("isNot group in AND rule must not invert or widen to Drama")
		}

		// In an any-rule: dropping the isNot group preserves sibling Horror hide branch.
		anyF, err := CompilePolicy([]core.LibraryExclusion{
			{
				Action:    "hide",
				MediaType: "movie",
				Match:     "any",
				Rules: []core.CollectionRule{
					groupRule("isNot", inArr),
					horror,
				},
			},
		}, "show")
		if err != nil {
			t.Fatal(err)
		}
		anyF = bindAllMembers(t, anyF, members)
		anyArr, anyIdx := anyF.ForArrLibrary()
		if anyArr == anyF || !slices.Equal(anyIdx, []int{0}) {
			t.Fatalf("any isNot: got indices %v, want [0]", anyIdx)
		}
		if anyArr.Hidden(context.Background(), inArrDrama) {
			t.Fatal("isNot group in OR rule must not invert to hide Drama")
		}
		if !anyArr.Hidden(context.Background(), inArrHorror) {
			t.Fatal("Horror sibling in OR rule must remain hidden")
		}
	})
}
