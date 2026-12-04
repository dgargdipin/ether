package transcode

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPruneKeepsTheCurrentRunsLead(t *testing.T) {
	const playhead = 30
	s := &Session{
		m:         &Manager{opts: options{maxAhead: 24 * time.Second, keepBehind: 8 * time.Second}},
		dir:       t.TempDir(),
		container: ContainerFMP4,
		segDur:    4 * time.Second,
		total:     200,
		rungs:     []rung{{id: "base"}, {id: "previous"}},
		done:      []map[int]bool{{}, {}},
	}
	s.lastReq = playhead
	farAhead := 2*s.aheadLimit() + 8
	ceiling := playhead + 2*farAhead
	s.cur = &run{startSeg: playhead, maxDone: ceiling + 1, produced: 2*farAhead + 2, paused: true}
	cases := []struct {
		name  string
		track int
		seg   int
		keep  bool
	}{
		{"behind playhead", 0, playhead - 3, false},
		{"within ordinary window", 0, playhead + farAhead, true},
		{"within current run lead", 0, playhead + farAhead + 1, true},
		{"at lead ceiling", 0, ceiling, true},
		{"beyond lead ceiling", 0, ceiling + 1, false},
		{"past window on another track", 1, playhead + farAhead + 1, false},
	}
	for _, tc := range cases {
		path := s.trackSegPath(tc.track, tc.seg)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("segment"), 0o600); err != nil {
			t.Fatal(err)
		}
		s.done[tc.track][tc.seg] = true
	}
	s.pruneLocked()
	for _, tc := range cases {
		if marked := s.done[tc.track][tc.seg]; marked != tc.keep {
			t.Errorf("%s: marked done = %v, want %v", tc.name, marked, tc.keep)
		}
		_, err := os.Stat(s.trackSegPath(tc.track, tc.seg))
		if (tc.keep && err != nil) || (!tc.keep && !errors.Is(err, os.ErrNotExist)) {
			t.Errorf("%s: stat err = %v, want file present = %v", tc.name, err, tc.keep)
		}
	}
}
