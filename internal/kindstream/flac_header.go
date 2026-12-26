package kindstream

import (
	"context"
	"encoding/binary"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ProbePluginFLAC verifies a plugin's duration hint against the selected
// file's STREAMINFO. It reads only the same prefix used to sniff range opens.
func ProbePluginFLAC(ctx context.Context, bs ByteSource, duration time.Duration) *core.MediaInfo {
	size := bs.Size()
	if duration <= 0 || size < 43 {
		return nil
	}
	mime := normalizeMIME(bs.MIME())
	if (mime == "" || mime == "application/octet-stream") && strings.EqualFold(filepath.Ext(bs.Name()), ".flac") {
		mime = "audio/flac"
	}
	if mime != "audio/flac" && mime != "audio/x-flac" {
		return nil
	}
	head := make([]byte, min(int64(probeHeadBytes), size))
	n, _ := (probeMetadataReader{bs: bs}).ReadMetadataAtContext(ctx, head, 0)
	return verifiedFLAC(core.PlayableSource{MIME: mime, Size: size, DurationSec: duration.Seconds()}, head[:n], size)
}

// verifiedFLAC uses the range open's existing prefix. Require declared facts
// and a self-contained header so the normal probe can handle unusual metadata
// (including cue sheets), missing facts and mismatches.
func verifiedFLAC(src core.PlayableSource, head []byte, size int64) *core.MediaInfo {
	if src.SizeApproximate || src.Size <= 0 || src.Size != size || !isFinitePositive(src.DurationSec) {
		return nil
	}
	declared := normalizeMIME(src.MIME)
	facts := src.MediaFacts
	switch declared {
	case "audio/flac", "audio/x-flac":
	case "", "application/octet-stream":
		if facts == nil || !strings.EqualFold(facts.Container, "flac") || !strings.EqualFold(facts.Codec, "flac") {
			return nil
		}
	default:
		return nil
	}
	if facts != nil && ((facts.Container != "" && !strings.EqualFold(facts.Container, "flac")) ||
		(facts.Codec != "" && !strings.EqualFold(facts.Codec, "flac"))) {
		return nil
	}
	if len(head) < 42 || string(head[:4]) != "fLaC" ||
		head[4]&0x7f != 0 || head[5] != 0 || head[6] != 0 || head[7] != 34 {
		return nil
	}
	minBlock := binary.BigEndian.Uint16(head[8:10])
	maxBlock := binary.BigEndian.Uint16(head[10:12])
	if minBlock < 16 || maxBlock < minBlock {
		return nil
	}
	packed := binary.BigEndian.Uint64(head[18:26])
	rate := int(packed >> 44)
	channels := int(packed>>41&7) + 1
	depth := int(packed>>36&31) + 1
	samples := int64(packed & ((1 << 36) - 1))
	if rate == 0 || rate > 655350 || depth < 4 || samples == 0 {
		return nil
	}
	seconds := float64(samples) / float64(rate)
	// Plugins may round a duration to the nearest second. Publish the sample
	// count's duration even when the hint matches within that rounding.
	if seconds >= float64(math.MaxInt64)/float64(time.Second) || math.Abs(seconds-src.DurationSec) > 0.5 {
		return nil
	}
	last, off := head[4]&0x80 != 0, 42
	for !last {
		if off+4 > len(head) {
			return nil
		}
		switch head[off] & 0x7f {
		case 1, 2, 3, 4, 6: // padding, application, seek table, comments, picture
		default:
			return nil
		}
		last = head[off]&0x80 != 0
		length := int(head[off+1])<<16 | int(head[off+2])<<8 | int(head[off+3])
		off += 4 + length
	}
	// The final block may extend past the sniff prefix, but there must
	// still be audio bytes after it.
	if int64(off) >= size {
		return nil
	}
	bitrate := math.Round(float64(size) * 8 / seconds / 1000)
	if bitrate < 1 || bitrate >= float64(math.MaxInt) {
		return nil
	}
	if facts != nil && ((facts.Channels != 0 && facts.Channels != channels) ||
		(facts.SampleRate != 0 && facts.SampleRate != rate) ||
		(facts.BitDepth != 0 && facts.BitDepth != depth) ||
		(facts.BitrateKbps != 0 && math.Abs(float64(facts.BitrateKbps)-bitrate) > 1)) {
		return nil
	}
	return &core.MediaInfo{
		Container:      "flac",
		Size:           size,
		FileSize:       size,
		Duration:       time.Duration(seconds * float64(time.Second)),
		BitrateKbps:    int(bitrate),
		ChaptersProbed: true,
		Streams: []core.StreamInfo{{
			Type: "audio", Codec: "flac", CodecLongName: "FLAC (Free Lossless Audio Codec)",
			Channels: channels, SampleRate: rate, BitDepth: depth, BitsPerRawSample: &depth,
			TimeBase: "1/" + strconv.Itoa(rate),
		}},
	}
}
