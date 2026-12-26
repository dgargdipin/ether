package app

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
)

// Library season rules (Libraries › Rules, "Seasons" groups such as Hide
// specials) remove a show's matching seasons and their episodes from season
// and episode lists. Season lists carry no library context, so a library's
// season rules apply to every show in that library wherever it is opened; the
// built-in TV Shows library's apply to every show.

type seasonRuleSet struct {
	lib    core.Library
	filter *libraryfilter.Filter
}

type seasonRuleCache struct {
	mu   sync.Mutex
	gen  uint64
	at   time.Time
	sets []seasonRuleSet
}

// seasonRuleSets returns the compiled season rules of every library that has
// any, recompiled when a library changes.
func (a *App) seasonRuleSets(ctx context.Context) []seasonRuleSet {
	if a == nil || a.libraries == nil {
		return nil
	}
	c := &a.seasonRules
	c.mu.Lock()
	gen := a.libraries.Generation()
	if c.gen == gen && time.Since(c.at) < 30*time.Second {
		sets := c.sets
		c.mu.Unlock()
		return sets
	}
	defer c.mu.Unlock()
	libs, err := a.libraries.List(ctx)
	if err != nil {
		return nil
	}
	sets := []seasonRuleSet{{lib: core.Library{ID: core.LibraryShows, ShowSpecials: a.libraries.ShowSpecialsDefault()}}}
	for _, lib := range libs {
		if !lib.SupportsSeasonRules() {
			continue
		}
		specs := libraryfilter.SeasonRuleSpecs(lib.Rules)
		if lib.ID != core.LibraryShows && !lib.ShowSpecialsSet && len(specs) == 0 {
			continue
		}
		f, _ := libraryfilter.CompilePolicy(specs, "show")
		set := seasonRuleSet{lib: lib, filter: f}
		if lib.ID == core.LibraryShows {
			sets[0] = set
		} else {
			sets = append(sets, set)
		}
	}
	c.gen, c.at, c.sets = gen, time.Now(), sets
	return sets
}

// seasonHider evaluates explicit rules first. A matching Hide in any member
// library applies everywhere. An explicit Show overrides the specials default.
// Explicit settings in member libraries replace the built-in fallback. If
// several member libraries set the switch, any enabled switch shows specials.
func (a *App) seasonHider(ctx context.Context, sets []seasonRuleSet, show core.RatingKey) func(int, string, bool) bool {
	var showTitle *core.Title
	var loadedShow bool
	var members map[core.LibraryID]bool
	return func(number int, name string, canonicalSpecial bool) bool {
		name = defaultSeasonName(number, name)
		special := isSpecialSeason(number, name, canonicalSpecial)
		showByRule, customDefault, customShow := false, false, false
		for _, set := range sets {
			if !special && !set.filter.HasSeasonRules() {
				continue
			}
			lib := set.lib
			if lib.ID != core.LibraryShows {
				if !loadedShow {
					loadedShow = true
					if a.catalog != nil {
						showTitle, _ = a.catalog.CachedGet(ctx, show)
					}
					members = make(map[core.LibraryID]bool)
				}
				if showTitle == nil {
					continue
				}
				in, known := members[lib.ID]
				if !known {
					in = a.libProfiles.InLibrary(ctx, showTitle, lib.ID)
					members[lib.ID] = in
				}
				if !in {
					continue
				}
			}
			hidden, matched := set.filter.SeasonDecision(number, name)
			if hidden {
				return true
			}
			showByRule = showByRule || matched
			if lib.ID != core.LibraryShows && lib.ShowSpecialsSet {
				customDefault = true
				customShow = customShow || lib.ShowSpecials
			}
		}
		showSpecials := sets[0].lib.ShowSpecials
		if customDefault {
			showSpecials = customShow
		}
		return special && !showByRule && !showSpecials
	}
}

// withoutHiddenSeasons drops seasons, and episodes of seasons, that a library
// season rule hides. Other titles pass through.
func (a *App) withoutHiddenSeasons(ctx context.Context, items []core.Title) []core.Title {
	if len(items) == 0 {
		return items
	}
	var sets []seasonRuleSet
	var initialized bool
	var hiders map[core.RatingKey]func(int, string, bool) bool
	var out []core.Title
	for i, item := range items {
		if (item.Type != core.TypeSeason && item.Type != core.TypeEpisode) || item.Key.IsPluginKey() || item.Key.IsLocalPersonalKey() {
			if out != nil {
				out = append(out, item)
			}
			continue
		}
		if !initialized {
			sets = a.seasonRuleSets(ctx)
			if len(sets) == 0 {
				return items
			}
			initialized = true
		}
		show, name := item.ShowKey, item.SeasonTitle
		if item.Type == core.TypeSeason {
			name = item.Title
			if show == 0 {
				show = item.ParentKey
			}
		}
		key := item.Key
		if show == 0 && !key.Allocated() && (key.Kind() == core.KindEpisode || key.Kind() == core.KindSeason) {
			show = core.ShowKey(key.TMDB())
		}
		canonicalSpecial := !key.Allocated() && key.Kind() == core.KindEpisode && key.Season() == 0
		var hidden bool
		if len(sets) == 1 && !sets[0].filter.HasSeasonRules() {
			hidden = !sets[0].lib.ShowSpecials && isSpecialSeason(item.Season, name, canonicalSpecial)
		} else if hide := hiders[show]; hide != nil {
			hidden = hide(item.Season, name, canonicalSpecial)
		} else {
			if hiders == nil {
				hiders = make(map[core.RatingKey]func(int, string, bool) bool)
			}
			hide := a.seasonHider(ctx, sets, show)
			hiders[show] = hide
			hidden = hide(item.Season, name, canonicalSpecial)
		}
		if show != 0 && hidden {
			if out == nil {
				out = append(make([]core.Title, 0, len(items)-1), items[:i]...)
			}
		} else if out != nil {
			out = append(out, item)
		}
	}
	if out == nil {
		return items
	}
	return out
}

func isSpecialSeason(number int, name string, canonicalSpecial bool) bool {
	return canonicalSpecial || number == 0 || strings.EqualFold(strings.TrimSpace(name), "Specials")
}

// defaultSeasonName is the name the catalogue gives a season without its own.
func defaultSeasonName(number int, name string) string {
	if name != "" {
		return name
	}
	if number == 0 {
		return "Specials"
	}
	return "Season " + strconv.Itoa(number)
}
