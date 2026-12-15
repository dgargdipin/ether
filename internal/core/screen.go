package core

// ScreenSize is a display's physical pixel size.
type ScreenSize struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// ReleaseCeiling is the largest standard release class that fits this display.
// UHD displays leave release selection to the existing quality policy.
func (s ScreenSize) ReleaseCeiling() int {
	if s.Width <= 0 || s.Height <= 0 || s.Width >= 3840 || s.Height >= 2160 {
		return 0
	}
	for _, height := range [...]int{1080, 720, 576, 480, 360, 240} {
		if s.Height >= height {
			return height
		}
	}
	return 0
}
