package overlays

import (
	"bytes"
	"image"
	"image/jpeg"
	"sync"
)

var posterJPEGPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// Go's RGBA encoder already writes 4:2:0 JPEG. Keep its quality and pixel
// conversion, and reuse the output buffer across cold renders. The cache
// owns a compact copy because its bytes can outlive this render.
func encodePosterJPEG(img *image.RGBA) ([]byte, error) {
	buf := posterJPEGPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= 256<<10 {
			posterJPEGPool.Put(buf)
		}
	}()
	if err := jpeg.Encode(buf, img, &jpeg.Options{Quality: 88}); err != nil {
		return nil, err
	}
	return bytes.Clone(buf.Bytes()), nil
}
