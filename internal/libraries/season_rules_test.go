package libraries

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func specialsRule() core.LibraryExclusion {
	return core.LibraryExclusion{Name: "Hide specials", Action: "hide", MediaType: "season", Match: "any", Rules: []core.CollectionRule{
		{Field: core.RuleFieldSeasonNumber, Op: "is", Value: json.RawMessage(`0`)},
		{Field: core.RuleFieldSeasonTitle, Op: "is", Value: json.RawMessage(`"Specials"`)},
	}}
}

// The TV Shows library pins every title rule to "show", but a season rule
// keeps its own media type so it is saved and served as a season rule.
func TestSetRulesKeepsSeasonRules(t *testing.T) {
	s, _ := openService(t)
	ctx := context.Background()
	reality := core.LibraryExclusion{Name: "No Reality TV", MediaType: "mixed", Match: "all", Rules: []core.CollectionRule{{Field: "genre", Op: "is", Value: json.RawMessage(`"Reality"`)}}}
	if err := s.SetRules(ctx, core.LibraryShows, []core.LibraryExclusion{reality, specialsRule()}, "show"); err != nil {
		t.Fatal(err)
	}
	shows, err := s.Get(ctx, core.LibraryShows)
	if err != nil {
		t.Fatal(err)
	}
	if len(shows.Rules) != 2 || shows.Rules[0].MediaType != "show" || shows.Rules[1].MediaType != core.RuleMediaSeason {
		t.Fatalf("saved rules = %+v", shows.Rules)
	}
	if err := s.SetRules(ctx, core.LibraryMovies, []core.LibraryExclusion{specialsRule()}, "show"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("season rule on Movies: err=%v, want ErrInvalid", err)
	}
}

func TestShowSpecialsDefaultAndOverrides(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name, env string
		want      bool
	}{
		{"default", "", true},
		{"env off", "false", false},
		{"env on", "true", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ETHER_SHOW_SPECIALS", tt.env)
			s, db := openService(t)
			created, err := s.Create(ctx, "Another TV library", core.TypeShow, nil, "show", core.Presentations{})
			if err != nil || created.ShowSpecials != tt.want {
				t.Fatalf("created library shows specials = %v, err = %v", created.ShowSpecials, err)
			}
			for _, id := range []core.LibraryID{core.LibraryShows, created.ID} {
				lib, err := s.Get(ctx, id)
				if err != nil || lib.ShowSpecials != tt.want {
					t.Fatalf("library %d shows specials = %v, err = %v", id, lib.ShowSpecials, err)
				}
			}
			off := false
			if err := s.SetRuleSettings(ctx, created.ID, nil, "show", &off); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ETHER_SHOW_SPECIALS", "true")
			s, err = New(ctx, db, Options{})
			if err != nil {
				t.Fatal(err)
			}
			saved, err := s.Get(ctx, created.ID)
			if err != nil || saved.ShowSpecials || !saved.ShowSpecialsSet {
				t.Fatalf("saved off setting = %+v, err = %v", saved, err)
			}
		})
	}
}

func TestShowSpecialsAfterLibraryUpgrade(t *testing.T) {
	t.Setenv("ETHER_SHOW_SPECIALS", "")
	ctx := context.Background()
	old := store.WithMigrationCeiling(ctx, map[string]int{"libraries": 17})
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if err := store.Migrate(old, db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO libraries(id, key, name, source, media_type, created_at, updated_at)
VALUES (2, 'shows', 'TV Shows', 'catalogue', 'show', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var stored sql.NullInt64
	if err := db.QueryRowContext(ctx, "SELECT show_specials FROM libraries WHERE id=2").Scan(&stored); err != nil || stored.Valid {
		t.Fatalf("upgraded switch = %+v, err = %v", stored, err)
	}
	s, err := New(ctx, db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	lib, err := s.Get(ctx, core.LibraryShows)
	if err != nil || !lib.ShowSpecials {
		t.Fatalf("upgraded TV Shows shows specials = %v, err = %v", lib.ShowSpecials, err)
	}
}
