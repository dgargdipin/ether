package updater

import (
	"path/filepath"
	"testing"
	"time"
)

func TestAutomaticUpdateHoldSurvivesRestartAndManualInstall(t *testing.T) {
	when := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	h := newHarness(t, func(opts *ManagerOptions) {
		if err := HoldAfterRestore(filepath.Dir(opts.Dir), when); err != nil {
			t.Fatal(err)
		}
	})
	h.run(24 * time.Hour)
	status := h.m.Status()
	if !status.AutoUpdate || status.Available == nil || status.AutomaticUpdateHold == nil ||
		status.AutomaticUpdateHold.Reason != "restore" || !status.AutomaticUpdateHold.At.Equal(when) ||
		h.checker.downloads != 0 || len(h.applied) != 0 {
		t.Fatalf("restore hold did not prevent automatic staging: %+v, installs: %v", status, h.applied)
	}

	if err := h.m.UpdateNow(true); err != nil {
		t.Fatal(err)
	}
	h.run(DefaultTick)
	if len(h.applied) != 1 {
		t.Fatalf("manual update did not install: %+v", h.m.Status())
	}

	restarted := NewManager(h.m.opts)
	if restarted.Status().AutomaticUpdateHold == nil {
		t.Fatal("manual update or download cleanup removed the pause")
	}
	if err := restarted.ResumeAutomaticUpdates(); err != nil {
		t.Fatal(err)
	}
	if got := NewManager(h.m.opts).Status(); got.AutomaticUpdateHold != nil || !got.AutoUpdate {
		t.Fatalf("resume did not persist with the saved setting intact: %+v", got)
	}
}

func TestDowngradeHoldAndResumeAcrossStarts(t *testing.T) {
	dir := t.TempDir()
	when := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	start := func(version string) *Manager {
		t.Helper()
		if err := RecordRunningVersion(dir, version, when); err != nil {
			t.Fatal(err)
		}
		return NewManager(ManagerOptions{Dir: dir, CurrentVersion: version})
	}
	if hold := start("v0.4.2-beta.10").Status().AutomaticUpdateHold; hold != nil {
		t.Fatalf("first start paused updates: %+v", hold)
	}
	older := start("v0.4.2-beta.9")
	if hold := older.Status().AutomaticUpdateHold; hold == nil || hold.Reason != "downgrade" || !hold.At.Equal(when) {
		t.Fatalf("downgrade hold = %+v", hold)
	}
	if err := older.ResumeAutomaticUpdates(); err != nil {
		t.Fatal(err)
	}
	if hold := start("0.4.2-beta.9+rebuild").Status().AutomaticUpdateHold; hold != nil {
		t.Fatalf("restart re-created the dismissed pause: %+v", hold)
	}
	if hold := start("v0.4.1").Status().AutomaticUpdateHold; hold == nil || hold.Reason != "downgrade" {
		t.Fatalf("second downgrade hold = %+v", hold)
	}
}
