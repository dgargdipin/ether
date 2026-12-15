package problems

import (
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/logredact"
)

// Server errors come from the in-memory log the Logs page already keeps
// (Options.Logs). Nothing is added to the logger, so a log call costs what
// it did before; scanServerErrors reads the new error records. One
// error is noise: a problem opens only once the same message, from the
// same part of Ether, repeats ServerErrorRepeats times in
// ServerErrorWindow.
const (
	ServerErrorRepeats = 3
	ServerErrorWindow  = 15 * time.Minute
	// maxErrorScan bounds the records read per scan (the newest win).
	maxErrorScan = 500
)

// playAttrs mark a record about one Play; the playback detectors cover
// those.
var playAttrs = []string{"session", "sessionId", "session_id", "playId", "play_id"}

// serverErrorLine reports whether a log record counts towards a server
// error problem.
func serverErrorLine(l LogLine) bool {
	if !strings.EqualFold(l.Level, "ERROR") || strings.TrimSpace(l.Msg) == "" {
		return false
	}
	if strings.EqualFold(l.Attrs["component"], "problems") {
		return false
	}
	for _, k := range playAttrs {
		if l.Attrs[k] != "" {
			return false
		}
	}
	// A viewer disconnecting while Ether writes a response needs no fix.
	if l.Msg == "encode response" {
		detail := serverErrorDetail(l)
		if strings.HasSuffix(detail, "broken pipe") || strings.HasSuffix(detail, "connection reset by peer") ||
			strings.HasSuffix(detail, context.Canceled.Error()) {
			return false
		}
	}
	return true
}

// scanServerErrors reads a bounded window and reports each group with a
// fresh repeat. The preceding lines establish the threshold across scans.
func (s *Service) scanServerErrors(ctx context.Context, since time.Time) time.Time {
	if s.opts.Logs == nil {
		return since
	}
	now := s.now()
	lines := s.opts.Logs(now.Add(-ServerErrorWindow), now, maxErrorScan, serverErrorLine)
	slices.SortStableFunc(lines, func(a, b LogLine) int { return a.At.Compare(b.At) })

	type group struct {
		area  string
		lines []LogLine
	}
	groups := map[string]*group{}
	var order []string
	newest := since
	for _, l := range lines {
		if l.At.After(newest) {
			newest = l.At
		}
		area := strings.ToLower(cmp.Or(l.Attrs["component"], l.Attrs["frontend"], l.Attrs["surface"], l.Category, "server"))
		id := serverErrorID(area, l.Msg, serverErrorDetail(l))
		g := groups[id]
		if g == nil {
			g = &group{area: area}
			groups[id] = g
			order = append(order, id)
		}
		g.lines = append(g.lines, l)
	}
	for _, id := range order {
		if ctx.Err() != nil {
			return since
		}
		g := groups[id]
		if len(g.lines) < ServerErrorRepeats {
			continue
		}
		fresh := len(g.lines)
		for i, l := range g.lines {
			if l.At.After(since) {
				fresh = i
				break
			}
		}
		if fresh == len(g.lines) {
			continue
		}
		s.reportServerError(ctx, id, g.area, g.lines[max(0, len(g.lines)-MaxLogLinesPerStep):], len(g.lines), len(g.lines)-fresh)
	}
	return newest
}

func serverErrorDetail(l LogLine) string {
	return cmp.Or(l.Attrs["err"], l.Attrs["error"])
}

func serverErrorID(area, message, detail string) string {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%q %q %q", area, message, detail)
	return fmt.Sprintf("log:%016x", h.Sum64())
}

func (s *Service) reportServerError(ctx context.Context, id, area string, lines []LogLine, count, tally int) {
	last := lines[len(lines)-1]
	msg := clip(logredact.String(last.Msg), 300)
	detail := map[string]string{"message": msg, "error": cmp.Or(serverErrorDetail(last), msg)}
	s.Report(ctx, Occurrence{
		Type: TypeServerError, Subject: Subject{Kind: "log", ID: id, Name: componentName(area)}, At: last.At,
		Text: "Ether logged this error again", Detail: detail, Facts: map[string]string{"message": msg},
		Count: count, Tally: tally, logLines: lines,
	})
}
