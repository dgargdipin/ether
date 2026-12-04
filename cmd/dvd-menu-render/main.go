// dvd-menu-render renders one DVD menu cell from a decrypted VOB file to a
// PNG sprite atlas plus scene.json, for visual checks of the DM3 renderer.
//
// Usage:
//
//	dvd-menu-render -out dir [-start N -end M] [-pal] [-wide] [-stream N] [-still] VIDEO_TS.VOB
//
// Start/end are byte offsets of the menu cell (default: whole file). The PGC
// palette is not in the VOB; pass -clut as 16 comma-separated hex YCrCb
// triplets (e.g. from the IFO via DM2 tooling), or a default greyscale-ramp
// palette is used so shapes stay visible.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/disc/dvd/render"
)

func main() {
	out := flag.String("out", ".", "output directory")
	start := flag.Int64("start", 0, "cell start byte offset")
	end := flag.Int64("end", 0, "cell end byte offset (0 = file size)")
	pal := flag.Bool("pal", false, "PAL 720x576 (default NTSC 720x480)")
	wide := flag.Bool("wide", false, "16:9 aspect")
	stream := flag.Int("stream", -1, "subpicture stream number (-1 = auto)")
	clut := flag.String("clut", "", "16 YCrCb hex triplets, comma-separated")
	still := flag.Bool("still", false, "also extract a background still via ffmpeg")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: dvd-menu-render [flags] FILE.VOB")
		os.Exit(2)
	}
	if err := run(flag.Arg(0), *out, *start, *end, *pal, *wide, *stream, *clut, *still); err != nil {
		fmt.Fprintln(os.Stderr, "dvd-menu-render:", err)
		os.Exit(1)
	}
}

func run(path, outDir string, start, end int64, pal, wide bool, stream int, clutStr string, still bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if end == 0 || end > st.Size() {
		end = st.Size()
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	assets := 0
	store := func(_ string, data []byte) (string, error) {
		assets++
		name := fmt.Sprintf("atlas-%d.png", assets)
		return name, os.WriteFile(filepath.Join(outDir, name), data, 0o644)
	}
	height := 480
	if pal {
		height = 576
	}
	aspect := "4:3"
	display := render.Display43Only
	if wide {
		aspect = "16:9"
		display = render.DisplayWide
	}
	palette, err := parseCLUT(clutStr)
	if err != nil {
		return err
	}
	var bg *disc.MenuBackground
	if still {
		pngBytes, err := render.ExtractStillPNG(context.Background(), f, start, end, "")
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(outDir, "background.png"), pngBytes, 0o644); err != nil {
			return err
		}
		bg = render.StillBackground("background.png")
	}
	rm, err := render.RenderMenuCell(render.MenuCellInput{
		Source: f, Start: start, End: end, SubpictureStream: stream,
		Palette: palette, Width: 720, Height: height, Aspect: aspect,
		Display: display, Background: bg, Assets: store,
	})
	if err != nil {
		return err
	}
	summary := map[string]any{
		"scene": rm.Scene, "backgroundRange": rm.Background,
		"vobus": len(rm.VOBUs), "buttons": rm.PCI.Highlight.ButtonCount,
	}
	enc, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "scene.json"), enc, 0o644); err != nil {
		return err
	}
	fmt.Printf("vobus=%d buttons=%d layers=%d still=%v duration=%.2fs -> %s\n",
		len(rm.VOBUs), len(rm.Scene.Buttons), len(rm.Scene.Layers),
		rm.Background.Still, rm.Background.DurationSeconds, outDir)
	return nil
}

func parseCLUT(s string) (render.Palette, error) {
	var p render.Palette
	if s == "" {
		for i := range p {
			p[i] = render.YUV{Y: uint8(16 + i*14), Cr: 128, Cb: 128}
		}
		p[1] = render.YUV{Y: 81, Cr: 240, Cb: 90}
		p[2] = render.YUV{Y: 145, Cr: 54, Cb: 34}
		p[3] = render.YUV{Y: 41, Cr: 110, Cb: 240}
		return p, nil
	}
	parts := strings.Split(s, ",")
	if len(parts) != 16 {
		return p, fmt.Errorf("-clut needs 16 triplets")
	}
	for i, part := range parts {
		v, err := strconv.ParseUint(strings.TrimSpace(part), 0, 32)
		if err != nil {
			return p, err
		}
		p[i] = render.YUV{Y: uint8(v >> 16), Cr: uint8(v >> 8), Cb: uint8(v)}
	}
	return p, nil
}
