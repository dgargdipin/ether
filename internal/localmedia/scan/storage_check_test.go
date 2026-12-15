package scan

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLegacyShareStorageIdentity(t *testing.T) {
	for _, tc := range []struct{ legacy, source string }{
		{"vol:63", "//nas/movies"},
		{"vol:62", "//nas/shows"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			root := Root{ID: "test", Path: t.TempDir()}
			writeOld(t, filepath.Join(root.Path, "video.mkv"), "film")
			state := newMemState()
			s := Scanner{State: state}
			observed := storage{id: storageID("mount", "cifs", tc.source, "/"), network: true, volatile: true}

			check := func(rec RootRecord, current storage) (RootStatus, string) {
				t.Helper()
				dir, err := os.Open(root.Path)
				if err != nil {
					t.Fatal(err)
				}
				defer dir.Close()
				info, err := dir.Stat()
				if err != nil {
					t.Fatal(err)
				}
				names, err := dir.Readdirnames(1)
				if err != nil {
					t.Fatal(err)
				}
				var st RootStatus
				reason := s.checkStorage(root, dir, info, len(names), rec, current, &st)
				return st, reason
			}

			legacy := RootRecord{Device: tc.legacy, Network: true, FileCount: 1}
			if _, reason := check(legacy, observed); reason != unverifiedRoot {
				t.Fatalf("upgraded without stored evidence: %q", reason)
			}
			info, err := os.Stat(root.Path)
			if err != nil {
				t.Fatal(err)
			}
			state.dirs[""] = DirFingerprint{ModTime: info.ModTime(), EntryCount: 1}
			st, reason := check(legacy, observed)
			if reason != "" || st.Device != observed.id || st.PreviousDevice != legacy.Device {
				t.Fatalf("legacy upgrade: status %+v, reason %q", st, reason)
			}

			recorded := RootRecord{Device: st.Device, Network: true, FileCount: 1}
			delete(state.dirs, "")
			if _, reason := check(recorded, observed); reason != "" {
				t.Fatalf("same share after remount: %q", reason)
			}
			replaced := storage{id: storageID("mount", "cifs", "//nas/unrelated", "/"), network: true, volatile: true}
			if _, reason := check(recorded, replaced); reason != differentDevice {
				t.Fatalf("replaced share: %q", reason)
			}
		})
	}
}
