package core

import (
	"strconv"
	"strings"
)

// DisplayVideoSize returns square-pixel dimensions from the coded size and sample aspect ratio.
func DisplayVideoSize(v *StreamInfo) (int, int) {
	if v == nil || v.Width <= 0 || v.Height <= 0 {
		return 0, 0
	}
	if n, d, ok := strings.Cut(v.SampleAspectRatio, ":"); ok {
		num, _ := strconv.Atoi(n)
		den, _ := strconv.Atoi(d)
		if num > 0 && den > 0 {
			// Reduce before multiplying, as in the encoder's picture metadata.
			a, b := num, den
			for b != 0 {
				a, b = b, a%b
			}
			num, den = num/a, den/a
			return (v.Width*num + den/2) / den, v.Height
		}
	}
	return v.Width, v.Height
}

// VideoOutputGeometry reports the encoder's square-pixel dimensions at a height cap.
func VideoOutputGeometry(video *StreamInfo, maxHeight int) (int, int) {
	width, height := DisplayVideoSize(video)
	if width <= 0 || height <= 0 {
		return 0, 0
	}
	return ScaleOutputSize(width, height, maxHeight)
}

// ScaleOutputSize scales (w,h) to height maxH, keeping aspect and even sizes.
func ScaleOutputSize(w, h, maxH int) (int, int) {
	if w <= 0 || h <= 0 {
		if maxH > 0 {
			return evenOutputSize(maxH * 16 / 9), evenOutputSize(maxH)
		}
		return 0, 0
	}
	if maxH <= 0 || maxH >= h {
		return evenOutputSize(w), evenOutputSize(h)
	}
	nw := int(float64(w)*float64(maxH)/float64(h) + 0.5)
	return evenOutputSize(nw), evenOutputSize(maxH)
}

func evenOutputSize(n int) int {
	if n%2 != 0 {
		n--
	}
	if n < 2 {
		n = 2
	}
	return n
}
