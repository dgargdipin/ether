package overlays

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestPostersPlusShareLinkDropsKeysAndExpandsShortNames(t *testing.T) {
	link := "https://pp.example/poster?tmdb_id={tmdb_id?}&imdb_id={imdb_id?}&type={type}&shape={shape}" +
		"&access_key=SECRET-A&tmdb_key=SECRET-B&mdblist_key=SECRET-C&rdm=4&rating_display_mode=2" +
		"&vpcb=0&sm=notch&mw=lb:.8,rt:.2&lf=oswald&share=1"
	got, err := readPostersPlusDesign(strings.NewReader(link))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), "SECRET") || strings.Contains(string(raw), "pp.example") {
		t.Fatalf("import leaked a key or the link's host: %s", raw)
	}
	for _, name := range []string{"access_key", "imdb_id", "mdblist_key", "tmdb_id", "tmdb_key", "type"} {
		if !strings.Contains(strings.Join(got.Removed, ","), name) {
			t.Fatalf("removed = %v, missing %s", got.Removed, name)
		}
	}
	// The long spelling wins over the short one, as upstream reads it.
	if got.Design.RatingLayout != RatingLayoutClean || got.Design.RibbonShape != RibbonShapeNotch || got.Design.Vignette != VignetteDark {
		t.Fatalf("design = %+v", got.Design)
	}
	if got.Shape != "portrait" {
		t.Fatalf("shape = %q", got.Shape)
	}
	if !hasPostersPlusRow(got, "Label font: oswald", "ready") || got.Design.Layers == nil || got.Design.Layers.Font != "oswald" {
		t.Fatalf("font not reported: %+v", got.Report)
	}
	if !hasPostersPlusRow(got, "movie_weights", "skipped") {
		t.Fatalf("weights not reported as data: %+v", got.Report)
	}
}

func TestPostersPlusDefaultsAreReported(t *testing.T) {
	got, err := readPostersPlusDesign(strings.NewReader("share=1"))
	if err != nil {
		t.Fatal(err)
	}
	// Upstream defaults: Rating Bar, diagonal sash, dark high bands, Quality Notch, Inter.
	if got.Design.RatingLayout != RatingLayoutScoreBar || got.Design.RibbonShape != RibbonShapeSash ||
		got.Design.Vignette != VignetteDark || got.Design.ArtworkMode != ArtworkModeTextless {
		t.Fatalf("design = %+v", got.Design)
	}
	for _, name := range []string{"Dark top shade (high)", "Dark bottom shade (high)", "Rating bar", "Label font: inter", "Quality notch"} {
		found := false
		for _, row := range got.Report {
			found = found || row.Name == name
		}
		if !found {
			t.Fatalf("default element %q not reported: %+v", name, got.Report)
		}
	}
	// Ready means the fidelity corpus proves the layer; keep this list in
	// step with what scripts/postersplus-fidelity measures.
	exact := map[string]bool{
		"Textless artwork with title logo": true, "Logo size and position": true,
		"Dark top shade (high)": true, "Dark bottom shade (high)": true, "Label font: inter": true,
		"Minimalist line": true, "Rating text colour": true, "Diagonal sash": true, "Clean rating": true, "Rating bar": true, "Quality notch": true,
	}
	for _, row := range got.Report {
		if row.Status == "ready" && !exact[row.Name] {
			t.Fatalf("only proven layers may be ready: %+v", row)
		}
	}
}

func TestPostersPlusLandscapeReadsLandscapeValues(t *testing.T) {
	got, err := readPostersPlusDesign(strings.NewReader("shape=landscape&_art=original&rdm=3&_vpcb=0&vpcb=1&bgr=off&_bgr=high"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Shape != "landscape" || got.Design.Landscape == nil || !*got.Design.Landscape {
		t.Fatalf("not landscape: %+v", got)
	}
	if got.Design.ArtworkMode != ArtworkModeOriginal || got.Design.Vignette != VignetteDark {
		t.Fatalf("landscape values not read first: %+v", got.Design)
	}
}

func TestPostersPlusRejectsNonsenseAndHugeLinks(t *testing.T) {
	if _, err := readPostersPlusDesign(strings.NewReader("   ")); err == nil {
		t.Fatal("empty link accepted")
	}
	var b strings.Builder
	for i := range maxPostersPlusParams + 1 {
		fmt.Fprintf(&b, "p%d=1&", i)
	}
	if _, err := readPostersPlusDesign(strings.NewReader(b.String())); err == nil {
		t.Fatal("oversized link accepted")
	}
	got, err := readPostersPlusDesign(strings.NewReader("rdm=3&made_up_setting=1&BAD%20NAME=2"))
	if err != nil {
		t.Fatal(err)
	}
	if !hasPostersPlusRow(got, "made_up_setting", "skipped") {
		t.Fatalf("unknown setting not listed: %+v", got.Report)
	}
}

func TestPostersPlusImportRoute(t *testing.T) {
	r := chi.NewRouter()
	r.Post("/import/{format:ether|kometa|postersplus}", importStudioDesign)
	body := `{"text":"https://pp.example/poster?rdm=3&access_key=SECRET&share=1"}`
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/import/postersplus", strings.NewReader(body)))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "SECRET") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	var out postersPlusImport
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Design.RatingLayout != RatingLayoutMinimalist {
		t.Fatalf("decode %v: %+v", err, out)
	}
}

func hasPostersPlusRow(got postersPlusImport, name, status string) bool {
	for _, row := range got.Report {
		if row.Name == name && row.Status == status {
			return true
		}
	}
	return false
}
