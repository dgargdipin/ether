package perfharness

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/partids"
)

// HoldPercentiles is one writer's write-gate holds during a phase.
type HoldPercentiles struct {
	Holder string        `json:"holder"`
	Holds  int           `json:"holds"`
	P50    time.Duration `json:"p50"`
	P95    time.Duration `json:"p95"`
	Max    time.Duration `json:"max"`
}

func holdPercentiles(samples map[string][]time.Duration) []HoldPercentiles {
	out := make([]HoldPercentiles, 0, len(samples))
	for holder, d := range samples {
		if len(d) == 0 {
			continue
		}
		out = append(out, percentiles(holder, d))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Holds > out[j].Holds })
	return out
}

func percentiles(name string, d []time.Duration) HoldPercentiles {
	d = slices.Clone(d)
	slices.Sort(d)
	at := func(q float64) time.Duration { return d[min(len(d)-1, int(q*float64(len(d))))] }
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	return HoldPercentiles{Holder: name, Holds: len(d), P50: at(0.50), P95: at(0.95), Max: d[len(d)-1]}
}

// ForegroundProbe is the foreground write a viewer's Play makes while the
// phase runs: the resolver publishing a search answer's Plex Parts
// (partids.Publish, a new release each time), every 250 ms.
type ForegroundProbe struct {
	Writes HoldPercentiles `json:"writes"`
	// Over1s counts writes that took longer than the resolver's former
	// one-second deadline; Failed counts writes that returned an error.
	Over1s int    `json:"over1s"`
	Failed int    `json:"failed"`
	Error  string `json:"error,omitempty"`
}

// probeForeground runs the probe until stop is closed.
func probeForeground(ctx context.Context, db *sql.DB, phase string) (stop func() ForegroundProbe) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	var lat []time.Duration
	var p ForegroundProbe
	wg.Go(func() {
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		key := core.MovieKey(900_000_001)
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
			}
			wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			start := time.Now()
			err := partids.Publish(wctx, db, key, []string{fmt.Sprintf("probe:%s:%d:%d", phase, start.UnixNano(), i)})
			d := time.Since(start)
			cancel()
			lat = append(lat, d)
			if d > time.Second {
				p.Over1s++
			}
			if err != nil {
				p.Failed++
				p.Error = err.Error()
			}
		}
	})
	return func() ForegroundProbe {
		close(done)
		wg.Wait()
		if len(lat) > 0 {
			p.Writes = percentiles("partids.Publish", lat)
		}
		return p
	}
}

func writeSyncBenchHolds(w io.Writer, phases []SyncBenchPhase) {
	fmt.Fprintln(w)
	fmt.Fprintln(w, "| phase | writer | holds / writes | p50 | p95 | max |")
	fmt.Fprintln(w, "|---|---|---:|---:|---:|---:|")
	ms := func(d time.Duration) string { return fmt.Sprintf("%.1f ms", float64(d.Microseconds())/1000) }
	for _, p := range phases {
		fmt.Fprintf(w, "| %s | wall %s, DB time %s, statement prepare %s | | | | |\n", p.Name, p.Wall.Round(time.Millisecond), p.DBTime.Round(time.Millisecond), p.Prepare.Round(time.Millisecond))
		for _, h := range p.Holds {
			fmt.Fprintf(w, "| %s | hold: %s | %d | %s | %s | %s |\n", p.Name, h.Holder, h.Holds, ms(h.P50), ms(h.P95), ms(h.Max))
		}
		if p.Foreground != nil && p.Foreground.Writes.Holds > 0 {
			f := p.Foreground
			fmt.Fprintf(w, "| %s | foreground Parts publish (>1 s: %d, failed: %d) | %d | %s | %s | %s |\n", p.Name, f.Over1s, f.Failed, f.Writes.Holds, ms(f.Writes.P50), ms(f.Writes.P95), ms(f.Writes.Max))
		}
	}
}
