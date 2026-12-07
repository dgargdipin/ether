package releasepolicy

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func dualAudioInfo() core.MediaInfo {
	return core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Default: true},
		{Index: 1, Type: "audio", Codec: "eac3", Language: "eng", Default: true},
		{Index: 2, Type: "audio", Codec: "aac", Language: "ita"},
		{Index: 3, Type: "audio", Codec: "aac", Language: "jpn"},
	}}
}

func TestAudioStreamForLanguage(t *testing.T) {
	info := dualAudioInfo()
	if got := AudioStreamForLanguage(info, "italian"); got != 2 {
		t.Errorf("italian stream = %d, want 2", got)
	}
	if got := AudioPositionForLanguage(info, "italian"); got != 2 {
		t.Errorf("italian position = %d, want 2", got)
	}
	if got := AudioStreamForLanguage(info, "french"); got != -1 {
		t.Errorf("french stream = %d, want -1", got)
	}
	if got := AudioStreamForLanguage(info, ""); got != -1 {
		t.Errorf("empty language stream = %d, want -1", got)
	}
	// A commentary track in the language never beats the main track.
	commentary := true
	withCommentary := dualAudioInfo()
	withCommentary.Streams = append([]core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Default: true},
		{Index: 1, Type: "audio", Codec: "aac", Language: "ita", Commentary: &commentary},
	}, withCommentary.Streams[1:]...)
	if got := AudioStreamForLanguage(withCommentary, "italian"); got != 2 {
		t.Errorf("italian main stream = %d, want 2", got)
	}
}

func TestMarkDefaultAudioLanguage(t *testing.T) {
	info := dualAudioInfo()
	marked := MarkDefaultAudioLanguage(info, "italian")
	if marked.Streams[1].Default || !marked.Streams[2].Default || marked.Streams[3].Default {
		t.Fatalf("defaults = %+v, want only the Italian track", marked.Streams)
	}
	if !info.Streams[1].Default {
		t.Fatal("input probe was mutated")
	}
	unchanged := MarkDefaultAudioLanguage(info, "french")
	if !unchanged.Streams[1].Default {
		t.Fatal("no-match marking changed the defaults")
	}
}
