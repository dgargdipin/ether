package perfharness

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
)

// SweepLoopLimit is the most different argument sets one statement may run
// with in one request. A statement run once per item on a page (per title,
// per release, per collection) passes the scaling comparison whenever the
// fixture gives each item the same number of children at both scales, so
// the loop itself fails the row, whatever the library size.
const SweepLoopLimit = 8

const sweepLoopVerdict = "statement repeated per item"

// sweepLoopAllowed names statements, by the fingerprint the report prints,
// that may run with more than SweepLoopLimit argument sets in one request.
// Every entry says why the loop is bounded.
var sweepLoopAllowed = map[string]string{}

// sweepItemLoops describes the statements of one request that ran with more
// than SweepLoopLimit different argument sets, most executions first.
func sweepItemLoops(work SweepWork) string {
	type loop struct {
		id    string
		entry SweepStatementWork
	}
	var loops []loop
	for sql, entry := range work.Statements {
		if entry.Arguments <= SweepLoopLimit {
			continue
		}
		sum := sha256.Sum256([]byte(sql))
		id := fmt.Sprintf("%x", sum[:12])
		if _, ok := sweepLoopAllowed[id]; ok {
			continue
		}
		loops = append(loops, loop{id, entry})
	}
	if len(loops) == 0 {
		return ""
	}
	slices.SortFunc(loops, func(a, b loop) int {
		return cmp.Or(cmp.Compare(b.entry.Count, a.entry.Count), cmp.Compare(a.id, b.id))
	})
	parts := make([]string, 0, 3)
	for _, l := range loops[:min(len(loops), 3)] {
		site := "an unknown site"
		if l.entry.Site != "" {
			frames := strings.Split(l.entry.Site, " < ")
			site = strings.Join(frames[:min(len(frames), 4)], " < ")
		}
		parts = append(parts, fmt.Sprintf("SQL %s ran %d times with %d different arguments at %s", l.id, l.entry.Count, l.entry.Arguments, site))
	}
	if len(loops) > 3 {
		parts = append(parts, fmt.Sprintf("+%d more", len(loops)-3))
	}
	return strings.Join(parts, "; ")
}
