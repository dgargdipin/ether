package silo

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// Silo apps recognise a playback row by its section type: "continue_watching",
// "in_progress" and "next_up" are drawn as wide episode cards and offer
// "Remove from Next Up" per series. Any other type turns the Next Up row into
// a poster row cropped from the episode still.
func TestSiloSectionTypeForPlaybackRows(t *testing.T) {
	for purpose, want := range map[frontend.RowPurpose]string{
		frontend.RowContinue: "continue_watching",
		frontend.RowNextUp:   "next_up",
	} {
		if got := siloSectionType(frontend.Row{Purpose: purpose}, false); got != want {
			t.Errorf("siloSectionType(%s) = %q, want %q", purpose, got, want)
		}
	}
}
