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
