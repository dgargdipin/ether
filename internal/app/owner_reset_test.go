package app

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestOwnerResetRespectsRunningInstanceLock(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	lock, err := acquireInstanceLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if _, err := ResetOwnerPassword(context.Background(), dir, "owner", "fixture-password"); !errors.Is(err, errAnotherInstanceRunning) {
		t.Fatalf("reset while running: %v", err)
	}
}
