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
	Boot    string
	Started time.Time
	Plays   []InterruptedPlay
	saved   string
}

func (s *Service) startRunMarker(ctx context.Context) *runMarker {
	marker := &runMarker{Boot: hostBootID(ctx), Started: s.now().UTC()}
	if data, err := os.ReadFile(s.opts.RunMarker); err == nil {
		var previous runMarker
		switch {
		case json.Unmarshal(data, &previous) != nil || previous.Boot == "" || marker.Boot == "" || previous.Started.IsZero():
			s.log.Warn("previous Ether run ended without a clean stop; its host boot identity is unavailable")
		default:
			incident := crashOccurrence("", "")
			if previous.Boot != marker.Boot {
				incident.Type = TypeHostRestarted
				incident.Subject.Name = ""
				incident.Text = "The computer Ether runs on restarted unexpectedly"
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
	s.saveRunMarker(marker)
	return marker
}

func (s *Service) saveRunMarker(marker *runMarker) {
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
