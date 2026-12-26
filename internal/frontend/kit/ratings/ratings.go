// Package ratings projects score values without access to storage or providers.
package ratings

import (
	"math"

	"github.com/braedonsaunders/ether/internal/core"
)

type Badge struct {
	Source string  `json:"source"`
	Value  float64 `json:"value"`
	Scale  float64 `json:"scale"`
	Mark   string  `json:"mark,omitempty"`
	Votes  int64   `json:"votes,omitempty"`
	// State preserves an explicit provider classification that cannot be
	// derived from the score. Today MDBList uses it for Certified Fresh.
	State string `json:"state,omitempty"`
}

func (b Badge) PlexValue() float64 {
	if b.Scale <= 0 {
		return 0
	}
	return math.Round(b.Value/b.Scale*100) / 10
}

// PlexImage returns only icons understood by official Plex clients. Other
// providers remain explicitly named poster badges; they never impersonate IMDb.
func (b Badge) PlexImage() string {
	switch b.Source {
	case "imdb":
		return "imdb://image.rating"
	case "tmdb":
		return "themoviedb://image.rating"
	case "tomatoes":
		if b.Value/b.Scale >= .6 {
			return "rottentomatoes://image.rating.ripe"
		}
		return "rottentomatoes://image.rating.rotten"
	case "popcorn":
		if b.Value/b.Scale >= .6 {
			return "rottentomatoes://image.rating.upright"
		}
		return "rottentomatoes://image.rating.spilled"
	}
	return ""
}

func CanonicalSource(source string) string {
	switch source {
	case "letterbox":
		return "letterboxd"
	case "tomatoesaudience":
		return "popcorn"
	default:
		return source
	}
}

func (b Badge) Valid() bool {
	return b.Scale > 0 && !math.IsInf(b.Scale, 0) && b.Value >= 0 && b.Value <= b.Scale
}

// CatalogueBadge returns an eligible catalogue score, including a voted zero.
func CatalogueBadge(t *core.Title) *Badge {
	b := Badge{Source: "tmdb", Value: t.Rating, Scale: 10, Votes: int64(t.VoteCount)}
	if b.Votes <= 0 || !b.Valid() {
		return nil
	}
	return &b
}

type SlotReason uint8

const (
	SlotDisabled SlotReason = iota
	SlotDefault
	SlotSelected
	SlotMissing
	SlotFallback
)

// ResolveSlot resolves one rating preference using the scores available to
// the caller. The reason lets clients preserve a pre-existing default score.
func ResolveSlot(source, missing string, badges []Badge, catalogue *Badge) (*Badge, SlotReason) {
	switch source {
	case "none":
		return nil, SlotDisabled
	case "":
		return catalogue, SlotDefault
	}
	source = CanonicalSource(source)
	for _, b := range badges {
		if b.Source == source && b.Valid() {
			return &b, SlotSelected
		}
	}
	if missing != "none" && catalogue != nil {
		return catalogue, SlotFallback
	}
	return nil, SlotMissing
}
