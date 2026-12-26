package problems

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/extend"
)

// TypeRecorded is a problem the owner captured with Record a problem.
const (
	TypeRecorded            = "recorded"
	recordedProblemPrefix   = "prb_rec_"
	maxRecordedEarlierSteps = 500
)

var (
	recordingStarted       = extend.T("You started recording").Source
	recordingFinished      = extend.T("You finished recording").Source
	clientDiagnosticsLabel = extend.T("Diagnostics from this device").Source
)

// Add catalogue keys on read so recordings saved by earlier versions
// translate too, while the persisted text stays readable in support exports.
func localizeRecordedTimeline(entries []TimelineEntry) {
	for i := range entries {
		e := &entries[i]
		switch e.Kind {
		case KindAction:
			if e.Text == recordingStarted || e.Text == recordingFinished || e.Text == clientDiagnosticsLabel {
				e.TextKey = e.Text
			}
		case KindEvent:
			if diagnostics.IsRecordingText(e.Text) {
				e.TextKey = e.Text
			} else if text, suffix, found := strings.Cut(e.Text, " ("); found && diagnostics.IsRecordingText(text) {
				if count, ok := strings.CutSuffix(suffix, " times)"); ok {
					if n, err := strconv.Atoi(count); err == nil && n > 1 {
						e.TextKey, e.Count = text, n
					}
				}
			}
		}
	}
}

// Recorded is one finished recording.
type Recorded struct {
	// CaptureID names the recording; saving it twice returns one problem.
	CaptureID string
	// Category is what the owner picked: playback, picture, subtitles,
	// library or other.
	Category string
	// Note is the owner's own words, kept as data.
	Note     string
	Device   *Ref
	Started  time.Time
	Finished time.Time
	// Steps include recent activity from before and during the recording.
	Steps []TimelineEntry
}

// RecordOwner saves a finished recording as an open problem with its
// timeline and the server's log lines from the recording, and returns the
// problem's id. It does not group with other problems and ignores mutes:
// the owner asked for it.
func (s *Service) RecordOwner(ctx context.Context, rec Recorded) (string, error) {
	return s.recordCapture(ctx, rec, nil)
}

func (s *Service) recordCapture(ctx context.Context, rec Recorded, client *clientRecording) (string, error) {
	if s == nil || s.db == nil {
		return "", errors.New("problems unavailable")
	}
	capture := strings.TrimSpace(rec.CaptureID)
	if capture == "" {
		return "", errors.New("recording has no id")
	}
	id := recordedProblemPrefix + clip(capture, 40)
	if rec.Finished.IsZero() {
		rec.Finished = s.now()
	}
	if rec.Started.IsZero() || rec.Started.After(rec.Finished) {
		rec.Started = rec.Finished
	}
	r := &record{ID: id, Type: TypeRecorded, Severity: Warning, Status: StatusOpen, Occurrences: 1,
		FirstSeen: rec.Started, LastSeen: rec.Finished,
		Subject: Subject{Kind: "device", ID: "recording:" + capture},
		Facts:   map[string]string{"category": rec.Category, "capture": capture},
	}
	if d := rec.Device; d != nil && d.ID != "" {
		r.Subject = Subject{Kind: "device", ID: clip(d.ID, 200), Name: clip(d.Name, 200)}
		addRef(&r.Affected.Devices, &Ref{ID: r.Subject.ID, Name: r.Subject.Name})
	}
	r.Headline = clip(specFor(TypeRecorded).headline(r).english, 300)

	var earlier, steps []TimelineEntry
	for _, step := range rec.Steps {
		if step.At.Before(rec.Started) {
			earlier = append(earlier, step)
		} else {
			steps = append(steps, step)
		}
	}
	earlier = earlier[max(0, len(earlier)-maxRecordedEarlierSteps):]
	steps = steps[max(0, len(steps)-(MaxTimeline-2)):]
	first := TimelineEntry{At: rec.Started, Kind: KindAction, Text: recordingStarted}
	if client != nil {
		first.Text = clientDiagnosticsLabel
	}
	if note := strings.TrimSpace(rec.Note); note != "" {
		first.Detail = map[string]string{"note": clip(Scrub(note), 500)}
	}
	last := TimelineEntry{At: rec.Finished, Kind: KindAction, Text: recordingFinished}
	if s.opts.Logs != nil && client == nil {
		last.Logs = s.opts.Logs(rec.Started.Add(-logsBefore), rec.Finished, MaxLogLines, nil)
		for i := range last.Logs {
			last.Logs[i] = scrubLine(last.Logs[i])
		}
	}
	r.LogLines = len(last.Logs)

	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	if client == nil {
		if _, err := s.get(ctx, s.db, id); err == nil {
			return id, nil
		} else if !errors.Is(err, ErrNotFound) {
			return "", err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if client != nil {
		if err := client.admit(ctx, tx); err != nil {
			return "", err
		}
		info := client.view.Client
		r.Facts["clientReport"] = info.ReportID
		r.Facts["clientViewer"] = info.Viewer
		r.Facts["clientDevice"] = info.Device
		r.Facts["clientVersion"] = info.AppVersion
		r.Headline = problemHeadline(r).english
	}
	if err := s.insert(ctx, tx, r); err != nil {
		return "", err
	}
	timeline := append([]TimelineEntry{first}, earlier...)
	timeline = append(timeline, steps...)
	if client == nil {
		timeline = append(timeline, last)
	}
	for i := range timeline {
		timeline[i].Detail = scrubDetail(timeline[i].Detail)
	}
	if _, err := s.addSteps(ctx, tx, id, timeline); err != nil {
		return "", err
	}
	if client != nil {
		if err := client.save(ctx, tx, id, s.now()); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	s.refreshBadge(ctx)
	s.changed()
	s.publish(events.EventSystemProblemOpened, r)
	return id, nil
}
