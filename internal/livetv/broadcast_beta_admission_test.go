package livetv

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// betaRendition is the rendition v0.4.2-beta.9 made for a viewer. Viewers shared
// an encoder only when it was exactly the same.
func betaRendition(hardware bool, caps core.ClientCaps) (height, kbps int) {
	full := 720
	if hardware {
		full = 1080
	}
	height = full
	if caps.MaxHeight > 0 && caps.MaxHeight < full {
		height = 480
		if full == 1080 && caps.MaxHeight >= 720 {
			height = 720
		}
	}
	kbps = map[int]int{1080: 6000, 720: 3000, 480: 1500}[height]
	if caps.MaxBitrateKbps > 0 && caps.MaxBitrateKbps < kbps {
		kbps = caps.MaxBitrateKbps
		if height == 1080 {
			height = 720
		} else {
			height = 480
		}
	}
	return height, kbps
}

// Any set of viewers beta 9 served together, in any order and at any encoder
// limit, is served now, on every kind of host.
func TestEveryViewerBeta9ServedIsServed(t *testing.T) {
	var viewers []core.ClientCaps
	for _, v := range [][2]int{{0, 0}, {0, 6000}, {0, 4000}, {0, 3000}, {0, 2500}, {0, 1500}, {720, 0}, {720, 3000}, {480, 0}} {
		viewers = append(viewers, core.ClientCaps{HLSContainers: fmp4Caps.HLSContainers, MaxHeight: v[0], MaxBitrateKbps: v[1]})
	}
	for _, host := range []struct {
		name    string
		picture libraryPicture
		limits  []int
	}{
		{"software", libraryPicture{height: 720, kbps: 3000}, []int{1, 2}},
		{"hardware", libraryPicture{hardware: true, height: 1080, kbps: 6000}, []int{1, 2}},
		{"better software", libraryPicture{height: 1080, kbps: 8000, upgraded: true}, []int{4}},
		{"better 720p", libraryPicture{height: 720, kbps: 5000, upgraded: true}, []int{1, 2, 3}},
		{"better hardware", libraryPicture{hardware: true, height: 1080, kbps: 8000, upgraded: true}, []int{1, 2}},
	} {
		t.Run(host.name, func(t *testing.T) {
			worse, lowered, sets := map[string]int{}, 0, 0
			for _, limit := range host.limits {
				for _, a := range viewers {
					for _, b := range viewers {
						for _, c := range viewers {
							order := []core.ClientCaps{a, b, c}
							beta := map[[2]int]bool{}
							for _, v := range order {
								h, k := betaRendition(host.picture.hardware, v)
								beta[[2]int{h, k}] = true
							}
							if len(beta) > limit {
								continue
							}
							sets++
							synctest.Test(t, func(t *testing.T) {
								ctx, cancel := context.WithCancel(t.Context())
								h := newStepOutput(&stagedChannel{c: Channel{ID: "c"}, b: &broadcast{ctx: ctx, cancel: cancel, segment: 2 * time.Second, renditions: map[string]*broadcastRendition{}}}, limit)
								defer h.stop()
								h.b.picture, h.b.ladder = host.picture, host.picture.ladder()
								for _, v := range order {
									step := h.b.ladder.step(v)
									before := h.running()
									lease, err := h.reg.acquire(t.Context(), broadcastKey{channelID: h.c.ID}, fmt.Sprintf("%d-%d", step.height, step.kbps), core.Decision{VideoCodec: "h264", MaxHeight: step.height, BitrateKbps: step.kbps}, nil, v)
									if err == nil {
										err = lease.awaitLimit(t.Context())
									}
									if err != nil {
										worse[fmt.Sprintf("limit %d: %dp/%d after %s", limit, v.MaxHeight, v.MaxBitrateKbps, before)]++
										return
									}
									if lease.limit > 0 && lease.limit < lease.attached.own.kbps || before != "" && h.running() != before && len(h.runner.encoders) == limit {
										lowered++
									}
									defer lease.close()
								}
							})
						}
					}
				}
			}
			t.Logf("%d sets, %d joins lowered or started an encoder", sets, lowered)
			for what, n := range worse {
				t.Errorf("refused %s (%d sets)", what, n)
			}
		})
	}
}
