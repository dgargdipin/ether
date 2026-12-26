package libraryfilter

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func hideSpecialsGroup() core.LibraryExclusion {
	num, _ := json.Marshal(0)
	name, _ := json.Marshal("Specials")
	return core.LibraryExclusion{
		Name: "Hide specials", Action: "hide", MediaType: core.RuleMediaSeason, Match: "any",
		Rules: []core.CollectionRule{
			{Field: core.RuleFieldSeasonNumber, Op: "is", Value: num},
			{Field: core.RuleFieldSeasonTitle, Op: "is", Value: name},
		},
	}
}

func TestSeasonRulesHideSpecials(t *testing.T) {
	f, err := CompilePolicy([]core.LibraryExclusion{hideSpecialsGroup()}, "show")
	if err != nil {
		t.Fatal(err)
	}
	if !f.HasSeasonRules() {
		t.Fatal("season rule not compiled")
	}
	for _, tc := range []struct {
		number int
		title  string
		hidden bool
	}{
		{0, "Specials", true},
		{0, "Season 0", true},   // season 0 (or "00") whatever it is called
		{7, " specials ", true}, // named Specials, any case and spacing
		{1, "Season 1", false},
		{2, "Special Edition", false},
	} {
		if got := f.SeasonHidden(tc.number, tc.title); got != tc.hidden {
			t.Errorf("SeasonHidden(%d, %q) = %v, want %v", tc.number, tc.title, got, tc.hidden)
		}
	}
}

// A season rule never touches title visibility: the title rules, previews
// and first-match indices see only title groups.
func TestSeasonRulesStayOutOfTitleRules(t *testing.T) {
	genre, _ := json.Marshal([]string{"horror"})
	horror := core.LibraryExclusion{Action: "hide", MediaType: "show", Match: "all",
		Rules: []core.CollectionRule{{Field: "genre", Op: "in", Value: genre}}}
	f, err := CompilePolicy([]core.LibraryExclusion{hideSpecialsGroup(), horror}, "show")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.rules) != 1 || len(f.seasonRules) != 1 {
		t.Fatalf("rules=%d seasonRules=%d, want 1 and 1", len(f.rules), len(f.seasonRules))
	}
	show := &core.Title{Type: core.TypeShow, Title: "Bluey", Genres: []string{"animation"}}
	if f.Hidden(context.Background(), show) {
		t.Fatal("a season rule hid a show")
	}
	kept, idx := PreviewableRules([]core.LibraryExclusion{hideSpecialsGroup(), horror})
	if len(kept) != 1 || idx[0] != 1 {
		t.Fatalf("preview kept %d rules at %v, want only the title rule at 1", len(kept), idx)
	}
	shows, err := CompileLibraryPolicies(nil, "show", []core.LibraryExclusion{hideSpecialsGroup()}, "show")
	if err != nil {
		t.Fatalf("TV Shows policy with a season rule: %v", err)
	}
	if !shows.SeasonHidden(0, "Specials") || len(shows.rules) != 0 {
		t.Fatalf("TV Shows policy: seasonHidden=%v titleRules=%d", shows.SeasonHidden(0, "Specials"), len(shows.rules))
	}
}

func TestSeasonRulesFirstMatchAndValidation(t *testing.T) {
	keep := hideSpecialsGroup()
	keep.Action, keep.Name = "show", "Keep Bluey specials named Minisodes"
	minis, _ := json.Marshal("Minisodes")
	keep.Rules = []core.CollectionRule{{Field: core.RuleFieldSeasonTitle, Op: "is", Value: minis}}
	f, err := CompilePolicy([]core.LibraryExclusion{keep, hideSpecialsGroup()}, "show")
	if err != nil {
		t.Fatal(err)
	}
	if f.SeasonHidden(0, "Minisodes") || !f.SeasonHidden(0, "Specials") {
		t.Fatal("first matching season rule should win")
	}
	bad := hideSpecialsGroup()
	g, _ := json.Marshal([]string{"horror"})
	bad.Rules = []core.CollectionRule{{Field: "genre", Op: "in", Value: g}}
	if _, err := CompilePolicy([]core.LibraryExclusion{bad}, "show"); err == nil {
		t.Fatal("a title field in a season rule should be rejected")
	}
	scoped := hideSpecialsGroup()
	scoped.Scope = core.VisibilityDiscovery
	if _, err := CompilePolicy([]core.LibraryExclusion{scoped}, "show"); err == nil {
		t.Fatal("a browsing-only season rule should be rejected")
	}
	if _, err := CompilePluginPolicy([]core.LibraryExclusion{hideSpecialsGroup()}, "show", nil); err == nil {
		t.Fatal("a plugin library should reject season rules")
	}
}
