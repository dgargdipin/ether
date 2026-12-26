package problems

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// startAfter leaves the marker of an earlier run behind and returns what the
// new start reported and logged.
func startAfter(t *testing.T, current, previous runMarker) ([]Problem, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "problems.running")
	var logs bytes.Buffer
	s, c := newTestService(t, Options{
		RunMarker: path, Version: current.Version,
		BootID: func(context.Context) string { return current.Boot },
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	if current.BootSession != "" {
		s.readBootIDs = func(context.Context) (string, string) { return current.Boot, current.BootSession }
	}
	if previous.Started.IsZero() {
		previous.Started = c.t.Add(-time.Hour)
	}
	if !previous.Stopping.IsZero() {
		previous.Stopping = c.t.Add(-10 * time.Second)
	}
	data, err := json.Marshal(previous)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	s.startRunMarker(t.Context())
	if current.BootSession != "" {
		data, err := os.ReadFile(path)
		var saved runMarker
		if err != nil || json.Unmarshal(data, &saved) != nil ||
			saved.Boot != current.Boot || saved.BootSession != current.BootSession {
			t.Fatalf("current boot evidence was not saved: %q, err=%v", data, err)
		}
	}
	page, err := s.List(t.Context(), Query{})
	if err != nil {
		t.Fatal(err)
	}
	var found []Problem
	for _, item := range page.Items {
		p, err := s.Get(t.Context(), item.ID)
		if err != nil {
			t.Fatal(err)
		}
		found = append(found, *p)
	}
	return found, logs.String()
}

func TestUncleanStopIsOnlyACrashWithoutAStopRequest(t *testing.T) {
	const thisBoot = "this-boot"
	const crashSummary = "The server process ended without a normal shutdown and was started again. Anyone watching at the time was interrupted."
	const stopSummary = "Ether was asked to stop, then ended before it finished closing."
	asked := time.Unix(1, 0)
	plays := []InterruptedPlay{{ID: "play-1"}}
	for name, tc := range map[string]struct {
		boot          string
		previous      runMarker
		typ, severity string
		headline      string
		summary       string
		adviceKey     string
	}{
		"killed while running":                       {thisBoot, runMarker{Boot: thisBoot, Version: "1.0.0"}, TypeServerCrashed, Critical, "Ether stopped unexpectedly", crashSummary, ""},
		"killed while running, then updated":         {thisBoot, runMarker{Boot: thisBoot, Version: "0.9.0"}, TypeServerCrashed, Critical, "Ether stopped unexpectedly", crashSummary, ""},
		"marker from before stop requests were kept": {thisBoot, runMarker{Boot: thisBoot}, TypeServerCrashed, Critical, "Ether stopped unexpectedly", crashSummary, ""},
		"host went down while running":               {thisBoot, runMarker{Boot: "another-boot", Version: "1.0.0"}, TypeHostRestarted, Warning, "The computer Ether runs on restarted unexpectedly", "The computer Ether runs on restarted unexpectedly", ""},
		"stop cut short":                             {thisBoot, runMarker{Boot: thisBoot, Version: "1.0.0", Stopping: asked, Plays: plays}, TypeForcedStop, Info, "Ether was stopped before it finished closing", stopSummary, ""},
		"stop cut short by an update":                {thisBoot, runMarker{Boot: thisBoot, Version: "0.9.0", Stopping: asked, Plays: plays}, TypeForcedStop, Info, "Ether was stopped before it finished closing for an update", "Ether was asked to stop and started again on a new version (0.9.0 to 1.0.0), but was ended before it finished closing.", ""},
		"stop cut short by the host restarting":      {thisBoot, runMarker{Boot: "another-boot", Version: "1.0.0", Stopping: asked, Plays: plays}, TypeForcedStop, Info, "The computer restarted before Ether finished closing", stopSummary, ""},
		"stop cut short on a Windows service": {
			boot: thisBoot, previous: runMarker{Boot: "another-boot", Version: "1.0.0", Installation: "windows-service", Stopping: asked, Plays: plays},
			typ: TypeForcedStop, severity: Info, headline: "The computer restarted before Ether finished closing",
			summary:   stopSummary + " Before restarting Windows, stop Ether from the tray and wait for it to close.",
			adviceKey: "problems.server.forced_stop.advice_windows",
		},
	} {
		t.Run(name, func(t *testing.T) {
			found, logs := startAfter(t, runMarker{Boot: tc.boot, Version: "1.0.0"}, tc.previous)
			if len(found) != 1 {
				t.Fatalf("want one problem, got %+v; logs: %s", found, logs)
			}
			p := found[0]
			if p.Type != tc.typ || p.Severity != tc.severity || p.Headline != tc.headline || p.SummaryText != tc.summary {
				t.Fatalf("got %s (%s) %q: %q; want %s (%s) %q: %q", p.Type, p.Severity, p.Headline, p.SummaryText, tc.typ, tc.severity, tc.headline, tc.summary)
			}
			var wantAdvice any
			if tc.adviceKey != "" {
				wantAdvice = tc.adviceKey
			}
			if got := p.SummaryParams["adviceKey"]; got != wantAdvice {
				t.Fatalf("advice key = %v, want %v", got, wantAdvice)
			}
		})
	}
}

// Updating, reverting, restarting and rebooting are deliberate. A stop that
// was asked for and interrupted nobody is logged and opens no problem, even
// when it is cut short.
func TestRequestedStopWithoutPlaybackIsOnlyLogged(t *testing.T) {
	const thisBoot = "this-boot"
	asked := time.Unix(1, 0)
	for name, tc := range map[string]struct {
		previous runMarker
		cause    string
	}{
		"restart": {runMarker{Boot: thisBoot, Version: "1.0.0", Stopping: asked}, "cause=stop"},
		"update":  {runMarker{Boot: thisBoot, Version: "0.9.0", Stopping: asked}, "cause=update"},
		"revert":  {runMarker{Boot: thisBoot, Version: "1.1.0", Stopping: asked}, "cause=update"},
		"reboot":  {runMarker{Boot: "another-boot", Version: "1.0.0", Stopping: asked}, "cause=host"},
	} {
		t.Run(name, func(t *testing.T) {
			found, logs := startAfter(t, runMarker{Boot: thisBoot, Version: "1.0.0"}, tc.previous)
			if len(found) != 0 {
				t.Fatalf("a requested stop that interrupted nobody opened a problem: %+v", found)
			}
			for _, want := range []string{"level=INFO", "was asked to stop", tc.cause} {
				if !strings.Contains(logs, want) {
					t.Fatalf("log lacks %q: %s", want, logs)
				}
			}
		})
	}
}

// Without a boot identity on either side, a crash and a host restart look
// the same, so the start check says so in the log and raises nothing.
func TestUncleanStopWithoutABootIdentityRaisesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		boot     string
		previous runMarker
	}{
		"host can't say now":         {"", runMarker{Boot: "earlier-boot", Version: "1.0.0"}},
		"host couldn't say then":     {"this-boot", runMarker{Version: "1.0.0"}},
		"host can't say on either":   {"", runMarker{Version: "1.0.0"}},
		"stop cut short, can't tell": {"", runMarker{Boot: "earlier-boot", Version: "1.0.0", Stopping: time.Unix(1, 0)}},
	} {
		t.Run(name, func(t *testing.T) {
			found, logs := startAfter(t, runMarker{Boot: tc.boot, Version: "1.0.0"}, tc.previous)
			if len(found) != 0 || !strings.Contains(logs, "its host boot identity is unavailable") {
				t.Fatalf("want only the warning, got %+v; logs: %s", found, logs)
			}
		})
	}
}

func TestHostBootIDsIdentifySameKernelSession(t *testing.T) {
	boot, session := hostBootIDs(t.Context())
	nextBoot, nextSession := hostBootIDs(t.Context())
	switch runtime.GOOS {
	case "darwin", "windows":
		prefix, value, _ := strings.Cut(session, ":")
		id, err := uuid.Parse(value)
		if prefix != runtime.GOOS || err != nil || id == uuid.Nil || session != nextSession {
			t.Fatal("native provider did not return a stable, nonzero boot session UUID")
		}
	case "linux":
		id, err := uuid.Parse(boot)
		if err != nil || id == uuid.Nil || boot != nextBoot || session != "" || nextSession != "" {
			t.Fatal("Linux provider did not return a stable kernel boot UUID")
		}
	default:
		t.Skip("kernel boot session provider is platform-specific")
	}
	restarted, comparable := compareRunBoots(&runMarker{Boot: boot, BootSession: session}, &runMarker{Boot: nextBoot, BootSession: nextSession})
	if restarted || !comparable {
		t.Fatal("consecutive native markers must identify the same boot")
	}
}

func TestRunMarkerUsesBootSessionsAcrossClockCorrections(t *testing.T) {
	const (
		oldTime = "134000000000000000"
		newTime = "134000001000000000"
		session = "windows:boot-one"
	)
	// Simulate a clock that has gone back far enough to put the previous
	// start after the current one. A restart can still be identified by its ID.
	future := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	asked := time.Unix(1, 0)
	for _, tc := range []struct {
		name            string
		current         runMarker
		previous        runMarker
		want            string
		wantStopHeading string
	}{
		{"clock moved forward", runMarker{Boot: newTime, BootSession: session},
			runMarker{Boot: oldTime, BootSession: session}, TypeServerCrashed, ""},
		{"clock moved backward", runMarker{Boot: oldTime, BootSession: session},
			runMarker{Boot: newTime, BootSession: session, Started: future}, TypeServerCrashed, ""},
		{"different session with the old date", runMarker{Boot: oldTime, BootSession: "windows:boot-two"},
			runMarker{Boot: oldTime, BootSession: session, Started: future}, TypeHostRestarted, ""},
		{"different session without boot dates", runMarker{BootSession: "darwin:boot-two"},
			runMarker{BootSession: "darwin:boot-one"}, TypeHostRestarted, ""},
		{"legacy marker on the same boot", runMarker{Boot: oldTime, BootSession: session},
			runMarker{Boot: oldTime}, TypeServerCrashed, ""},
		{"legacy marker with a changed date", runMarker{Boot: newTime, BootSession: session},
			runMarker{Boot: oldTime}, "", ""},
		{"native session unavailable and date changed", runMarker{Boot: newTime},
			runMarker{Boot: oldTime, BootSession: session}, "", ""},
		{"only changed dates available", runMarker{Boot: newTime},
			runMarker{Boot: oldTime}, "", ""},
		{"different boot ID sources", runMarker{BootSession: "darwin:boot-two"},
			runMarker{BootSession: session}, "", ""},
		{"same session during a cut-short stop", runMarker{Boot: newTime, BootSession: session},
			runMarker{Boot: oldTime, BootSession: session, Stopping: asked}, TypeForcedStop, "Ether was stopped before it finished closing"},
		{"legacy marker with a cut-short stop", runMarker{Boot: newTime, BootSession: session},
			runMarker{Boot: oldTime, Stopping: asked}, TypeForcedStop, "Ether was stopped before it finished closing"},
		{"new session during a cut-short stop", runMarker{Boot: oldTime, BootSession: "windows:boot-two"},
			runMarker{Boot: oldTime, BootSession: session, Stopping: asked}, TypeForcedStop, "The computer restarted before Ether finished closing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.previous.Plays = []InterruptedPlay{{ID: "play-1", Title: &TitleRef{Title: "Example title"}}}
			found, logs := startAfter(t, tc.current, tc.previous)
			if tc.want == "" {
				if len(found) != 0 || !strings.Contains(logs, "its host boot identity is unavailable") {
					t.Fatalf("want only the warning, got %+v; logs: %s", found, logs)
				}
				return
			}
			if len(found) != 1 || found[0].Type != tc.want {
				t.Fatalf("want one %s problem, got %+v; logs: %s", tc.want, found, logs)
			}
			p := found[0]
			if tc.wantStopHeading != "" && p.Headline != tc.wantStopHeading {
				t.Fatalf("headline = %q, want %q", p.Headline, tc.wantStopHeading)
			}
			for _, step := range p.Timeline {
				if step.Kind != KindOccurrence {
					continue
				}
				if step.Detail["interruptedPlays"] != "1" || step.Detail["Play 1"] != "Example title" {
					t.Fatalf("interrupted play evidence = %+v", step.Detail)
				}
				if tc.previous.Started == future && step.Detail["restartedAt"] != "" {
					t.Fatalf("unexpected boot date after clock correction: %q", step.Detail["restartedAt"])
				}
				return
			}
			t.Fatalf("missing occurrence in %+v", p.Timeline)
		})
	}
}

func TestStopRequestIsKeptWithThePlaysItInterrupts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "problems.running")
	playing := []InterruptedPlay{{ID: "play-1"}}
	s, _ := newTestService(t, Options{RunMarker: path, Version: "1.0.0", ActivePlays: func() []InterruptedPlay { return playing }})
	read := func() (m runMarker) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, &m) != nil {
			t.Fatalf("marker %q, err=%v", data, err)
		}
		return m
	}
	s.startRunMarker(t.Context())
	if m := read(); !m.Stopping.IsZero() || m.Version != "1.0.0" {
		t.Fatalf("running marker %+v", m)
	}
	s.StopRequested()
	// Shutdown ends the plays; the periodic refresh mustn't forget them.
	playing = nil
	s.saveRunMarker()
	if m := read(); m.Stopping.IsZero() || len(m.Plays) != 1 {
		t.Fatalf("stopping marker %+v", m)
	}
}

func TestStopRequestedBeforeTheStartCheckIsKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "problems.running")
	s, _ := newTestService(t, Options{RunMarker: path})
	s.StopRequested()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the previous run's marker must be left for the start check, err=%v", err)
	}
	s.startRunMarker(t.Context())
	if s.marker.Stopping.IsZero() {
		t.Fatal("stop request lost")
	}
}

func TestCleanStopLeavesNoMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "problems.running")
	s, _ := newTestService(t, Options{RunMarker: path})
	s.Start()
	s.StopRequested()
	s.Close()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("marker left after a clean stop, err=%v", err)
	}
}
