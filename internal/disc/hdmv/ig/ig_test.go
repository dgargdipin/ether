package ig

import (
	"bytes"
	"encoding/binary"
	"image/png"
	"os"
	"testing"
)

func mustDemux(t *testing.T) *Stream {
	t.Helper()
	st, err := DemuxPID(bytes.NewReader(wrapM2TS(0x1400, 90000, syntheticPES())), 0x1400)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.DisplaySets) != 1 {
		t.Fatalf("display sets = %d", len(st.DisplaySets))
	}
	return st
}

func TestParseICS(t *testing.T) {
	ds := mustDemux(t).DisplaySets[0]
	if ds.Width != 1920 || ds.Height != 1080 || ds.CompositionNumber != 7 || ds.CompositionState != 2 {
		t.Fatalf("bad ICS header %+v", ds)
	}
	if ds.PTS != 90000 {
		t.Fatalf("PTS %d", ds.PTS)
	}
	if !ds.Popup() || ds.UserInterfaceModel != UIModelPopup || ds.StreamModel != 1 {
		t.Fatalf("popup/stream model wrong: %d/%d", ds.UserInterfaceModel, ds.StreamModel)
	}
	page := ds.Page(0)
	if page == nil || len(page.BOGs) != 1 {
		t.Fatal("page/BOG missing")
	}
	if !page.UOMask.Prohibits(UOPopupOff) {
		t.Fatal("UO mask popup_off bit not decoded")
	}
	if page.DefaultSelectedButtonIDRef != 1 || page.AnimationFrameRateCode != 2 {
		t.Fatalf("page defaults %d/%d", page.DefaultSelectedButtonIDRef, page.AnimationFrameRateCode)
	}
	bog := page.BOGs[0]
	if bog.DefaultValidButtonIDRef != 1 || len(bog.Buttons) != 2 {
		t.Fatalf("bog %+v", bog)
	}
	b1, b2 := bog.Buttons[0], bog.Buttons[1]
	if b1.ID != 1 || b1.Neighbours.Lower != 2 || b1.AutoAction {
		t.Fatalf("button1 %+v", b1)
	}
	if b1.Selected.StartObjectIDRef != 12 || b1.Selected.EndObjectIDRef != 13 || !b1.Selected.Repeat {
		t.Fatalf("selected state %+v", b1.Selected)
	}
	if len(b1.Commands) != 1 || b1.Commands[0][0] != 0x21 || b1.Commands[0][11] != 0x2A {
		t.Fatalf("commands %v", b1.Commands)
	}
	if !b2.AutoAction || b2.NumericSelectValue != 2 {
		t.Fatalf("button2 %+v", b2)
	}
	if len(ds.Objects) != 6 {
		t.Fatalf("objects %v", ds.Objects)
	}
	// Fragmented ODS (obj 10) decoded to full bitmap.
	o := ds.Objects[10]
	if err := o.Decode(); err != nil {
		t.Fatal(err)
	}
	if len(o.Pixels) != 120*40 || o.Pixels[0] != 3 || o.Pixels[121] != 4 {
		t.Fatalf("fragmented object pixels wrong: len=%d p0=%d p121=%d", len(o.Pixels), o.Pixels[0], o.Pixels[121])
	}
	pal := ds.PaletteFor(page)
	if pal == nil || pal.Entries[1].Cr != 255 {
		t.Fatalf("palette %+v", pal)
	}
}

func TestRenderPage(t *testing.T) {
	ds := mustDemux(t).DisplaySets[0]
	sounds, err := ParseSoundBDMV(syntheticSoundBDMV())
	if err != nil {
		t.Fatal(err)
	}
	var assets []string
	rp, err := RenderPage(ds, 0, RenderOptions{Sounds: sounds, Assets: func(ct string, data []byte) (string, error) {
		assets = append(assets, ct)
		return "asset://" + ct, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	sc := rp.Scene
	if !sc.Overlay || sc.Width != 1920 || sc.Focus != "b1" {
		t.Fatalf("scene %+v", sc)
	}
	if len(sc.Buttons) != 1 {
		t.Fatalf("visible buttons %d (BOG default only)", len(sc.Buttons))
	}
	b := sc.Buttons[0]
	if b.Rect.X != 200 || b.Rect.Y != 300 || b.Rect.Width != 120 || b.Rect.Height != 40 {
		t.Fatalf("button rect %+v", b.Rect)
	}
	if b.Neighbours.Down != "b2" || b.Neighbours.Up != "" {
		t.Fatalf("neighbours %+v", b.Neighbours)
	}
	if b.Selected == nil || len(b.Selected.Frames) != 2 || !b.Selected.Loop {
		t.Fatalf("selected sprite %+v", b.Selected)
	}
	if b.Selected.Frames[0].DurationMS != ds.AnimationFrameDurationMS(rp.Page) {
		t.Fatalf("anim duration %d vs %d", b.Selected.Frames[0].DurationMS, ds.AnimationFrameDurationMS(rp.Page))
	}
	if b.Normal == nil || b.Activated == nil {
		t.Fatal("missing normal/activated sprite")
	}
	if len(sc.Layers) != 1 || sc.Layers[0].Rect.X != 100 {
		t.Fatalf("layers %+v", sc.Layers)
	}
	if sc.Sounds["sound0"] == "" || sc.Sounds["sound1"] == "" {
		t.Fatalf("sounds %v", sc.Sounds)
	}
	if b.SelectSound != "sound0" || b.ActivateSound != "sound1" {
		t.Fatalf("button sounds %s/%s", b.SelectSound, b.ActivateSound)
	}
	// Atlas is a valid PNG with non-zero size.
	img, err := png.Decode(bytes.NewReader(rp.Atlases[0]))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() == 0 {
		t.Fatal("empty atlas")
	}
	// Enabled override shows button 2 instead.
	rp2, err := RenderPage(ds, 0, RenderOptions{EnabledButton: map[int]uint16{0: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rp2.Scene.Buttons) != 1 || rp2.Scene.Buttons[0].ID != "b2" || !rp2.Scene.Buttons[0].AutoActivate {
		t.Fatalf("enabled override %+v", rp2.Scene.Buttons)
	}
	// Composite preview is full frame.
	preview, err := RenderComposite(ds, 0, RenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pimg, err := png.Decode(bytes.NewReader(preview))
	if err != nil || pimg.Bounds().Dx() != 1920 || pimg.Bounds().Dy() != 1080 {
		t.Fatalf("preview %v %v", pimg, err)
	}
}

func TestSoundBDMV(t *testing.T) {
	sd, err := ParseSoundBDMV(syntheticSoundBDMV())
	if err != nil {
		t.Fatal(err)
	}
	if len(sd.Sounds) != 2 || sd.Sounds[0].Channels != 1 || sd.Sounds[0].SampleRate != 48000 {
		t.Fatalf("%+v", sd.Sounds)
	}
	wav := sd.WAV(0)
	if string(wav[0:4]) != "RIFF" || binary.LittleEndian.Uint32(wav[40:44]) != 12 {
		t.Fatalf("bad wav header %q", wav[:44])
	}
	if got := int16(binary.LittleEndian.Uint16(wav[46:48])); got != 1000 {
		t.Fatalf("sample = %d", got)
	}
	if sd.WAV(99) != nil {
		t.Fatal("out of range wav should be nil")
	}
}

func TestDemuxAnyIGPID(t *testing.T) {
	st, err := Demux(bytes.NewReader(wrapM2TS(0x1405, 0, syntheticPES())))
	if err != nil {
		t.Fatal(err)
	}
	if st.PID != 0x1405 {
		t.Fatalf("pid %x", st.PID)
	}
}

// TestDumpSample writes sample renders when IG_SAMPLE_DIR is set (not a gate).
func TestDumpSample(t *testing.T) {
	dir := os.Getenv("IG_SAMPLE_DIR")
	if dir == "" {
		t.Skip("IG_SAMPLE_DIR not set")
	}
	st := mustDemux(t)
	sounds, _ := ParseSoundBDMV(syntheticSoundBDMV())
	if err := os.WriteFile(dir+"/sample.m2ts", wrapM2TS(0x1400, 90000, syntheticPES()), 0o644); err != nil {
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(dir+"/sample.m2ts", wrapM2TS(0x1400, 90000, syntheticPES()), 0o644)
	}
	if err := DumpDisplaySet(dir, st.DisplaySets[0], sounds); err != nil {
		t.Fatal(err)
	}
}
