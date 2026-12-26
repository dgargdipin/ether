package stream

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

func TestEncoderWarmArticlePromotesAndKeepsLiveHedge(t *testing.T) {
	for _, completes := range []bool{true, false} {
		t.Run(fmt.Sprintf("completes=%t", completes), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const playID = "encoder"
				rel := new(release)
				pf := &postedFile{file: new(nzb.File), slots: []slot{{known: true}}}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				lower := &flight{encoderWarm: true, waiters: 1, decoded: make(chan struct{})}
				key := flightKey{segKey{rel.digest, pf.cacheSlot(0)}, core.PriorityReadahead}
				e := &Engine{
					ctx: ctx, hot: newHotBuffer(0), hedgeDelay: liveHedgeDelay,
					flights: map[flightKey]*flight{key: lower},
				}
				ctx = core.WithPlaybackRead(ctx, core.PlaybackRead{PlayID: playID})
				type result struct {
					seg         *segData
					handled     bool
					independent bool
					err         error
				}
				done := make(chan result, 1)
				go func() {
					var independent, waited bool
					seg, handled, err := e.hedgeSpeculative(ctx, rel, pf, 0, fetchOpts{}, &independent, &waited)
					done <- result{seg, handled, independent, err}
				}()
				synctest.Wait()
				if promoted := lower.warmDemand.Load(); promoted == nil || promoted.read.PlayID != playID {
					t.Error("live join did not promote the warm fetch")
				}
				if completes {
					e.mu.Lock()
					e.publishLocked(lower, &segData{data: []byte("opening")}, nil)
					e.mu.Unlock()
				}
				got := <-done
				if got.err != nil {
					t.Fatal(got.err)
				}
				if completes {
					if !got.handled || got.seg == nil || string(got.seg.data) != "opening" || got.independent {
						t.Fatalf("warm result %+v", got)
					}
				} else if got.handled || !got.independent {
					t.Fatalf("stalled warm did not request an independent live BODY: %+v", got)
				}
				if lower.warmDemand.Load() != nil {
					t.Fatal("completed join retained the viewer's promotion")
				}
			})
		})
	}
}
