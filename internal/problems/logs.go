package problems

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/logredact"
)

type snapshotJob struct {
	problemID string
	seq       int64
	at        time.Time
	correlate []string
}

// queueSnapshot schedules saving the log lines around an occurrence. Lines
// up to logsAfter later are included, so the job waits that long. A full
// queue drops the job: evidence is best effort and never blocks detection.
func (s *Service) queueSnapshot(job snapshotJob) {
	if s.opts.Logs == nil {
		return
	}
	select {
	case s.snapshots <- job:
	default:
	}
}

func (s *Service) snapshotLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-s.snapshots:
			if wait := job.at.Add(logsAfter).Sub(s.now()); wait > 0 {
				t := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					t.Stop()
					return
				case <-t.C:
				}
			}
			if err := s.snapshot(ctx, job); err != nil && ctx.Err() == nil {
				s.log.Debug("problems: log snapshot failed", "err", err)
			}
		}
	}
}

// snapshot saves the matching log lines under the occurrence's timeline
// step, within the per-step and per-problem caps.
func (s *Service) snapshot(ctx context.Context, job snapshotJob) error {
	var used int
	if err := s.db.QueryRowContext(ctx, `SELECT log_lines FROM problems WHERE id=?`, job.problemID).Scan(&used); err != nil {
		return err
	}
	room := min(MaxLogLinesPerStep, MaxLogLines-used)
	if room <= 0 {
		return nil
	}
	lines := s.correlated(job.at, job.correlate, room)
	if len(lines) == 0 {
		return nil
	}
	raw, err := json.Marshal(lines)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE problem_timeline SET logs=? WHERE problem_id=? AND seq=?`, string(raw), job.problemID, job.seq); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE problems SET log_lines=log_lines+? WHERE id=?`, len(lines), job.problemID)
	return err
}

// correlated picks lines that mention one of the occurrence's values. With
// no match it falls back to the warnings and errors around it.
func (s *Service) correlated(at time.Time, values []string, limit int) []LogLine {
	tokens := make([]string, 0, len(values))
	for _, v := range values {
		if v = strings.TrimSpace(v); len(v) >= 3 && v != "unknown" {
			tokens = append(tokens, strings.ToLower(v))
		}
	}
	from, to := at.Add(-logsBefore), at.Add(logsAfter)
	var lines []LogLine
	if len(tokens) > 0 {
		lines = s.opts.Logs(from, to, limit, func(l LogLine) bool { return mentions(l, tokens) })
	}
	if len(lines) == 0 {
		lines = s.opts.Logs(from, to, min(limit, 10), func(l LogLine) bool {
			lv := strings.ToUpper(l.Level)
			return lv == "WARN" || lv == "ERROR"
		})
	}
	for i := range lines {
		lines[i] = scrubLine(lines[i])
	}
	return lines
}

func mentions(l LogLine, tokens []string) bool {
	msg := strings.ToLower(l.Msg)
	for _, t := range tokens {
		if strings.Contains(msg, t) {
			return true
		}
	}
	for _, v := range l.Attrs {
		lv := strings.ToLower(v)
		for _, t := range tokens {
			if lv == t || (len(t) >= 6 && strings.Contains(lv, t)) {
				return true
			}
		}
	}
	return false
}

var (
	reURL  = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s"'<>]+`)
	reIPv4 = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?\b`)
	reIPv6 = regexp.MustCompile(`(?i)\b(?:[0-9a-f]{1,4}:){3,7}[0-9a-f]{1,4}\b`)
	// Long opaque values (keys, hashes, tokens) that no name marked.
	reOpaque = regexp.MustCompile(`\b[A-Za-z0-9_-]{32,}\b`)
)

// Scrub removes credentials, then links, network addresses and long opaque
// values: what leaves Ether in a support bundle or an AI prompt.
func Scrub(s string) string {
	s = logredact.String(s)
	s = reURL.ReplaceAllString(s, "[link]")
	s = reIPv4.ReplaceAllString(s, "[address]")
	s = reIPv6.ReplaceAllString(s, "[address]")
	return reOpaque.ReplaceAllString(s, "[id]")
}

// sensitiveAttr names attributes dropped from saved lines entirely.
func sensitiveAttr(k string) bool {
	k = strings.ToLower(k)
	if logredact.Sensitive(k) {
		return true
	}
	for _, part := range []string{"url", "host", "ip", "addr", "remote", "endpoint", "token", "key", "secret", "password", "cookie"} {
		if k == part || strings.HasSuffix(k, "."+part) || strings.HasSuffix(k, "_"+part) || strings.HasPrefix(k, part+"_") {
			return true
		}
	}
	return false
}

// scrubLine removes credentials before a line is stored. Links and
// addresses stay so the owner can diagnose; exportLine removes them too.
func scrubLine(l LogLine) LogLine {
	out := LogLine{At: l.At.UTC(), Level: l.Level, Msg: clip(logredact.String(l.Msg), 500), Attrs: map[string]string{}}
	for k, v := range l.Attrs {
		if logredact.Sensitive(k) {
			out.Attrs[k] = logredact.Mask
			continue
		}
		out.Attrs[k] = clip(logredact.String(v), 300)
	}
	return out
}

// exportLine prepares a stored line to leave Ether (support bundle, AI).
func exportLine(l LogLine) LogLine {
	out := LogLine{At: l.At, Level: l.Level, Msg: Scrub(l.Msg), Attrs: map[string]string{}}
	for k, v := range l.Attrs {
		if sensitiveAttr(k) {
			continue
		}
		out.Attrs[k] = Scrub(v)
	}
	return out
}

func scrubDetail(d map[string]string) map[string]string {
	if len(d) == 0 {
		return nil
	}
	out := make(map[string]string, len(d))
	for k, v := range d {
		if logredact.Sensitive(k) {
			continue
		}
		out[k] = clip(logredact.String(v), 300)
	}
	return out
}

func exportDetail(d map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range d {
		if !sensitiveAttr(k) {
			out[k] = Scrub(v)
		}
	}
	return out
}
