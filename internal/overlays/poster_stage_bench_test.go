package overlays

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/draw"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func BenchmarkPosterStages(b *testing.B) {
	for _, source := range []struct {
		name  string
		width int
	}{{"Large", 0}, {"Working", 780}, {"Stock", 500}} {
		for _, ranked := range []bool{false, true} {
			name := "Studio"
			if ranked {
				name = "Swell"
			}
			b.Run(source.name+"/"+name, func(b *testing.B) {
				fixtures := burstSources(b, source.width)
				paths := make([]string, len(fixtures))
				dir := b.TempDir()
				for i, data := range fixtures {
					paths[i] = filepath.Join(dir, fmt.Sprintf("%d.jpg", i))
					if err := os.WriteFile(paths[i], data, 0600); err != nil {
						b.Fatal(err)
					}
				}
				s := New(nil, Options{MemoryCacheBytes: -1})
				style, elements := burstDesign()
				ctx := context.Background()
				var total [posterBurstCount][5]time.Duration
				var failures [posterBurstCount]error
				b.ResetTimer()
				for range b.N {
					var group sync.WaitGroup
					for worker := range 2 {
						group.Go(func() {
							for i := worker; i < posterBurstCount; i += 2 {
								measurePosterStages(ctx, s, style, elements, paths[i], i%10+1, ranked, &total[i], &failures[i])
							}
						})
					}
					group.Wait()
				}
				b.StopTimer()
				for i, err := range failures {
					if err != nil {
						b.Fatalf("poster %d: %v", i, err)
					}
				}
				for i, name := range []string{"read", "decode", "scale", "compose", "encode"} {
					var sum time.Duration
					for _, item := range total {
						sum += item[i]
					}
					b.ReportMetric(float64(sum)/float64(time.Millisecond)/float64(b.N*posterBurstCount), name+"-ms/poster")
				}
			})
		}
	}
}

func measurePosterStages(ctx context.Context, s *Service, style Settings, elements PosterElements, path string, rank int, ranked bool, total *[5]time.Duration, failure *error) {
	start := time.Now()
	data, err := os.ReadFile(path)
	read := time.Now()
	if err != nil {
		*failure = err
		return
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		*failure = err
		return
	}
	src, err := s.generated.decodeSource(ctx, data)
	decoded := time.Now()
	if err != nil {
		*failure = err
		return
	}
	dst := image.NewRGBA(image.Rect(0, 0, 480, 480*cfg.Height/cfg.Width))
	if ranked {
		scaleRankedCover(dst, src)
	} else {
		scalePoster(dst, dst.Bounds(), src, src.Bounds(), draw.Src)
	}
	scaled := time.Now()
	if ranked {
		paintRankedSwell(dst, rank)
	} else if err := s.paintStudio(ctx, dst, elements, nil, nil, style); err != nil {
		*failure = err
		return
	}
	composed := time.Now()
	_, *failure = encodePosterJPEG(dst)
	total[0] += read.Sub(start)
	total[1] += decoded.Sub(read)
	total[2] += scaled.Sub(decoded)
	total[3] += composed.Sub(scaled)
	total[4] += time.Since(composed)
}
