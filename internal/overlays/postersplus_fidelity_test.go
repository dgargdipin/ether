package overlays

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/ratings"
	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

// The fidelity harness compares Ether renders of imported PostersPlus designs
// with PostersPlus's own renders of the same settings on the same base art,
// logo, canvas and facts. It writes files for review and never runs in CI:
//
//	ETHER_POSTERPLUS_FIDELITY=<dir> go test ./internal/overlays -run PostersPlusFidelity
//
// Step "fixtures" writes the shared base assets. The PostersPlus reference
// renders are then made outside Go (testdata/postersplus/README.md), and the
// second run renders Ether, scores both and writes difference images.

type fidelityFacts struct {
	Kind          string   `json:"kind"`
	Genre         string   `json:"genre"`
	Year          int      `json:"year"`
	Score100      int      `json:"score100"`
	ContentRating string   `json:"contentRating"`
	AgeYears      int      `json:"ageYears"`
	Quality       []string `json:"quality"`
	NewSeason     bool     `json:"newSeason"`
}

var postersPlusFidelityFacts = fidelityFacts{
	Kind: "series", Genre: "Drama", Year: 2025, Score100: 86, ContentRating: "TV-14", AgeYears: 14,
	Quality: []string{"4K", "DV"}, NewSeason: true,
}

type fidelityScore struct {
	Design       string  `json:"design"`
	Base         string  `json:"base"`
	MAE          float64 `json:"meanAbsoluteError"`
	RMSE         float64 `json:"rootMeanSquareError"`
	ChangedShare float64 `json:"changedShare"`
	PSNR         float64 `json:"psnr"`
	SSIM         float64 `json:"ssim"`
	// Gate is the owner's release bar: PSNR >= 40 dB or SSIM >= 0.99, with
	// the side-by-side pair also checked by eye.
	Gate     bool `json:"gate"`
	Ready    int  `json:"ready"`
	Adjusted int  `json:"adjusted"`
	Skipped  int  `json:"skipped"`
	// Rows classifies every import row that is not ready. Complete needs
	// the gate and no "approximated" row.
	Rows     []fidelityRow `json:"rows,omitempty"`
	Complete bool          `json:"complete"`
}

// fidelityRow says what a not-ready import row means for the design:
// "inactive" changes nothing anywhere for this design; "data" picks which
// score or label is shown, drawn exactly once picked; "approximated" is a
// visible or editable feature Ether does not reproduce exactly.
type fidelityRow struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	Effect string `json:"effect"`
	Note   string `json:"note"`
}

func classifyFidelityRow(row overlayImport) fidelityRow {
	out := fidelityRow{Name: row.Name, Status: row.Status, Reason: row.Reason, Effect: "approximated", Note: "drawn differently or not drawn"}
	switch {
	case row.Reason == "unused":
		out.Effect, out.Note = "inactive", "nothing in this design uses it"
	case row.Reason == "no_art":
		// Every fidelity reference is rendered on art, so the no-art
		// background never draws. A title with no art stays unresolved:
		// see the contract's fallback background notes.
		out.Effect, out.Note = "inactive", "only draws for a title with no art; this reference has art. No-art titles stay unresolved"
	case row.Reason == "data_source" && (strings.HasSuffix(row.Name, "_weights") || strings.HasSuffix(row.Name, "_rating_source") || row.Name == "fallback_to_imdb"):
		out.Effect, out.Note = "data", "chooses which score is shown; Ether uses its own ratings, and the score is drawn exactly"
	case row.Reason == "data_source" && strings.HasSuffix(row.Name, " labels"):
		out.Effect, out.Note = "data", "which label shows comes from Ether's title facts; a given label is drawn exactly"
	}
	return out
}

func TestPostersPlusFidelity(t *testing.T) {
	dir := os.Getenv("ETHER_POSTERPLUS_FIDELITY")
	if dir == "" {
		t.Skip("set ETHER_POSTERPLUS_FIDELITY to a review directory")
	}
	s := New(nil, Options{})
	if err := writeFidelityFixtures(s, filepath.Join(dir, "base")); err != nil {
		t.Fatal(err)
	}
	designs, err := filepath.Glob(filepath.Join(dir, "designs", "*.query"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(designs)
	var scores []fidelityScore
	for _, path := range designs {
		id := strings.TrimSuffix(filepath.Base(path), ".query")
		query, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		imported, err := readPostersPlusDesign(strings.NewReader(string(query)))
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		report, _ := json.MarshalIndent(imported, "", "  ")
		if err := os.WriteFile(filepath.Join(dir, "ether", id+".import.json"), report, 0o644); err != nil {
			if err := os.MkdirAll(filepath.Join(dir, "ether"), 0o755); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(dir, "ether", id+".import.json"), report, 0o644)
		}
		refPath := filepath.Join(dir, "postersplus", id+".png")
		ref, err := readPNG(refPath)
		if err != nil {
			t.Logf("%s: no reference render yet (%v)", id, err)
			continue
		}
		cfg := normalizeSettings(ApplyOverride(Settings{RatingSources: imported.RatingSources}, imported.Design))
		if err := validateSettings(cfg); err != nil {
			t.Fatalf("%s: imported settings invalid: %v", id, err)
		}
		base := "textless"
		if cfg.ArtworkMode != ArtworkModeTextless {
			base = "original"
		}
		if imported.Shape == "landscape" {
			base = "landscape_" + base
		}
		withLogo := strings.HasSuffix(base, "textless")
		if spec, err := os.ReadFile(filepath.Join(dir, "designs", id+".base")); err == nil {
			// Probe designs name their own art, as render_reference.py reads them.
			words := strings.Fields(string(spec))
			base, withLogo = strings.TrimSuffix(words[0], ".png"), slices.Contains(words[1:], "logo")
		}
		got, err := renderFidelityEther(s, dir, base, withLogo, imported.Shape == "landscape", cfg)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if err := writePNG(filepath.Join(dir, "ether", id+".png"), got); err != nil {
			t.Fatal(err)
		}
		score, diff := comparePosters(ref, got)
		score.Design, score.Base = id, base
		for _, row := range imported.Report {
			if row.Status != "ready" {
				score.Rows = append(score.Rows, classifyFidelityRow(row))
			}
			switch row.Status {
			case "ready":
				score.Ready++
			case "adjusted":
				score.Adjusted++
			default:
				score.Skipped++
			}
		}
		if err := writePNG(filepath.Join(dir, "diff", id+".png"), diff); err != nil {
			t.Fatal(err)
		}
		if err := writePNG(filepath.Join(dir, "pairs", id+".png"), sideBySide(ref, got)); err != nil {
			t.Fatal(err)
		}
		score.Complete = score.Gate && !slices.ContainsFunc(score.Rows, func(r fidelityRow) bool { return r.Effect == "approximated" })
		scores = append(scores, score)
		gate := "FAIL"
		if score.Gate {
			gate = "pass"
		}
		if score.Complete {
			gate = "DONE"
		}
		t.Logf("%-40s %s PSNR=%5.2f SSIM=%.4f MAE=%6.2f changed=%5.1f%% base=%s ready=%d adjusted=%d skipped=%d",
			id, gate, score.PSNR, score.SSIM, score.MAE, 100*score.ChangedShare, base, score.Ready, score.Adjusted, score.Skipped)
	}
	out, _ := json.MarshalIndent(scores, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "scores.json"), out, 0o644); err != nil {
		t.Fatal(err)
	}
}

func renderFidelityEther(s *Service, dir, base string, withLogo, landscape bool, cfg Settings) (*image.RGBA, error) {
	cfg.landscapeTarget = landscape
	var art *image.RGBA
	var err error
	if hexColor, ok := strings.CutPrefix(base, "flat:"); ok {
		w, h := 500, 750
		if landscape {
			w, h = 1000, 563
		}
		art = image.NewRGBA(image.Rect(0, 0, w, h))
		c := parseHexAccent(hexColor)
		draw.Draw(art, art.Bounds(), image.NewUniform(color.RGBA{R: c.R, G: c.G, B: c.B, A: 255}), image.Point{}, draw.Src)
	} else if art, err = readPNG(filepath.Join(dir, "base", base+".png")); err != nil {
		return nil, err
	}
	var logo []byte
	if withLogo {
		if logo, err = os.ReadFile(filepath.Join(dir, "base", "logo.png")); err != nil {
			return nil, err
		}
	}
	f := postersPlusFidelityFacts
	title := core.Title{Type: core.TypeShow, Year: f.Year, Genres: []string{f.Genre}, Runtime: 48 * time.Minute, ContentRating: f.ContentRating}
	facts := Facts{NewSeason: f.NewSeason, Width: 3840, Height: 2160, DolbyVision: true}
	scores := []ratings.Badge{{Source: "imdb", Value: float64(f.Score100) / 10, Scale: 10}}
	plan := posterPlan(&title, cfg, time.Time{}, facts, scores, nil, nil, "en-US")
	if err := s.paintStudio(context.Background(), art, plan.Elements, plan.Labels, logo, cfg); err != nil {
		return nil, err
	}
	return art, nil
}

func comparePosters(ref, got *image.RGBA) (fidelityScore, *image.RGBA) {
	b := ref.Bounds().Intersect(got.Bounds())
	diff := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	var abs, sq float64
	changed, n := 0, 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g := ref.RGBAAt(x, y), got.RGBAAt(x, y)
			d := [3]float64{float64(r.R) - float64(g.R), float64(r.G) - float64(g.G), float64(r.B) - float64(g.B)}
			peak := 0.0
			for _, v := range d {
				abs += math.Abs(v)
				sq += v * v
				peak = max(peak, math.Abs(v))
			}
			if peak > 24 {
				changed++
			}
			n++
			// Grey copy of the reference, with differences in red by strength.
			grey := uint8((int(r.R)*3 + int(r.G)*6 + int(r.B)) / 30)
			heat := uint8(min(255, peak*2))
			diff.SetRGBA(x-b.Min.X, y-b.Min.Y, color.RGBA{R: max(grey, heat), G: grey, B: grey, A: 255})
		}
	}
	samples := float64(n * 3)
	mse := sq / samples
	psnr := math.Inf(1)
	if mse > 0 {
		psnr = 10 * math.Log10(255*255/mse)
	}
	score := fidelityScore{MAE: abs / samples, RMSE: math.Sqrt(mse), ChangedShare: float64(changed) / float64(n), PSNR: math.Min(psnr, 99)}
	score.SSIM = ssim(ref, got, b)
	score.Gate = score.PSNR >= 40 || score.SSIM >= .99
	return score, diff
}

// ssim is the mean structural similarity of the luma planes (Wang et al.
// 2004: 11x11 Gaussian window, sigma 1.5, K1 0.01, K2 0.03).
func ssim(a, b *image.RGBA, r image.Rectangle) float64 {
	w, h := r.Dx(), r.Dy()
	luma := func(img *image.RGBA) []float64 {
		out := make([]float64, w*h)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				c := img.RGBAAt(r.Min.X+x, r.Min.Y+y)
				out[y*w+x] = .299*float64(c.R) + .587*float64(c.G) + .114*float64(c.B)
			}
		}
		return out
	}
	x, y := luma(a), luma(b)
	const radius = 5
	var kernel [2*radius + 1]float64
	sum := 0.0
	for i := range kernel {
		d := float64(i - radius)
		kernel[i] = math.Exp(-d * d / (2 * 1.5 * 1.5))
		sum += kernel[i]
	}
	for i := range kernel {
		kernel[i] /= sum
	}
	blur := func(src []float64) []float64 {
		tmp, out := make([]float64, len(src)), make([]float64, len(src))
		for yy := 0; yy < h; yy++ {
			for xx := 0; xx < w; xx++ {
				v := 0.0
				for k := -radius; k <= radius; k++ {
					v += kernel[k+radius] * src[yy*w+min(w-1, max(0, xx+k))]
				}
				tmp[yy*w+xx] = v
			}
		}
		for yy := 0; yy < h; yy++ {
			for xx := 0; xx < w; xx++ {
				v := 0.0
				for k := -radius; k <= radius; k++ {
					v += kernel[k+radius] * tmp[min(h-1, max(0, yy+k))*w+xx]
				}
				out[yy*w+xx] = v
			}
		}
		return out
	}
	mul := func(p, q []float64) []float64 {
		out := make([]float64, len(p))
		for i := range p {
			out[i] = p[i] * q[i]
		}
		return out
	}
	mx, my := blur(x), blur(y)
	sxx, syy, sxy := blur(mul(x, x)), blur(mul(y, y)), blur(mul(x, y))
	c1, c2 := math.Pow(.01*255, 2), math.Pow(.03*255, 2)
	total := 0.0
	for i := range x {
		vx, vy, cov := sxx[i]-mx[i]*mx[i], syy[i]-my[i]*my[i], sxy[i]-mx[i]*my[i]
		total += ((2*mx[i]*my[i] + c1) * (2*cov + c2)) / ((mx[i]*mx[i] + my[i]*my[i] + c1) * (vx + vy + c2))
	}
	return total / float64(len(x))
}

// sideBySide puts the upstream reference (left) and Ether (right) next to
// each other at their original size.
func sideBySide(ref, got *image.RGBA) *image.RGBA {
	const gap = 16
	w := ref.Bounds().Dx() + gap + got.Bounds().Dx()
	h := max(ref.Bounds().Dy(), got.Bounds().Dy())
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(out, out.Bounds(), image.NewUniform(color.RGBA{R: 255, G: 255, B: 255, A: 255}), image.Point{}, draw.Src)
	draw.Draw(out, ref.Bounds().Sub(ref.Bounds().Min), ref, ref.Bounds().Min, draw.Src)
	draw.Draw(out, got.Bounds().Sub(got.Bounds().Min).Add(image.Pt(ref.Bounds().Dx()+gap, 0)), got, got.Bounds().Min, draw.Src)
	return out
}

// writeFidelityFixtures writes Ether-owned synthetic art: the Studio sample
// poster with its printed title (original art), a textless variant and a
// transparent title logo. Nothing here comes from a third party.
func writeFidelityFixtures(s *Service, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	sample, err := s.sampleOriginal()
	if err != nil {
		return err
	}
	decoded, _, err := image.Decode(bytes.NewReader(sample))
	if err != nil {
		return err
	}
	original := image.NewRGBA(decoded.Bounds())
	draw.Draw(original, original.Bounds(), decoded, image.Point{}, draw.Src)
	if err := writePNG(filepath.Join(dir, "original.png"), original); err != nil {
		return err
	}
	if err := writePNG(filepath.Join(dir, "textless.png"), fidelityTextlessArt(500, 750)); err != nil {
		return err
	}
	wide := fidelityTextlessArt(1000, 563)
	if err := writePNG(filepath.Join(dir, "landscape_textless.png"), wide); err != nil {
		return err
	}
	if err := fidelityPrintTitle(s, wide, 300, 64); err != nil {
		return err
	}
	if err := writePNG(filepath.Join(dir, "landscape_original.png"), wide); err != nil {
		return err
	}
	logo, err := fidelityLogo(s)
	if err != nil {
		return err
	}
	if err := writePNG(filepath.Join(dir, "logo.png"), logo); err != nil {
		return err
	}
	facts, _ := json.MarshalIndent(postersPlusFidelityFacts, "", "  ")
	return os.WriteFile(filepath.Join(dir, "facts.json"), facts, 0o644)
}

// fidelityTextlessArt draws the same scene at any size: positions are
// fractions of a 500x750 frame, stretched to fit.
func fidelityTextlessArt(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for py := 0; py < h; py++ {
		for px := 0; px < w; px++ {
			x, y := px*500/w, py*750/h
			sky := float64(y) / 750
			sun := math.Exp(-(math.Pow(float64(x-170)/120, 2) + math.Pow(float64(y-210)/120, 2)))
			c := color.RGBA{
				R: uint8(min(255, 38+150*sun+40*(1-sky))),
				G: uint8(min(255, 52+110*sun+30*sky)),
				B: uint8(min(255, 92+40*sun+70*sky)),
				A: 255,
			}
			ridge := 430 + 70*math.Sin(float64(x)/90) + 25*math.Cos(float64(x)/31)
			if float64(y) > ridge {
				c = color.RGBA{R: 26, G: uint8(60 + (x*7+y*3)%11), B: 48, A: 255}
			}
			if float64(y) > 600+30*math.Sin(float64(x)/60) {
				c = color.RGBA{R: 14, G: 28, B: 36, A: 255}
			}
			img.SetRGBA(px, py, c)
		}
	}
	return img
}

// fidelityPrintTitle prints the title into the art, as an original one-sheet
// or a backdrop with its own title treatment carries it.
func fidelityPrintTitle(s *Service, img *image.RGBA, top, size int) error {
	face, err := s.renderFace(float64(size))
	if err != nil {
		return err
	}
	defer face.Close()
	w := img.Bounds().Dx()
	d := font.Drawer{Dst: img, Src: image.NewUniform(color.NRGBA{R: 244, G: 234, B: 218, A: 255}), Face: face}
	for i, line := range []string{"AFTER", "THE TIDE"} {
		d.Dot = fixed.P((w-font.MeasureString(face, line).Ceil())/2, top+i*(size+size/6))
		d.DrawString(line)
	}
	return nil
}

func fidelityLogo(s *Service) (*image.RGBA, error) {
	img := image.NewRGBA(image.Rect(0, 0, 800, 260))
	face, err := s.renderFace(110)
	if err != nil {
		return nil, err
	}
	defer face.Close()
	d := font.Drawer{Dst: img, Src: image.NewUniform(color.NRGBA{R: 246, G: 236, B: 214, A: 255}), Face: face}
	for i, line := range []string{"AFTER", "THE TIDE"} {
		d.Dot = fixed.P((800-font.MeasureString(face, line).Ceil())/2, 112+i*118)
		d.DrawString(line)
	}
	return img, nil
}

func readPNG(path string) (*image.RGBA, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	src, err := png.Decode(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	out := image.NewRGBA(src.Bounds())
	draw.Draw(out, out.Bounds(), src, src.Bounds().Min, draw.Src)
	return out, nil
}

func writePNG(path string, img image.Image) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}
