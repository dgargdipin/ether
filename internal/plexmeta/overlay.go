// Package plexmeta caches Plex metadata-provider details for Plex apps.
// TMDB stays the catalogue and the fallback. Viewer policy uses the safer
// (more mature) of the TMDB and Plex content ratings when this overlay is
// on; Plex apps still display Plex's own rating. Date-added stays the
// catalogue release/air date — Plex dates never change addedAt.
package plexmeta

import (
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
)

// Overlay is one title's cached Plex metadata. Empty fields mean "keep TMDB".
type Overlay struct {
	Slug                string    `json:"slug,omitempty"`
	ContentRating       string    `json:"contentRating,omitempty"`
	Year                int       `json:"year,omitempty"`
	AvailableAt         time.Time `json:"availableAt,omitempty"`
	Summary             string    `json:"summary,omitempty"`
	Tagline             string    `json:"tagline,omitempty"`
	Studio              string    `json:"studio,omitempty"`
	ThumbURL            string    `json:"thumbUrl,omitempty"`
	ArtURL              string    `json:"artUrl,omitempty"`
	Rating              float64   `json:"rating,omitempty"`
	AudienceRating      float64   `json:"audienceRating,omitempty"`
	RatingImage         string    `json:"ratingImage,omitempty"`
	AudienceRatingImage string    `json:"audienceRatingImage,omitempty"`
	Ratings             []Rating  `json:"ratings,omitempty"`
	Genres              []string  `json:"genres,omitempty"`
	Cast                []Person  `json:"cast,omitempty"`
	Directors           []Person  `json:"directors,omitempty"`
	Writers             []Person  `json:"writers,omitempty"`
}

// Rating is a provider score on Plex's 0–10 scale.
type Rating struct {
	Image string  `json:"image"`
	Type  string  `json:"type"`
	Value float64 `json:"value"`
}

// Person is a Plex Role/Director/Writer tag.
type Person struct {
	Name  string `json:"name,omitempty"`
	Role  string `json:"role,omitempty"`
	Thumb string `json:"thumb,omitempty"`
}

// Cached is a stored overlay plus when it was fetched.
type Cached struct {
	Overlay
	FetchedAt time.Time
	GUID      string
}

// Empty reports a cache hit that carries no display fields (a recorded miss).
func (o Overlay) Empty() bool {
	return o.Slug == "" && o.ContentRating == "" && o.Year == 0 && o.AvailableAt.IsZero() &&
		o.Summary == "" && o.Tagline == "" && o.Studio == "" &&
		o.ThumbURL == "" && o.ArtURL == "" && o.Rating == 0 && o.AudienceRating == 0 &&
		o.RatingImage == "" && o.AudienceRatingImage == "" &&
		len(o.Ratings) == 0 && len(o.Genres) == 0 && len(o.Cast) == 0 && len(o.Directors) == 0 && len(o.Writers) == 0
}

// Stale reports that the row should be refreshed in the background.
func (c Cached) Stale(now time.Time) bool {
	return c.FetchedAt.IsZero() || now.Sub(c.FetchedAt) >= cacheTTL
}

// ApplyDisplay copies present Plex fields onto t for the Plex convert path.
// Released and AddedAt stay on the caller — Plex dates must not change
// date-added. TMDB genres and person ids stay; Plex only enriches matching
// names so person pages and genre filters keep working.
func ApplyDisplay(t *core.Title, o Overlay) {
	if t == nil || o.Empty() {
		return
	}
	if o.ContentRating != "" {
		t.ContentRating = o.ContentRating
	}
	if o.Year > 0 {
		t.Year = o.Year
	}
	if o.Summary != "" {
		t.Summary = o.Summary
	}
	if o.Tagline != "" {
		t.Tagline = o.Tagline
	}
	if o.Studio != "" {
		t.Studios = []string{o.Studio}
	}
	if o.AudienceRating > 0 {
		t.Rating = o.AudienceRating
	} else if o.Rating > 0 {
		t.Rating = o.Rating
	}
	if o.ThumbURL != "" {
		if t.Type == core.TypeEpisode {
			if t.StillPath == "" {
				t.StillPath = RemoteArt
			}
		} else if t.PosterPath == "" {
			t.PosterPath = RemoteArt
		}
	}
	if o.ArtURL != "" && t.BackdropPath == "" {
		t.BackdropPath = RemoteArt
	}
	t.Cast = enrichPeople(t.Cast, o.Cast)
	t.Directors = enrichPeople(t.Directors, o.Directors)
	t.Writers = enrichPeople(t.Writers, o.Writers)
}

// RemoteArt is the sentinel ApplyDisplay writes when Plex supplies artwork
// and TMDB has none, so convert can emit a thumb URL and images can fall back.
const RemoteArt = "plex"

// SaferRating keeps the stricter rating. Missing labels provide no evidence;
// explicit unknown ratings and uncertified adult titles fail closed.
func SaferRating(tmdb, plex string) string {
	tmdb, plex = strings.TrimSpace(tmdb), strings.TrimSpace(plex)
	if plex == "" {
		return tmdb
	}
	if tmdb == "" {
		return plex
	}
	if tmdb == contentrating.UncertifiedAdult || plex == contentrating.UncertifiedAdult {
		return contentrating.UncertifiedAdult
	}
	if overlayRatingRank(plex) > overlayRatingRank(tmdb) {
		return plex
	}
	return tmdb
}

const unknownOverlayRank = int(contentrating.Adult) + 1

func overlayRatingRank(rating string) int {
	level := contentrating.EnforceLevelOf(rating)
	if level == contentrating.Unrated && strings.TrimSpace(rating) != "" {
		return unknownOverlayRank
	}
	return int(level)
}

func enrichPeople(existing []core.Person, plex []Person) []core.Person {
	if len(plex) == 0 || len(existing) == 0 {
		return existing
	}
	normalize := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	byName := make(map[string][]Person, len(plex))
	for _, p := range plex {
		if name := normalize(p.Name); name != "" {
			byName[name] = append(byName[name], p)
		}
	}
	type nameRole struct{ name, role string }
	names := make(map[string]int, len(existing))
	roles := make(map[nameRole]int, len(existing))
	for _, p := range existing {
		name := normalize(p.Name)
		names[name]++
		roles[nameRole{name, normalize(p.Role)}]++
	}
	out := append([]core.Person(nil), existing...)
	for i := range out {
		name, role := normalize(out[i].Name), normalize(out[i].Role)
		candidates := byName[name]
		var p Person
		if len(candidates) == 1 && names[name] == 1 {
			p = candidates[0]
		} else if role != "" && roles[nameRole{name, role}] == 1 {
			matches := 0
			for _, candidate := range candidates {
				if normalize(candidate.Role) == role {
					p = candidate
					matches++
				}
			}
			if matches != 1 {
				continue
			}
		} else {
			continue
		}
		if p.Role != "" {
			out[i].Role = p.Role
		}
		if p.Thumb != "" {
			out[i].ThumbPath = p.Thumb
		}
	}
	return out
}
