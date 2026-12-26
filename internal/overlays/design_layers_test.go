package overlays

import "testing"

func TestLabelFontsParse(t *testing.T) {
	for _, f := range LabelFonts() {
		if _, err := parsedLabelFont(f.ID); err != nil {
			t.Fatalf("%s: %v", f.ID, err)
		}
		if hintedAdvances(f.ID, 30)['★'] == 0 && hintedAdvances(f.ID, 30) == nil {
			t.Fatalf("%s: no hinted advance table", f.ID)
		}
	}
	if validateDesignLayers(&DesignLayers{Font: "comic"}) == nil {
		t.Fatal("unknown font accepted")
	}
}
