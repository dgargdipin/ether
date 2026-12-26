package problems

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/shirou/gopsutil/v4/host"
)

type InterruptedPlay struct {
	ID     string
	Device *Ref
	Viewer *Ref
	Title  *TitleRef
}

type runMarker struct {
	Boot         string
	BootSession  string `json:",omitempty"`
	Version      string `json:",omitempty"`
	Installation string `json:",omitempty"`
	Started      time.Time
	// Stopping is when this run was asked to stop. A marker left behind with
	// it set is a stop that was cut short, not a crash.
	Stopping time.Time `json:",omitzero"`
	Plays    []InterruptedPlay
	saved    string
}

// StopRequested records that Ether was asked to stop. Call it before any
// shutdown work: a container runtime may kill the process seconds later, and
// the next start uses this to tell a cut-short stop from a crash.
func (s *Service) StopRequested() {
	if s == nil || s.opts.RunMarker == "" {
		return
	}
	s.markerMu.Lock()
	defer s.markerMu.Unlock()
	if !s.stopping.IsZero() {
		return
	}
	s.stopping = s.now().UTC()
	// Before the start check has run there is no marker of this run yet; it
	// picks the request up when it writes one.
	if s.marker != nil {
		s.writeRunMarker(s.marker)
	}
}

func (s *Service) startRunMarker(ctx context.Context) {
	boot, session := s.readBootIDs(ctx)
	marker := &runMarker{Boot: boot, BootSession: session, Version: s.opts.Version, Started: s.now().UTC()}
	if data, err := os.ReadFile(s.opts.RunMarker); err == nil {
		var previous runMarker
		err := json.Unmarshal(data, &previous)
		restarted, comparable := compareRunBoots(&previous, marker)
		switch {
		case err != nil || !previous.hasBoot() || !marker.hasBoot() || previous.Started.IsZero() ||
			(!comparable && previous.Stopping.IsZero()):
			s.log.Warn("previous Ether run ended without a clean stop; its host boot identity is unavailable")
		case !previous.Stopping.IsZero() && len(previous.Plays) == 0:
			// Someone asked for this stop (an update, a restart or a reboot)
			// and it cut nobody off, so there is nothing to track.
			s.logCutShortStop(&previous, marker)
		default:
			incident := crashOccurrence("", previous.Version)
			switch {
			case !previous.Stopping.IsZero():
				if previous.Installation == "" {
					previous.Installation = s.opts.Installation
				}
				incident = forcedStopOccurrence(&previous, marker)
			case restarted:
				incident.Type = TypeHostRestarted
				incident.Subject.Name = ""
				incident.Text = "The computer Ether runs on restarted unexpectedly"
				// The wall clock supplies display detail after the session
				// comparison. Clock corrections can invalidate this date.
				if seconds, err := host.BootTimeWithContext(ctx); err == nil && seconds != 0 {
					bootedAt := time.Unix(int64(seconds), 0).UTC()
					if bootedAt.After(previous.Started) && !bootedAt.After(marker.Started) {
						incident.Detail["restartedAt"] = bootedAt.Format(time.RFC3339)
					}
				}
			}
			incident.At = marker.Started
			incident.attemptID = "unclean-run:" + previous.Started.Format(time.RFC3339Nano)
			incident.interrupted = previous.Plays
			incident.Detail["interruptedPlays"] = strconv.Itoa(len(previous.Plays))
			for index, play := range previous.Plays {
				var names []string
				if play.Title != nil && play.Title.Title != "" {
					names = append(names, play.Title.Title)
				}
				if play.Viewer != nil && play.Viewer.Name != "" {
					names = append(names, play.Viewer.Name)
				}
				if play.Device != nil && play.Device.Name != "" {
					names = append(names, play.Device.Name)
				}
				incident.Detail[fmt.Sprintf("Play %d", index+1)] = strings.Join(names, " · ")
			}
			s.Report(ctx, incident)
		}
	}
	marker.Installation = s.opts.Installation
	s.markerMu.Lock()
	defer s.markerMu.Unlock()
	s.marker = marker
	s.writeRunMarker(marker)
}

func (m *runMarker) hasBoot() bool {
	return m.Boot != "" || m.BootSession != ""
}

// compareRunBoots prefers native boot session IDs. Legacy Windows and macOS
// markers stored wall-clock boot times, whose changes can also come from
// clock corrections. An equal legacy value still supports the same-run case.
func compareRunBoots(previous, current *runMarker) (restarted, comparable bool) {
	if previous.BootSession != "" && current.BootSession != "" {
		before, _, _ := strings.Cut(previous.BootSession, ":")
		after, _, _ := strings.Cut(current.BootSession, ":")
		if before != after {
			return false, false
		}
		return previous.BootSession != current.BootSession, true
	}
	if previous.Boot == "" || current.Boot == "" {
		return false, false
	}
	if previous.Boot == current.Boot {
		return false, true
	}
	if previous.BootSession != "" || current.BootSession != "" {
		return false, false
	}
	_, previousTimeErr := strconv.ParseUint(previous.Boot, 10, 64)
	_, currentTimeErr := strconv.ParseUint(current.Boot, 10, 64)
	if previousTimeErr == nil || currentTimeErr == nil {
		return false, false
	}
	// Linux's existing markers already contain kernel boot IDs.
	return true, true
}

// saveRunMarker refreshes what is playing, until Ether is asked to stop: the
// plays running at that moment are the ones a cut-short stop interrupts.
func (s *Service) saveRunMarker() {
	s.markerMu.Lock()
	defer s.markerMu.Unlock()
	if s.marker != nil && s.marker.Stopping.IsZero() {
		s.writeRunMarker(s.marker)
	}
}

// writeRunMarker needs markerMu.
func (s *Service) writeRunMarker(marker *runMarker) {
	marker.Stopping = s.stopping
	if s.opts.ActivePlays != nil {
		marker.Plays = s.opts.ActivePlays()
		slices.SortFunc(marker.Plays, func(left, right InterruptedPlay) int { return strings.Compare(left.ID, right.ID) })
	}
	data, err := json.Marshal(marker)
	if err != nil || marker.saved == string(data) {
		return
	}
	if err := atomicfile.Write(s.opts.RunMarker, data, 0o600); err != nil {
		s.log.Debug("problems: run marker not written", "err", err)
		return
	}
	marker.saved = string(data)
}

// How a requested stop was cut short (the "cause" fact).
const (
	forcedStopUpdate = "update"
	forcedStopHost   = "host"
	forcedStopPlain  = "stop"
)

// logCutShortStop notes a requested stop that was cut short without
// interrupting any playback.
func (s *Service) logCutShortStop(previous, current *runMarker) {
	s.log.Info("previous Ether run was asked to stop and ended before it finished closing; no playback was interrupted",
		"cause", forcedStopOccurrence(previous, current).Facts["cause"],
		"stopRequestedAt", previous.Stopping.Format(time.RFC3339),
		"version", previous.Version, "startedVersion", current.Version)
}

// forcedStopOccurrence describes a run that was asked to stop and was ended
// before it finished closing.
func forcedStopOccurrence(previous, current *runMarker) Occurrence {
	restarted, _ := compareRunBoots(previous, current)
	o := Occurrence{Type: TypeForcedStop, Subject: Subject{Kind: "server", ID: "server", Name: "Ether"},
		Text:   "Ether was asked to stop and was ended before it finished closing",
		Detail: map[string]string{"stopRequestedAt": previous.Stopping.Format(time.RFC3339)},
		Facts:  map[string]string{"cause": forcedStopPlain}}
	if previous.Version != "" {
		o.Detail["version"] = previous.Version
	}
	switch {
	case previous.Version != "" && current.Version != "" && previous.Version != current.Version:
		o.Facts = map[string]string{"cause": forcedStopUpdate, "from": previous.Version, "to": current.Version}
		o.Detail["startedVersion"] = current.Version
		o.Text = fmt.Sprintf("Ether changed from %s to %s, and was ended before it finished closing", previous.Version, current.Version)
	case restarted:
		o.Facts["cause"] = forcedStopHost
		o.Text = "The computer restarted before Ether finished closing"
	}
	if previous.Installation != "" {
		o.Facts["installation"] = previous.Installation
	}
	return o
}
