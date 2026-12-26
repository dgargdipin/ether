package datafs

import "testing"

func TestSameVolumeCheckedWindowsGUIDAlias(t *testing.T) {
	dir := t.TempDir()
	alias, err := volumeGUIDPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	if same, err := SameVolumeChecked(dir, alias); !same || err != nil {
		t.Fatalf("directory %q and GUID alias %q: same=%v, err=%v", dir, alias, same, err)
	}
}
