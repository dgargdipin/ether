package app

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestStartupLogsOnlyMeasuredUpgradeProgress(t *testing.T) {
	var log bytes.Buffer
	a := &App{log: slog.New(slog.NewTextHandler(&log, nil)), tracker: startup.NewTracker("test", nil)}
	a.storeProgress(store.Progress{Stage: store.StageMigrate, Name: "safety/5", Total: 10})
	a.upgradeProgress("statistics", 0, 0)
	if log.Len() != 0 {
		t.Fatalf("schema and statistics notifications logged as progress: %s", log.String())
	}
	a.upgradeProgress("copy", 100, 100)
	if !strings.Contains(log.String(), "done=100 total=100") {
		t.Fatalf("completed measured work was not logged: %s", log.String())
	}
}
