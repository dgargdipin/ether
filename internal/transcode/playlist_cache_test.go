package transcode

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeEventPlaylist(t testing.TB, path string, n int, ended bool) {
	t.Helper()
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:EVENT\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&sb, "#EXTINF:3.503500,\n%05d.ts\n", i)
	}
	if ended {
		sb.WriteString("#EXT-X-ENDLIST\n")
	}
	// Like ffmpeg's temp_file flag: write aside, then rename over.
	if err := os.WriteFile(path+".tmp", []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
}

// writeWindowPlaylist publishes a finite live window of 12 entries starting
// at first, like -hls_list_size 12 (no playlist type), with a fixed
// modification time.
func writeWindowPlaylist(t testing.TB, path string, first int, mod time.Time) {
	t.Helper()
	var sb strings.Builder
	fmt.Fprintf(&sb, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:%d\n", first)
	for i := first; i < first+12; i++ {
		fmt.Fprintf(&sb, "#EXTINF:4.000000,\n%05d.ts\n", i)
	}
	if err := os.WriteFile(path+".tmp", []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}

// An unchanged EVENT playlist is not parsed again: the poll returns the same
// entries (same backing array). Every version that grows is read again.
func TestRunPlaylistReusesUnchangedEventPlaylist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run-1.m3u8")
	var r run
	for n := 1; n <= 40; n++ {
		writeEventPlaylist(t, path, n, false)
		first, err := r.readPlaylist(path, false)
		if err != nil || len(first.entries) != n || first.ended {
			t.Fatalf("entries=%d ended=%v err=%v, want %d", len(first.entries), first.ended, err, n)
		}
		again, err := r.readPlaylist(path, false)
		if err != nil || len(again.entries) != n {
			t.Fatalf("second read: entries=%d err=%v, want %d", len(again.entries), err, n)
		}
		if &again.entries[0] != &first.entries[0] {
			t.Fatalf("unchanged playlist with %d entries was parsed again", n)
		}
	}
	if _, err := r.readPlaylist(filepath.Join(t.TempDir(), "missing.m3u8"), false); err == nil {
		t.Fatal("missing playlist read without error")
	}
}

// A finite live window can be replaced by one of the same size, and the new
// file can carry the same modification time (coarse timestamps, network
// mounts). Such a playlist must be read on every poll.
func TestRunPlaylistRollingWindowReadsFresh(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run-1.m3u8")
	mod := time.Unix(1_700_000_000, 0)
	var r run
	writeWindowPlaylist(t, path, 10, mod)
	if p, err := r.readPlaylist(path, false); err != nil || len(p.entries) != 12 || p.entries[0].name != "00010.ts" {
		t.Fatalf("first window: %+v err=%v", p.entries, err)
	}
	writeWindowPlaylist(t, path, 11, mod)
	p, err := r.readPlaylist(path, false)
	if err != nil || len(p.entries) != 12 || p.entries[0].name != "00011.ts" || p.entries[11].name != "00022.ts" {
		t.Fatalf("rolled window read stale: first %v err=%v, want 00011.ts..00022.ts", p.entries[0], err)
	}
}

// setModTime gives the playlist a fixed modification time.
func setModTime(t *testing.T, path string, mod time.Time) {
	t.Helper()
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}

// replaceSameSize publishes a version of the playlist of the same size with
// entry old renamed to new, through a temporary file like temp_file.
func replaceSameSize(t *testing.T, path, old, new string, mod time.Time) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(old) != len(new) || !strings.Contains(string(b), old) {
		t.Fatalf("cannot replace %s with %s", old, new)
	}
	if err := os.WriteFile(path+".tmp", []byte(strings.Replace(string(b), old, new, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
	setModTime(t, path, mod)
}

// An EVENT version that does not grow (same size, a later modification
// time) is read and turns the cache off for the run: later versions are
// read on every poll, even one that again keeps both size and modification
// time. Timestamps are seconds apart, as on file systems with coarse times.
func TestRunPlaylistNonGrowingEventTurnsCacheOff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run-1.m3u8")
	t0 := time.Unix(1_700_000_000, 0)
	var r run
	writeEventPlaylist(t, path, 5, false)
	setModTime(t, path, t0)
	if _, err := r.readPlaylist(path, false); err != nil || !r.playlist.ok {
		t.Fatalf("EVENT playlist not cached: err=%v", err)
	}
	replaceSameSize(t, path, "00004.ts", "00009.ts", t0.Add(5*time.Second))
	if p, err := r.readPlaylist(path, false); err != nil || p.entries[4].name != "00009.ts" {
		t.Fatalf("non-growing replacement read stale: err=%v", err)
	}
	if !r.playlist.off {
		t.Fatal("cache still on after a version that did not grow")
	}
	// A later version grows again, and is then replaced by one with the
	// same size and modification time: with the cache off, both are read.
	writeEventPlaylist(t, path, 6, false)
	setModTime(t, path, t0.Add(10*time.Second))
	if p, err := r.readPlaylist(path, false); err != nil || len(p.entries) != 6 {
		t.Fatalf("growing version after the cache turned off: %d entries, err=%v", len(p.entries), err)
	}
	if p, err := r.readPlaylist(path, false); err != nil || len(p.entries) != 6 {
		t.Fatalf("repeated read: %d entries, err=%v", len(p.entries), err)
	}
	replaceSameSize(t, path, "00005.ts", "00007.ts", t0.Add(10*time.Second))
	if p, err := r.readPlaylist(path, false); err != nil || p.entries[5].name != "00007.ts" {
		t.Fatalf("version with the same size and modification time read stale after the cache turned off: err=%v", err)
	}
}

// Exit always reads the final file, even when its size and modification
// time match the cached version.
func TestRunPlaylistExitReadsFinalFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run-1.m3u8")
	t0 := time.Unix(1_700_000_000, 0)
	var r run
	writeEventPlaylist(t, path, 5, false)
	setModTime(t, path, t0)
	if _, err := r.readPlaylist(path, false); err != nil || !r.playlist.ok {
		t.Fatalf("EVENT playlist not cached: err=%v", err)
	}
	replaceSameSize(t, path, "00004.ts", "00009.ts", t0)
	if p, err := r.readPlaylist(path, true); err != nil || p.entries[4].name != "00009.ts" {
		t.Fatalf("exit read returned the cached version: err=%v", err)
	}
}

// One watcher poll of a run's playlist at playlist sizes a title reaches
// (ffmpeg's EVENT playlist keeps every chunk: ~1 per GOP in chunk mode).
func BenchmarkRunPlaylistPoll(b *testing.B) {
	for _, n := range []int{100, 900, 1800, 3600} {
		path := filepath.Join(b.TempDir(), "run-1.m3u8")
		writeEventPlaylist(b, path, n, false)
		b.Run(fmt.Sprintf("parse/entries=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if p, err := readFFmpegPlaylist(path, false); err != nil || len(p.entries) != n {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("unchanged/entries=%d", n), func(b *testing.B) {
			var r run
			if _, err := r.readPlaylist(path, false); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if p, err := r.readPlaylist(path, false); err != nil || len(p.entries) != n {
					b.Fatal(err)
				}
			}
		})
	}
}
