package render

// DisplayForAspect maps a video aspect plus the player's permitted-display
// mode to the PCI button-group display type. videoWide is the IFO video
// attribute (16:9 source); tvWide says the display surface is 16:9;
// letterboxOK/panScanOK are the IFO permitted-display flags for 4:3 TVs.
func DisplayForAspect(videoWide, tvWide, letterboxOK, panScanOK bool) DisplayType {
	if !videoWide {
		return Display43Only
	}
	if tvWide {
		return DisplayWide
	}
	if panScanOK && !letterboxOK {
		return DisplayPanScan
	}
	return DisplayLetterbox
}

// MapRectToDisplay converts a rect from disc (source) coordinates into the
// coordinate space a 4:3 display shows for a 16:9 source. For DisplayWide and
// Display43Only it is the identity. Letterbox scales the height by 3/4 and
// centres vertically; pan-scan crops the centre 75% of the width (a zero
// panOffset centres; authored pan-scan vectors in the video stream can shift
// it, which the VM does not track in v1). The scene contract keeps buttons in
// disc coordinates, so this is for pointer hit-testing against a displayed
// (letterboxed/panned) frame and for choosing subpicture variants.
func MapRectToDisplay(r Rect, mode DisplayType, frameW, frameH int) Rect {
	switch mode {
	case DisplayLetterbox:
		scale := 3.0 / 4.0
		yOff := int(float64(frameH) * (1 - scale) / 2)
		return Rect{
			X:      r.X,
			Y:      yOff + int(float64(r.Y)*scale),
			Width:  r.Width,
			Height: int(float64(r.Height) * scale),
		}
	case DisplayPanScan:
		cropW := frameW * 3 / 4
		xOff := (frameW - cropW) / 2
		scale := float64(frameW) / float64(cropW)
		return Rect{
			X:      int(float64(r.X-xOff) * scale),
			Y:      r.Y,
			Width:  int(float64(r.Width) * scale),
			Height: r.Height,
		}
	default:
		return r
	}
}
