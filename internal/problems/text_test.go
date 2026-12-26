package problems

import (
	"flag"
	"os"
	"path/filepath"
	"testing"
)

var update = flag.Bool("update", false, "rewrite web/src/lib/problemText.ts")

// The console's message table is generated from the catalog.
func TestWebText(t *testing.T) {
	path := filepath.Join("..", "..", "web", "src", "lib", "problemText.ts")
	want := webText()
	if *update {
		if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("%s is out of date; run go test ./internal/problems -run TestWebText -update", path)
	}
}

func TestTextKeysAndEnglish(t *testing.T) {
	r := &record{Type: TypePlaybackNeverStarted, Subject: Subject{Name: "Den TV"}, Occurrences: 1, Facts: map[string]string{}}
	h := specFor(r.Type).headline(r)
	if h.key != "problems.playback.never_started.headline" || h.english != "Den TV couldn't start 1 title" || h.params["count"] != 1 {
		t.Fatalf("headline = %+v", h)
	}
	r.Occurrences = 3
	if h = specFor(r.Type).headline(r); h.english != "Den TV couldn't start 3 titles" {
		t.Fatalf("plural headline = %q", h.english)
	}
	s := specFor(r.Type).summary(r)
	if s.key != "problems.playback.never_started.summary_no_reason" || s.params["reason"] != nil {
		t.Fatalf("summary = %+v", s)
	}
	r.Facts["reason"] = "no copy played"
	if s = specFor(r.Type).summary(r); s.english != "Someone pressed Play on Den TV and it never began. The last reason was: no copy played." {
		t.Fatalf("summary = %q", s.english)
	}
	if l := alreadyDoneFor(specFor(TypeBackupFailed))[0]; l.LabelKey == "" || l.LabelParams != nil || l.Label != "Kept your older backups" {
		t.Fatalf("already done = %+v", l)
	}
}

func TestForcedStopAdviceUsesInstallation(t *testing.T) {
	for platform, advice := range map[string]string{
		"container":       "advice_docker",
		"windows-service": "advice_windows",
		"systemd":         "advice_systemd",
		"launchd":         "advice_macos",
		"terminal":        "",
	} {
		t.Run(platform, func(t *testing.T) {
			s := &Service{opts: Options{Installation: platform}}
			r := &record{Type: TypeForcedStop, Facts: map[string]string{
				"cause": forcedStopUpdate, "from": "0.4.1", "to": "0.4.2",
			}}
			summary := s.problemSummary(r)
			if summary.key != forcedStopSummaryUp.key || summary.params["from"] != "0.4.1" {
				t.Fatalf("update summary = %+v", summary)
			}
			if advice == "" {
				if summary.params["adviceKey"] != nil {
					t.Fatalf("terminal advice = %+v", summary)
				}
			} else if summary.params["adviceKey"] != "problems.server.forced_stop."+advice {
				t.Fatalf("advice = %+v", summary)
			}
		})
	}

	t.Run("originating installation", func(t *testing.T) {
		before := &runMarker{Installation: "windows-service", Version: "0.4.1"}
		after := &runMarker{Installation: "container", Version: "0.4.2"}
		o := forcedStopOccurrence(before, after)
		s := &Service{opts: Options{Installation: "systemd"}}
		summary := s.problemSummary(&record{Type: o.Type, Facts: o.Facts})
		if summary.params["adviceKey"] != forcedStopAdviceWindows.key {
			t.Fatalf("advice = %+v", summary)
		}
	})
}
