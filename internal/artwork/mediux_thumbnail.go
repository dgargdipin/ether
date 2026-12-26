package artwork

import (
	"encoding/binary"
	"regexp"
)

const maxMediUXThumbnailBytes = 512 << 10

var mediuxThumbnailPath = regexp.MustCompile(`^/assets/(?:w300|placeholder)/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.avif$`)
var mediuxOriginalAVIFPath = regexp.MustCompile(`^/assets/original/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.avif$`)

var mediuxThumbnailPolicy = imageFetchPolicy{
	maxBytes:    maxMediUXThumbnailBytes,
	contentType: mediuxThumbnailType,
}

var mediuxOriginalAVIFPolicy = imageFetchPolicy{
	maxBytes: maxImageBytes,
	contentType: func(data []byte) string {
		return mediuxAVIFType(data, maxImageBytes, 16384, 40_000_000)
	},
}

func mediuxThumbnailType(data []byte) string {
	return mediuxAVIFType(data, maxMediUXThumbnailBytes, 2048, 2048*2048)
}

// Validate the bounded still-AVIF container and dimensions without decoding.
func mediuxAVIFType(data []byte, maxBytes int, maxDimension uint32, maxPixels uint64) string {
	if len(data) > maxBytes {
		return ""
	}
	var ftyp, spatial, media bool
	if !visitAVIFBoxes(data, func(kind string, box []byte) bool {
		switch kind {
		case "ftyp":
			if ftyp || len(box) < 8 || len(box) > 256 || len(box)%4 != 0 || string(box[:4]) == "avis" {
				return false
			}
			ftyp = string(box[:4]) == "avif"
			for i := 8; i < len(box) && !ftyp; i += 4 {
				ftyp = string(box[i:i+4]) == "avif"
			}
			return ftyp
		case "meta":
			if len(box) < 4 {
				return false
			}
			return visitAVIFBoxes(box[4:], func(kind string, box []byte) bool {
				switch kind {
				case "idat":
					media = media || len(box) > 0
				case "iprp":
					return visitAVIFBoxes(box, func(kind string, box []byte) bool {
						if kind != "ipco" {
							return true
						}
						return visitAVIFBoxes(box, func(kind string, box []byte) bool {
							if kind != "ispe" {
								return true
							}
							if len(box) != 12 {
								return false
							}
							w, h := binary.BigEndian.Uint32(box[4:]), binary.BigEndian.Uint32(box[8:])
							spatial = true
							return w > 0 && w <= maxDimension && h > 0 && h <= maxDimension && uint64(w)*uint64(h) <= maxPixels
						})
					})
				}
				return true
			})
		case "mdat":
			media = media || len(box) > 0
		}
		return true
	}) || !ftyp || !spatial || !media {
		return ""
	}
	return "image/avif"
}

func visitAVIFBoxes(data []byte, visit func(string, []byte) bool) bool {
	for len(data) != 0 {
		if len(data) < 8 {
			return false
		}
		size, header := uint64(binary.BigEndian.Uint32(data)), uint64(8)
		switch size {
		case 0:
			size = uint64(len(data))
		case 1:
			if len(data) < 16 {
				return false
			}
			size, header = binary.BigEndian.Uint64(data[8:]), 16
		}
		if size < header || size > uint64(len(data)) || !visit(string(data[4:8]), data[header:size]) {
			return false
		}
		data = data[size:]
	}
	return true
}
