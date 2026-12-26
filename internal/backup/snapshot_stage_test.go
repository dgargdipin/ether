package backup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCleanInterruptedSnapshotsOnStartup(t *testing.T) {
	local := t.TempDir()
	shared := t.TempDir()
	s := New(nil, "", local, 7)
	// Leave the cleanup functions uncalled to model a forced process exit.
	localStage, _, err := s.makeSnapshotStage(local, false)
	if err != nil {
		t.Fatal(err)
	}
	sharedStage, _, err := s.makeSnapshotStage(shared, true)
	if err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(shared, "ether-interrupted.tar.gz")
	published := filepath.Join(local, "ether-finished.tar.gz")
	for path, contents := range map[string]string{
		filepath.Join(localStage, "bundle"):           "partial",
		filepath.Join(localStage, snapshotCompanion):  filepath.Base(published),
		filepath.Join(sharedStage, snapshotCompanion): filepath.Base(orphan),
		published: "published bundle",
	} {
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	otherNodeStage := filepath.Join(shared, ".shared-.snapshot-other-node")
	for _, path := range []string{orphan + ".packs", published + ".packs", otherNodeStage} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}

	restarted := New(nil, "", local, 7)
	if err := restarted.CleanInterruptedSnapshots(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{localStage, sharedStage, orphan + ".packs"} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("interrupted backup path %s remains: %v", path, err)
		}
	}
	for _, path := range []string{published, published + ".packs", otherNodeStage} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("preserved backup path %s: %v", path, err)
		}
	}
}
