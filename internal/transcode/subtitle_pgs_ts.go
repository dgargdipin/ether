package transcode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// MPEG-TS needs a continuous clock to stop demuxing in a sparse subtitle gap.
// FFprobe checks the interval against packets from all streams. Its packet
// positions let us read just the selected PGS payloads from the same source.
func (m *Manager) transportPGSWindow(ctx context.Context, input string, src io.ReaderAt, trackIndex int, seek, end, origin time.Duration, stderr *tailWriter) ([]byte, error) {
	// Discover the actual format origin with all streams present. Selecting
	// just PGS can make FFmpeg use the first subtitle cue as time zero.
	// The session already knows the timeline origin. FFprobe still needs
	// stream discovery to identify the PGS track, but it does not need to
	// scan the tail to estimate the duration of every sparse stream.
	args := []string{"-v", "error", "-f", "mpegts", "-skip_estimate_duration_from_pts", "1",
		"-show_entries", "packet=stream_index,pts,dts,pos,size:stream=index,codec_name:format=start_time", "-of", "json=compact=1"}
	args = append(args, inputSafetyArgs(input, false)...)
	if isNetworkURL(input) {
		// Bounded ranges leave room for a seek while the old range closes.
		args = append(args, "-initial_request_size", "262144", "-request_size", strconv.Itoa(core.SubtitleWindowRangeSize), "-multiple_requests", "1")
	}
	// Read past the window boundary to allow for interleaved and reordered
	// packets. Only the requested subtitle timestamps are sent to the client.
	padding := 2 * time.Second
	if origin > time.Duration(1<<63-1)-end-padding {
		return nil, errors.New("transport subtitle interval overflows")
	}
	stop := end + origin + padding
	interval := "%" + subtitleWindowSeconds(stop)
	if seek > padding {
		interval = subtitleWindowSeconds(seek-padding+origin) + interval
	}
	args = append(args, "-read_intervals", interval, "-i", input)

	var metadata bytes.Buffer
	if err := m.runner.Run(ctx, Command{Path: m.currentHardware().ffprobe, Args: args, Stdout: &boundedImageSubtitle{buf: &metadata}, Stderr: stderr}); err != nil {
		return nil, fmt.Errorf("probe subtitle packets: %w", err)
	}
	if stderr.String() != "" {
		return nil, errors.New("probe subtitle packets reported an input error")
	}

	var result struct {
		Packets []struct {
			Index int    `json:"stream_index"`
			PTS   *int64 `json:"pts"`
			DTS   *int64 `json:"dts"`
			Pos   string `json:"pos"`
			Size  int    `json:"size,string"`
		}
		Streams []struct {
			Index int    `json:"index"`
			Codec string `json:"codec_name"`
		}
		Format struct {
			Start string `json:"start_time"`
		}
	}
	if err := json.Unmarshal(metadata.Bytes(), &result); err != nil {
		return nil, err
	}
	found := false
	for _, stream := range result.Streams {
		found = found || (stream.Index == trackIndex && stream.Codec == "hdmv_pgs_subtitle")
	}
	if !found {
		return nil, errors.New("PGS stream missing from transport probe")
	}
	probeOrigin, err := time.ParseDuration(result.Format.Start + "s")
	if err != nil || probeOrigin != origin {
		return nil, errors.New("transport subtitle clock origin unavailable")
	}
	var head [388 + 1]byte
	if _, err := src.ReadAt(head[:], 0); err != nil {
		return nil, err
	}
	packetSize, syncByte := 188, 0
	switch {
	case head[4] == 0x47 && head[196] == 0x47 && head[388] == 0x47:
		packetSize, syncByte = 192, 4
	case head[0] == 0x47 && head[188] == 0x47 && head[376] == 0x47:
	default:
		return nil, errors.New("unsupported transport packet layout")
	}

	originTicks := subtitleClockTicks(origin)
	firstTick, endTick := subtitleClockTicks(seek), subtitleClockTicks(end)
	var sup bytes.Buffer
	for _, packet := range result.Packets {
		if packet.Index != trackIndex {
			continue
		}
		if packet.PTS == nil {
			return nil, errors.New("transport subtitle packet has no timestamp")
		}
		pts := *packet.PTS - originTicks
		if pts < firstTick || pts >= endTick {
			continue
		}
		pos, err := strconv.ParseInt(packet.Pos, 10, 64)
		if err != nil || pos < 0 || packet.Size <= 0 || packet.Size > 65535 {
			return nil, errors.New("invalid PGS packet location")
		}
		raw, err := readTransportPGSPayload(ctx, src, pos, packetSize, syncByte, packet.Size)
		if err != nil {
			return nil, err
		}
		var dts uint32
		if packet.DTS != nil {
			dts = uint32(*packet.DTS - originTicks)
		}
		if err := appendSUPSegments(&sup, raw, uint32(pts), dts); err != nil {
			return nil, err
		}
	}
	return sup.Bytes(), nil
}

func subtitleClockTicks(at time.Duration) int64 {
	return int64(at/time.Second)*90000 + int64(at%time.Second)*90000/int64(time.Second)
}

func readTransportPGSPayload(ctx context.Context, src io.ReaderAt, pos int64, packetSize, syncByte, size int) ([]byte, error) {
	// A PES can be split across TS packets with other tracks interleaved.
	// Bound the read even if the input is corrupt and its PID never returns.
	reader := io.NewSectionReader(src, pos, 2<<20)
	stream := bufio.NewReaderSize(reader, 4096)
	raw := make([]byte, 0, size)
	var packet [192]byte
	var pid int
	var continuity byte
	for first := true; len(raw) < size; first = false {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, err := io.ReadFull(stream, packet[:packetSize]); err != nil {
			return nil, err
		}
		ts := packet[syncByte:packetSize]
		if ts[0] != 0x47 {
			return nil, errors.New("lost transport packet alignment")
		}
		packetPID := int(ts[1]&0x1f)<<8 | int(ts[2])
		if first {
			pid = packetPID
		}
		if packetPID != pid || !first && ts[3]&0x10 == 0 {
			continue
		}
		seq := ts[3] & 0x0f
		start := ts[1]&0x40 != 0
		if start != first || !first && seq != (continuity+1)&0x0f || ts[1]&0x80 != 0 || ts[3]&0xd0 != 0x10 {
			return nil, errors.New("invalid transport subtitle packet sequence")
		}
		continuity = seq
		off := 4
		if ts[3]&0x20 != 0 {
			off += 1 + int(ts[4])
		}
		if off >= len(ts) {
			return nil, errors.New("invalid transport adaptation field")
		}
		body := ts[off:]
		if first {
			if len(body) < 9 || !bytes.Equal(body[:4], []byte{0, 0, 1, 0xbd}) || 9+int(body[8]) > len(body) {
				return nil, errors.New("invalid transport subtitle PES header")
			}
			body = body[9+int(body[8]):]
		}
		raw = append(raw, body[:min(len(body), size-len(raw))]...)
	}
	return raw, nil
}
