package transcode

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

const textSubtitleWindow = 12 * time.Second

func canProbeSubRipWindow(info core.MediaInfo, track *core.StreamInfo) bool {
	return info.Container == "mkv" && track != nil && (track.Codec == "subrip" || track.Codec == "srt")
}

// Align extraction by title time so neighboring requests can join a read.
// Include preroll for dialogue spanning the leading segment boundary.
func (s *Session) readTextSubtitleWindow(ctx context.Context, input runSpec, lease core.EncoderInputLease, dir string, index int, from, to, duration time.Duration) ([]subtitles.Cue, error) {
	start := from.Truncate(textSubtitleWindow)
	end := (to + textSubtitleWindow - 1).Truncate(textSubtitleWindow)
	if duration > 0 {
		end = min(end, duration)
	}
	seek := max(0, start-textSubtitleWindow)
	key := fmt.Sprintf("hls-text-window\x00%s\x00%d\x00%d", dir, seek, end)

	// Cancel both a running extraction and a request joining another
	// session's extraction when this playback is retired.
	if s.encoder != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			select {
			case <-s.encoder.cancel:
				cancel()
			case <-ctx.Done():
			}
		}()
		defer func() {
			cancel()
			<-stopped
		}()
	}

	raw, err := s.m.subtitles.extract(ctx, key, func(ctx context.Context, buf *bytes.Buffer) error {
		work, err := s.encoder.reserve(1)
		if err != nil {
			return err
		}
		defer work[0].finish()

		select {
		case s.m.subtitleSlots() <- struct{}{}:
			defer func() { <-s.m.subtitleSlots() }()
		case <-ctx.Done():
			return ctx.Err()
		}
		input.Input = backgroundReadURL(input.Input)
		input.InputScopeHeaders, err = encoderScopeHeaders(lease, input.Input)
		if err != nil {
			return err
		}

		track := findStream(input.Info, index, "subtitle")
		if canProbeSubRipWindow(input.Info, track) {
			cues, err := s.m.probeSubRipWindow(ctx, input, index, seek, end)
			if err == nil {
				buf.WriteByte(1)
				return json.NewEncoder(buf).Encode(cues)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}

		args := []string{"-hide_banner", "-nostdin", "-v", "error", "-xerror", "-copyts", "-start_at_zero"}
		args = append(args, inputSafetyArgs(input.Input, false)...)
		args = append(args, httpInputArgs(input.Input, false)...)
		args = appendInputHeaders(args, input.commandHeaders())
		args = append(args, "-ss", subtitleWindowSeconds(seek), "-t", subtitleWindowSeconds(end-seek),
			"-i", input.Input, "-map", fmt.Sprintf("0:%d", index), "-to", subtitleWindowSeconds(end),
			"-c:s", "ass", "-f", "ass", "-ignore_readorder", "1", "-avoid_negative_ts", "disabled", "pipe:1")
		// A successful window with no cues is still complete and cacheable.
		buf.WriteByte(0)
		var stderr tailWriter
		err = s.m.runSubtitleStream(ctx, args, &boundedImageSubtitle{buf: buf}, &stderr)
		return redactScopedCommandError(err, input)
	})
	if err != nil {
		return nil, err
	}
	if raw[0] == 1 {
		var cues []subtitles.Cue
		err := json.Unmarshal(raw[1:], &cues)
		return cues, err
	}
	track := findStream(input.Info, index, "subtitle")
	decoder := subtitles.ASSDecoder{Styled: track != nil && assCodec(track.Codec)}
	var cues []subtitles.Cue
	for line := range strings.SplitSeq(string(raw[1:]), "\n") {
		if cue, ok := decoder.Line(line); ok {
			cues = append(cues, cue)
		}
	}
	if !decoder.HasFormat() {
		return nil, errors.New("subtitle extraction omitted the track")
	}
	return cues, nil
}

// FFprobe checks an interval's end only against selected packets. First
// locate the subtitle packets using every stream as a clock, then read
// just that many subtitle payloads, without searching for a later cue.
func (m *Manager) probeSubRipWindow(ctx context.Context, input runSpec, index int, seek, end time.Duration) ([]subtitles.Cue, error) {
	var origin time.Duration
	if input.Info.FormatStartTime != nil {
		origin = *input.Info.FormatStartTime
	}
	// Read a little beyond the requested end for interleaved/reordered packets.
	const padding = 2 * time.Second
	if origin > time.Duration(1<<63-1)-end-padding {
		return nil, errors.New("subtitle interval overflows")
	}
	var startPoint string
	if seek > 0 && seek+origin > 0 {
		startPoint = subtitleWindowSeconds(seek + origin)
	}
	type packet struct {
		Index    int    `json:"stream_index"`
		PTS      string `json:"pts_time"`
		Duration string `json:"duration_time"`
		Size     int    `json:"size,string"`
		Pos      string `json:"pos"`
	}
	type result struct {
		Packets []packet
		Streams []struct {
			Index int
			Codec string `json:"codec_name"`
		}
		Format struct {
			Start string `json:"start_time"`
		}
	}
	probeArgs := func(args []string) []string {
		args = append(args, "-probesize", "5000000", "-analyzeduration", "2000000")
		args = append(args, inputSafetyArgs(input.Input, false)...)
		args = append(args, httpInputArgs(input.Input, false)...)
		args = appendInputHeaders(args, input.commandHeaders())
		return append(args, "-i", input.Input)
	}
	const packetFields = "packet=stream_index,pts_time,duration_time,size,pos"
	args := probeArgs([]string{"-v", "error", "-of", "json=compact=1",
		"-read_intervals", startPoint + "%" + subtitleWindowSeconds(end+origin+padding),
		"-show_entries", packetFields + ":stream=index,codec_name:format=start_time"})
	var timing result
	var stdout bytes.Buffer
	var stderr tailWriter
	if err := m.runner.Run(ctx, Command{Path: m.currentHardware().ffprobe, Args: args, Stdout: &boundedImageSubtitle{buf: &stdout}, Stderr: &stderr}); err != nil {
		return nil, err
	}
	if stderr.String() != "" {
		return nil, errors.New("subtitle probe reported an input error")
	}
	err := json.Unmarshal(stdout.Bytes(), &timing)
	if err != nil {
		return nil, err
	}
	found := false
	for _, stream := range timing.Streams {
		found = found || stream.Index == index && stream.Codec == "subrip"
	}
	if !found {
		return nil, errors.New("SubRip stream missing from subtitle probe")
	}
	actualOrigin := parseSignedSeconds(timing.Format.Start)
	if actualOrigin == nil || *actualOrigin != origin {
		if actualOrigin != nil && input.Info.FormatStartTime == nil {
			input.Info.FormatStartTime = actualOrigin
			return m.probeSubRipWindow(ctx, input, index, seek, end)
		}
		return nil, errors.New("subtitle probe clock origin changed")
	}
	var expected []packet
	for _, pkt := range timing.Packets {
		if pkt.Index == index {
			expected = append(expected, pkt)
		}
	}
	if len(expected) == 0 {
		return nil, nil
	}
	// With video excluded, Matroska may seek to an earlier subtitle cue.
	// Start at the first packet proved by the timing pass, and tolerate
	// earlier packets only until we reach its byte position.
	payloadStart := startPoint
	if first := parseSignedSeconds(expected[0].PTS); first != nil && *first > 0 {
		payloadStart = expected[0].PTS
	}
	firstPos, _ := strconv.ParseInt(expected[0].Pos, 10, 64)
	args = probeArgs([]string{"-v", "error", "-of", "csv=p=0", "-select_streams", strconv.Itoa(index),
		"-show_data", "-show_entries", packetFields + ",data",
		"-read_intervals", payloadStart + "%" + subtitleWindowSeconds(end+origin+padding)})

	// Consume flushed rows and stop after the last expected packet. Even
	// FFprobe's packet count limit would read one more selected packet.
	payloadCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	rows := csv.NewReader(io.LimitReader(reader, subtitleEntryMax))
	rows.FieldsPerRecord = 6
	done := make(chan error, 1)
	stderr = tailWriter{}
	go func() {
		err := m.runner.Run(payloadCtx, Command{Path: m.currentHardware().ffprobe, Args: args, Stdout: writer, Stderr: &stderr})
		writer.CloseWithError(err)
		done <- err
	}()
	readPackets := func() ([]subtitles.Cue, error) {
		var cues []subtitles.Cue
		for i := 0; i < len(expected); {
			want := expected[i]
			row, err := rows.Read()
			if err != nil {
				return nil, err
			}
			if i == 0 {
				pos, err := strconv.ParseInt(row[4], 10, 64)
				if err == nil && pos >= 0 && pos < firstPos {
					continue
				}
			}
			if row[0] != strconv.Itoa(want.Index) || row[1] != want.PTS || row[2] != want.Duration ||
				row[3] != strconv.Itoa(want.Size) || row[4] != want.Pos {
				return nil, errors.New("subtitle packet changed between reads")
			}
			i++
			start := parseSignedSeconds(want.PTS)
			duration := parseSignedSeconds(want.Duration)
			if start == nil || duration == nil || *duration <= 0 {
				return nil, errors.New("subtitle packet has no usable timing")
			}
			at := *start - origin
			if at >= end || at+*duration <= seek {
				continue
			}
			raw := probeExtradata(row[5])
			if len(raw) != want.Size {
				return nil, errors.New("subtitle packet payload is incomplete")
			}
			body := strings.TrimSpace(subtitles.CleanCueText(strings.ReplaceAll(string(raw), "\r\n", "\n")))
			if body != "" {
				cues = append(cues, subtitles.Cue{Start: at, End: at + *duration, Text: body})
			}
		}
		return cues, nil
	}
	cues, err := readPackets()
	cancel()
	reader.Close()
	runErr := <-done
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if (runErr != nil && !errors.Is(runErr, context.Canceled)) || stderr.String() != "" {
		return nil, errors.Join(errors.New("subtitle payload probe failed"), runErr)
	}
	return cues, nil
}
