package signal

import (
	"image/color"
)

// StaticPixel converts one pixel of the planar YUV420 output of StaticVideo.
func StaticPixel(video []byte, w, h, x, y int) color.RGBA {
	i := y/2*(w/2) + x/2
	yy := int(video[y*w+x]) - 16
	u := int(video[w*h+i]) - 128
	v := int(video[w*h*5/4+i]) - 128
	q := func(n int) byte { return byte(max(0, min(255, (n+128)>>8))) }
	return color.RGBA{R: q(298*yy + 459*v), G: q(298*yy - 55*u - 136*v), B: q(298*yy + 541*u), A: 255}
}
