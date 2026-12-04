package stream

import (
	"slices"
	"testing"
)

func TestBuildFFmpegArgsMapsOneAudioTrack(t *testing.T) {
	cfg := encoderConfig{FPS: 24, OutWidth: 1920, OutHeight: 1080, BitrateKbps: 6000}
	cfg.PartDuration = 250_000_000
	const clip = "http://127.0.0.1/clip.m2ts"
	for _, tc := range []struct {
		name    string
		v       videoSpec
		maps    []string
		silence bool
		apad    bool
	}{
		{name: "overlay only", v: videoSpec{}, maps: []string{"0:v", "1:a"}, silence: true},
		{name: "clip with audio", v: videoSpec{URL: clip, Audio: true}, maps: []string{"[v]", "0:a:0"}, apad: true},
		{name: "clip without audio", v: videoSpec{URL: clip}, maps: []string{"[v]", "2:a"}, silence: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := buildFFmpegArgs(cfg, "", 1920, 1080, tc.v)
			var maps []string
			for i, a := range args {
				if a == "-map" && i+1 < len(args) {
					maps = append(maps, args[i+1])
				}
			}
			if !slices.Equal(maps, tc.maps) {
				t.Fatalf("maps = %q, want %q: one video and exactly one audio track", maps, tc.maps)
			}
			if got := slices.Contains(args, silentAudioSource); got != tc.silence {
				t.Errorf("silent audio input present = %v, want %v", got, tc.silence)
			}
			if got := slices.Contains(args, "apad"); got != tc.apad {
				t.Errorf("clip audio padded = %v, want %v", got, tc.apad)
			}
			// -an drops the audio track; -shortest held the first fragment
			// back for up to 10 s; +nobuffer threw away the probed start of
			// the clip.
			for _, bad := range []string{"-an", "-shortest", "+nobuffer+genpts"} {
				if slices.Contains(args, bad) {
					t.Errorf("args contain %s", bad)
				}
			}
		})
	}
}
