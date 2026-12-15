package core

// SeasonSplit describes the part of a single catalogue season that releases
// publish as a later season of its own ("S02E01" or "S02E13" for the
// thirteenth episode of a season TMDB does not divide).
type SeasonSplit struct {
	Season int // the season number releases give this part (2 or later)
	Offset int // catalogue episodes before the part
	Length int // catalogue episodes in the part
	// Titles names the season's episodes by catalogue episode number.
	Titles map[int]string
	// RequireTitle is set when broadcast dates suggest a split and the release
	// must name the episode to confirm that it uses the split.
	RequireTitle bool
}
