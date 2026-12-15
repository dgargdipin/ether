package onair

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/braedonsaunders/ether/internal/onair/scene"
)

func TestStudioValidationCorpus(t *testing.T) {
	type secondsCase struct {
		Seconds float64
		Valid   bool
	}
	var corpus struct {
		RoleDurations []secondsCase
		Posters       []secondsCase
		Layers        []struct {
			Start, End float64
			Valid      bool
		}
		Curves []struct {
			Keys  any
			Valid bool
		}
		Sounds []struct {
			Patch json.RawMessage
			Valid bool
		}
	}
	raw, err := os.ReadFile("testdata/studio-validation.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatal(err)
	}
	const duration = 8
	base := scene.Document{V: 1, Moment: "ident", Duration: duration}
	for _, c := range corpus.RoleDurations {
		if validRoleDuration(c.Seconds) != c.Valid {
			t.Errorf("duration %v: want valid=%v", c.Seconds, c.Valid)
		}
	}
	for _, c := range corpus.Posters {
		doc := base
		doc.Poster = c.Seconds
		if err := doc.Validate(); (err == nil) != c.Valid {
			t.Errorf("poster %v: want valid=%v, got %v", c.Seconds, c.Valid, err)
		}
	}
	for _, c := range corpus.Layers {
		doc := base
		doc.Layers = []scene.Layer{{ID: "layer", Type: "rect", Start: c.Start, End: c.End}}
		if err := doc.Validate(); (err == nil) != c.Valid {
			t.Errorf("layer %+v: got %v", c, err)
		}
	}
	for _, c := range corpus.Curves {
		doc := base
		doc.Layers = []scene.Layer{{ID: "layer", Type: "rect", X: map[string]any{"keys": c.Keys}}}
		if err := doc.Validate(); (err == nil) != c.Valid {
			t.Errorf("curve %v: want valid=%v, got %v", c.Keys, c.Valid, err)
		}
	}
	for _, c := range corpus.Sounds {
		sound := SceneSound{ID: "sound", AssetDigest: "tone", Volume: 1}
		if err := json.Unmarshal(c.Patch, &sound); err != nil {
			t.Fatal(err)
		}
		if validSoundSettings(sound, duration) != c.Valid {
			t.Errorf("sound %s: want valid=%v", c.Patch, c.Valid)
		}
	}
}
