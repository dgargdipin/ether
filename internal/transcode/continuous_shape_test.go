package transcode

import (
	"path/filepath"
	"testing"
)

// A channel shows every programme in its own shape, with bars where needed.
func TestChannelDecoderKeepsTheFilmsShape(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection())
	for _, tc := range []struct {
		name, size       string
		rows, cols       int // black lines above and below, and at the sides
		sampleX, sampleY int
	}{
		{"wide", "scale=640:268,setsar=1", 92, 0, 320, 180},
		{"four by three", "scale=480:360,setsar=1", 0, 160, 320, 180},
		{"sixteen by nine", "scale=640:360,setsar=1", 0, 0, 320, 180},
		{"anamorphic", "scale=360:360,setsar=16/9", 0, 0, 320, 180},
	} {
		e.gen(t, tc.name+".mkv", 1, "-vf", tc.size+",drawbox=c=white:t=fill,format=yuv420p", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
		f := RawFormat{Width: 640, Height: 360, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
		d, err := e.m.StartDecoder(t.Context(), DecoderRequest{InputURL: filepath.Join(e.dir, tc.name+".mkv"), Format: f})
		if err != nil {
			t.Fatal(err)
		}
		frame, err := d.Next(t.Context())
		d.Close()
		if err != nil {
			t.Fatal(err)
		}
		rows, cols := 0, 0
		for y := range f.Height {
			if frame.Video[y*f.Width+tc.sampleX] < 40 {
				rows++
			}
		}
		for x := range f.Width {
			if frame.Video[tc.sampleY*f.Width+x] < 40 {
				cols++
			}
		}
		if rows != tc.rows || cols != tc.cols {
			t.Errorf("%s: %d black lines and %d black columns, want %d and %d", tc.name, rows, cols, tc.rows, tc.cols)
		}
	}
}
