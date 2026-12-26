package overlays

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

const posterBurstCount = 50

// BenchmarkPosterBurst measures the renderer and its cache without a network
// dependency. Each burst mixes distinct 1000×1500 and 2000×3000 JPEGs.
// For comparable process peak RSS on macOS and Linux, run individual
// subbenchmarks in fresh processes. Peak RSS includes fixture generation.
func BenchmarkPosterBurst(b *testing.B) {
	style, elements := burstDesign()
	fixtures := make(map[int][posterBurstCount][]byte)
	// Plex fixtures request 240×360, 300×450 and 480×720. TV's larger 2×
	// rendition is also represented, using the same bucket the handler uses.
	for _, client := range []struct {
		name   string
		width  int
		source int
	}{{"Web240", 240, 0}, {"Photo300", 300, 0}, {"Web480", 480, 0}, {"TV780", 780, 0}, {"Web480Stock", 480, 500}, {"Web480Working", 480, 780}, {"Web480Release", 480, 500}} {
		for _, kind := range []string{"Studio", "Ranked"} {
			if client.name == "Web480Release" && kind != "Studio" {
				continue
			}
			style, elements := style, elements
			if client.name == "Web480Release" {
				style.Canvas = nil
				style.StatusFrame = &StatusFrame{Enabled: true, Thickness: 8, Radius: 22, Shadow: true, Banner: "top"}
				elements.Frame = &frameMark{Label: "Newly added", Fallback: "Newly added", Color: "#116C57"}
			}
			for _, state := range []string{"Cold", "Warm", "DiskWarm"} {
				b.Run(client.name+"/"+kind+"/"+state, func(b *testing.B) {
					sources, ok := fixtures[client.source]
					if !ok {
						sources = burstSources(b, client.source)
						fixtures[client.source] = sources
					}
					render := func(s *Service, title int) error {
						ctx := kitimages.WithPortraitCanvasWidth(context.Background(), client.width)
						if kind == "Ranked" {
							_, _, err := s.RankedPoster(ctx, sources[title], title%10+1, client.width)
							return err
						}
						_, _, err := s.compositeStudioSized(ctx, sources[title], elements, nil, nil, style, kitimages.PosterWidthBucket(client.width))
						return err
					}
					opts := Options{}
					if state == "DiskWarm" {
						opts.CacheDir, opts.MemoryCacheBytes = b.TempDir(), -1
					}
					s := New(nil, opts)
					if state != "Cold" {
						runPosterBurst(b, s, render)
					}
					if state == "DiskWarm" {
						s = New(nil, opts)
					}

					latencies := make([]time.Duration, 0, b.N*posterBurstCount)
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						if state == "Cold" {
							b.StopTimer()
							s.ClearCache()
							b.StartTimer()
						}
						times := runPosterBurst(b, s, render)
						latencies = append(latencies, times[:]...)
					}
					b.StopTimer()
					if state == "DiskWarm" {
						stats := s.CacheStats()
						if stats.Renders != 0 || stats.MemoryHits != 0 || stats.DiskHits != uint64(b.N*posterBurstCount) {
							b.Fatalf("expected only disk hits: %+v", stats)
						}
					}
					slices.Sort(latencies)
					b.ReportMetric(float64(latencies[(len(latencies)-1)*50/100].Microseconds())/1000, "p50-ms/poster")
					b.ReportMetric(float64(latencies[(len(latencies)-1)*95/100].Microseconds())/1000, "p95-ms/poster")
					b.ReportMetric(float64(b.Elapsed().Microseconds())/float64(b.N)/1000, "ms/burst")
					if rss := posterBurstPeakRSS(); rss > 0 {
						b.ReportMetric(float64(rss)/(1<<20), "peak-RSS-MiB")
					}
				})
			}
		}
	}
}

func burstSources(b *testing.B, width int) [posterBurstCount][]byte {
	var sources [posterBurstCount][]byte
	smallWidth, largeWidth := width, width
	if width == 0 {
		smallWidth, largeWidth = 1000, 2000
	}
	small := image.NewRGBA(image.Rect(0, 0, smallWidth, smallWidth*3/2))
	large := small
	if largeWidth != smallWidth {
		large = image.NewRGBA(image.Rect(0, 0, largeWidth, largeWidth*3/2))
	}
	for i := range sources {
		img := small
		if i%2 == 1 {
			img = large
		}
		sources[i] = burstArtwork(b, img, i)
	}
	runtime.GC()
	return sources
}

func burstDesign() (Settings, PosterElements) {
	age := true
	style := Settings{
		Enabled: true, Status: true, Ratings: true, Quality: true, AgeRating: &age,
		RatingLayout: RatingLayoutFrostedBar, QualityStyle: QualityStyleQualityAge,
		RibbonShape: RibbonShapeSash, RibbonFinish: RibbonFinishFrosted,
		Canvas: &CanvasDesign{Elements: []CanvasElement{
			{ID: "release-frame", Kind: "shape", Shape: "frame", Color: "#efba59", StrokeWidth: 5, Width: .96, Height: .96},
		}},
	}
	elements := PosterElements{
		StatusLabels: []string{"NEW RELEASE"}, QualityTokens: []string{"4K", "HDR", "ATMOS"},
		RatingLabels: []string{"IMDb 8.6", "RT 94%"}, NumericScore: 8.6, ContentRating: "PG-13",
	}
	return normalizeSettings(style), elements
}

func runPosterBurst(b *testing.B, s *Service, render func(*Service, int) error) [posterBurstCount]time.Duration {
	b.Helper()
	var elapsed [posterBurstCount]time.Duration
	var failures [posterBurstCount]error
	var workers sync.WaitGroup
	ready := make(chan struct{})
	var start time.Time
	for i := range posterBurstCount {
		workers.Go(func() {
			<-ready
			failures[i] = render(s, i)
			elapsed[i] = time.Since(start)
		})
	}
	start = time.Now()
	close(ready)
	workers.Wait()
	for i, err := range failures {
		if err != nil {
			b.Fatalf("poster %d: %v", i, err)
		}
	}
	return elapsed
}

func burstArtwork(b *testing.B, img *image.RGBA, title int) []byte {
	b.Helper()
	w, h := img.Rect.Dx(), img.Rect.Dy()
	for y := range h {
		row := img.Pix[y*img.Stride:]
		for x := range w {
			// Blend gradients, independently coloured shapes, and grain
			// so the encoders see detail across frequency bands.
			grain := ((x*371 + y*113 + title*67) ^ (x*y + title*17)) & 31
			i := x * 4
			row[i] = byte(x*161/w + y*49/h + grain + title*7)
			row[i+1] = byte((x/70+y/95+title)%4*41 + y*54/h + grain)
			row[i+2] = byte((x/121^y/91)%4*37 + x*67/w + grain + title*3)
			row[i+3] = 255
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 87}); err != nil {
		b.Fatal(fmt.Errorf("fixture %d: %w", title, err))
	}
	return out.Bytes()
}
