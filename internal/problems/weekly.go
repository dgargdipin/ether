package problems

import (
	"context"
	"fmt"
	"html"
	"strings"
	"time"
)

// SlowStart is how long a Play may take to show a picture before it counts
// as a slow start; two in SlowStartWindow on one device open a problem.
// GaveUpAfter is how long a viewer must have waited for a picture before
// leaving for the Play to count as a slow start rather than a change of
// mind; one such Play is enough.
const (
	SlowStart       = 15 * time.Second
	SlowStartWindow = time.Hour
	GaveUpAfter     = 20 * time.Second
)

// ObserveStart reports how long a Play took to show its first picture:
// took is measured from requested, the viewer's Play, to pictured. Starts
// well over target on one device become a problem.
func (s *Service) ObserveStart(ctx context.Context, device Ref, viewer *Ref, title *TitleRef, took time.Duration, requested, pictured, at time.Time) {
	if s == nil || took < SlowStart || device.ID == "" {
		return
	}
	if !s.newSlowStart(device.ID, title, requested, pictured) {
		return
	}
	if device.Name == "" {
		device.Name = "A device"
	}
	secs := fmt.Sprintf("%d", int(took.Seconds()+0.5))
	s.Report(ctx, Occurrence{Type: TypePlaybackSlowStart, Subject: Subject{Kind: "device", ID: device.ID, Name: device.Name}, At: at,
		Device: &device, Viewer: viewer, Title: title, Play: true, threshold: 2, window: SlowStartWindow,
		Text:   fmt.Sprintf("%s took %s seconds to start %s", device.Name, secs, titleName(title)),
		Detail: map[string]string{"startSeconds": secs}, Facts: map[string]string{"seconds": secs}})
}

// slowStartPlay is the start of one Play already reported as slow.
type slowStartPlay struct{ requested, pictured time.Time }

// newSlowStart reports whether this start is a Play not yet counted. One
// Play can end several playback sessions at once (a decision and its
// stream, or every session a "stopped" report closes), each carrying the
// same start; one press of Play is one occurrence. Starts on the same device
// and title whose Play-to-picture spans overlap are the same Play.
func (s *Service) newSlowStart(device string, title *TitleRef, requested, pictured time.Time) bool {
	if requested.IsZero() || pictured.IsZero() {
		return true
	}
	k := device + "\x00"
	if title != nil {
		k += title.Key
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.slowStarts == nil {
		s.slowStarts = map[string][]slowStartPlay{}
	}
	// Slow starts are rare; forget Plays that can no longer repeat.
	for key, plays := range s.slowStarts {
		kept := plays[:0]
		for _, p := range plays {
			if pictured.Sub(p.pictured) <= SlowStartWindow {
				kept = append(kept, p)
			}
		}
		if len(kept) == 0 {
			delete(s.slowStarts, key)
		} else {
			s.slowStarts[key] = kept
		}
	}
	for _, p := range s.slowStarts[k] {
		if !requested.After(p.pictured) && !p.requested.After(pictured) {
			return false
		}
	}
	s.slowStarts[k] = append(s.slowStarts[k], slowStartPlay{requested: requested, pictured: pictured})
	return true
}

// ObserveGaveUp reports a Play the viewer left after waiting at least
// GaveUpAfter without a picture. It lands on the device's slow-start
// problem. playID links the timeline step to the Play in History.
func (s *Service) ObserveGaveUp(ctx context.Context, device Ref, viewer *Ref, title *TitleRef, waited time.Duration, at time.Time, playID string) {
	if s == nil || waited < GaveUpAfter || device.ID == "" {
		return
	}
	if device.Name == "" {
		device.Name = "A device"
	}
	who := "A viewer"
	if viewer != nil && viewer.Name != "" {
		who = viewer.Name
	}
	secs := fmt.Sprintf("%d", int(waited.Seconds()+0.5))
	detail := map[string]string{"waitedSeconds": secs}
	if playID != "" {
		detail["playId"] = playID
	}
	s.Report(ctx, Occurrence{Type: TypePlaybackSlowStart, Subject: Subject{Kind: "device", ID: device.ID, Name: device.Name}, At: at,
		Device: &device, Viewer: viewer, Title: title, Play: true, GaveUp: true,
		Text:      fmt.Sprintf("%s gave up waiting for %s on %s after %s seconds", who, titleName(title), device.Name, secs),
		Detail:    detail,
		Correlate: []string{playID}})
}

// WeeklySection renders "Problems this week" for the weekly report: the
// problems seen in the week, newest first, or nothing when there were none.
func (s *Service) WeeklySection(ctx context.Context, since time.Time) string {
	if s == nil || s.db == nil {
		return ""
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+recordColumns+` FROM problems WHERE last_seen>=? ORDER BY last_seen DESC LIMIT 11`, since.UnixMilli())
	if err != nil {
		return ""
	}
	defer rows.Close()
	var items []*record
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return ""
		}
		items = append(items, r)
	}
	if rows.Err() != nil || len(items) == 0 {
		return ""
	}
	more := len(items) > 10
	if more {
		items = items[:10]
	}
	var b strings.Builder
	b.WriteString(`<h2 style="font-size:18px;margin:24px 0 8px">Problems this week</h2><ul style="padding-left:18px;margin:0">`)
	for _, r := range items {
		state := "fixed"
		switch r.Status {
		case StatusOpen:
			state = "still open"
		case StatusMuted:
			state = "muted"
		}
		fmt.Fprintf(&b, `<li style="margin:4px 0">%s <span style="color:#888">(%s, %s)</span></li>`,
			html.EscapeString(r.Headline), plural(r.Occurrences, "time", "times"), state)
	}
	b.WriteString(`</ul>`)
	if more {
		b.WriteString(`<p style="color:#888;margin:6px 0 0">More in the console under Problems.</p>`)
	}
	return b.String()
}

// AppendWeekly inserts the section before </body>, or at the end.
func AppendWeekly(doc, section string) string {
	if section == "" {
		return doc
	}
	if i := strings.LastIndex(strings.ToLower(doc), "</body>"); i >= 0 {
		return doc[:i] + section + doc[i:]
	}
	return doc + section
}
