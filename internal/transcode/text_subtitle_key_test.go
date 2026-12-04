package transcode

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// ASS cue windows stored before drawings were dropped hold vector path
// commands as text ("m 0 0 l 100 0"). They live across restarts, so ASS
// tracks read from a new key; other text tracks keep theirs.
func TestTextSubtitleDirSkipsCuesStoredWithASSDrawings(t *testing.T) {
	temp := t.TempDir()
	s := &Session{m: &Manager{tempDir: temp}, textSubtitleSource: "release", info: core.MediaInfo{Size: 1 << 30, Duration: 1440, Streams: []core.StreamInfo{
		{Index: 3, Type: "subtitle", Codec: "ass"},
		{Index: 4, Type: "subtitle", Codec: "subrip"},
		{Index: 5, Type: "subtitle", Codec: "ssa"},
	}}}
	v1 := func(index int, codec string) string {
		key := sha256.Sum256([]byte(fmt.Sprintf("v1\x00%s\x00%d\x00%d\x00%d\x00%s", "release", s.info.Size, s.info.Duration, index, codec)))
		return filepath.Join(temp, "subtitle-cues", hex.EncodeToString(key[:]))
	}
	if got := s.textSubtitleDir(3); got == v1(3, "ass") || got == "" {
		t.Errorf("ASS track reads the cue windows stored with drawings: %s", got)
	}
	if got := s.textSubtitleDir(5); got == v1(5, "ssa") || got == "" {
		t.Errorf("SSA track reads the cue windows stored with drawings: %s", got)
	}
	if got := s.textSubtitleDir(4); got != v1(4, "subrip") {
		t.Errorf("SubRip track lost its stored cue windows: %s", got)
	}
}
