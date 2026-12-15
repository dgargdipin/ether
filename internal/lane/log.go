package lane

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"time"
)

// Run logs the shadow comparison until ctx ends: one Debug line per
// distinct difference or unmarked Play at most hourly, and an hourly
// summary with the coverage matrix (Info when the hour had a difference
// or an unmarked Play, Debug otherwise), and a last summary on the way
// out. Only one Run logs at a time; a second returns at once.
func Run(ctx context.Context, log *slog.Logger) {
	if log == nil || !shadow.running.CompareAndSwap(false, true) {
		return
	}
	defer shadow.running.Store(false)
	t := time.NewTicker(logEvery)
	defer t.Stop()
	shadow.run(ctx, log, t.C)
}

func (rc *recorder) run(ctx context.Context, log *slog.Logger, tick <-chan time.Time) {
	var last hour
	for {
		select {
		case ev := <-rc.events:
			logEvent(ctx, log, ev)
		case <-tick:
			last = rc.summarize(ctx, log, last)
		case <-ctx.Done():
			drainCtx := context.WithoutCancel(ctx)
			for {
				select {
				case ev := <-rc.events:
					logEvent(drainCtx, log, ev)
				default:
					rc.summarize(drainCtx, log, last)
					return
				}
			}
		}
	}
}

func logEvent(ctx context.Context, log *slog.Logger, ev event) {
	if !log.Enabled(ctx, slog.LevelDebug) {
		return
	}
	r := ev.read
	attrs := []any{"site", ev.site.String(), "lane", laneLabel(r), "action", ev.action.String(),
		"class", ev.class.String(), "purpose", r.Purpose.String(), "marks", marksLabel(r)}
	msg := "lane shadow: unmarked"
	if !ev.unmarked {
		msg = "lane shadow: differs"
		attrs = append(attrs, "check", siteChecks[ev.site], "today", ev.today.String(), "table", ev.table.String())
	}
	attrs = append(attrs, "repeats", ev.held, "caller", callers(ev.pc[:ev.frames]))
	log.DebugContext(ctx, msg, attrs...)
}

func laneLabel(r Read) string {
	if r.Lane == Play && !r.Marked {
		return "play(unmarked)"
	}
	return r.Lane.String()
}

func marksLabel(r Read) string {
	var names []string
	for i, name := range markNames {
		if r.Marks&(1<<i) != 0 {
			names = append(names, name)
		}
	}
	for i, on := range [...]bool{r.Asked, r.Live, r.Granted, r.CachedOnly} {
		if on {
			names = append(names, [...]string{"asked", "live", "granted", "cached-only"}[i])
		}
	}
	return strings.Join(names, ",")
}

// callers names the functions that reached the site, outermost last.
// Function names only: no arguments, files or values.
func callers(pc []uintptr) string {
	frames := runtime.CallersFrames(pc)
	var names []string
	for {
		f, more := frames.Next()
		if f.Function != "" {
			names = append(names, strings.TrimPrefix(f.Function, "github.com/braedonsaunders/ether/internal/"))
		}
		if !more {
			break
		}
	}
	return strings.Join(names, " < ")
}

// hour is the counters' sums at the last summary, for the hour's deltas.
type hour struct{ compared, differ, unmarked uint64 }

// summarize logs the hour and the coverage since start: for each site that
// ran, each lane seen as compared/differing.
func (rc *recorder) summarize(ctx context.Context, log *slog.Logger, last hour) hour {
	var cur hour
	var coverage []string
	for s := range numSites {
		var lanes []string
		for l := range numLanes {
			same, diff := rc.same[s][l].Load(), rc.differ[s][l].Load()
			cur.compared += same + diff
			cur.differ += diff
			if same+diff > 0 {
				lanes = append(lanes, fmt.Sprintf("%s=%d", Lane(l), same+diff))
				if diff > 0 {
					lanes[len(lanes)-1] += fmt.Sprintf("/%d", diff)
				}
			}
		}
		cur.unmarked += rc.unmarked[s].Load()
		if lanes != nil {
			coverage = append(coverage, Site(s).String()+": "+strings.Join(lanes, " "))
		}
	}
	level := slog.LevelDebug
	if cur.differ > last.differ || cur.unmarked > last.unmarked {
		level = slog.LevelInfo
	}
	log.Log(ctx, level, "lane shadow: summary", "compared", cur.compared-last.compared, "differ", cur.differ-last.differ,
		"unmarked", cur.unmarked-last.unmarked, "dropped", rc.dropped.Load(), "overflow", rc.overflow.Load(),
		"coverage", strings.Join(coverage, "; "))
	return cur
}
