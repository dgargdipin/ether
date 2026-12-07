package signal

import (
	"image"
	"image/color"
)

// ImageAt samples the same random-access crisp generator used by live playout.
func ImageAt(w, h int, seed, tick int64) *image.RGBA {
	ew, eh := (w+1)&^1, (h+1)&^1
	video := make([]byte, ew*eh*3/2)
	StaticVideo(video, ew, eh, seed, tick)
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			dst.SetRGBA(x, y, StaticPixel(video, ew, eh, x, y))
		}
	}
	return dst
}

// StaticPixel converts one pixel of the planar YUV420 output of StaticVideo.
func StaticPixel(video []byte, w, h, x, y int) color.RGBA {
	i := y/2*(w/2) + x/2
	yy := int(video[y*w+x]) - 16
	u := int(video[w*h+i]) - 128
	v := int(video[w*h*5/4+i]) - 128
	q := func(n int) byte { return byte(max(0, min(255, (n+128)>>8))) }
	return color.RGBA{R: q(298*yy + 459*v), G: q(298*yy - 55*u - 136*v), B: q(298*yy + 541*u), A: 255}
}
