package transcode

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/subtext"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

// Bound preparation even if a source keeps sending bytes too slowly to
// finish a full-track scan. The encoder watchdog starts after preparation.
const burnSubtitleStageTimeout = 4 * time.Minute

func (s runSpec) embeddedTextBurn() *core.StreamInfo {
	if !s.Decision.BurnSubtitles || s.Decision.VideoCopy || s.Info.Video() == nil || !s.Features.hasFilter("subtitles") {
		return nil
	}
	sub := findStream(s.Info, s.Decision.SubtitleStream, "subtitle")
	if sub == nil || sub.External || IsImageSubtitle(sub.Codec) {
		return nil
	}
	return sub
}

// prepareTextBurn stages the full track on the title clock. Each restart can
// use it at any seek point without reopening the main input from libass.
func (m *Manager) prepareTextBurn(ctx context.Context, spec *runSpec, ffmpeg, dir, source string, readTimeout time.Duration, lease core.EncoderInputLease) error {
	sub := spec.embeddedTextBurn()
	if sub == nil {
		return nil
	}
	format, codec := "ass", "ass"
	switch core.SubtitleCodecName(sub.Codec) {
	case "ass":
		codec = "copy"
	case "subrip":
		format, codec = "srt", "copy"
	}
	if source == "" {
		// Keep opaque, generation-scoped inputs reusable by retries without
		// keeping credential-bearing URLs in the shared cache.
		identity := spec.Input + "\x00" + strings.Join(inputHeaderArgs(spec.InputHeaders), "\x00")
		if !isNetworkURL(spec.Input) {
			if st, err := os.Stat(spec.Input); err == nil {
				identity += fmt.Sprintf("\x00%d\x00%d", st.Size(), st.ModTime().UnixNano())
			}
		}
		source = fmt.Sprintf("burn:%x", sha256.Sum256([]byte(identity)))
	}
	key := subtitleCacheKey(source, sub.Codec, sub.Index)
	dir = filepath.Join(dir, fmt.Sprintf("burn-%x", sha256.Sum256([]byte(key))))
	path := filepath.Join(dir, "track."+format)
	for _, candidate := range []string{path, filepath.Join(dir, "track.ass")} {
		if _, err := os.Stat(candidate); err == nil {
			spec.setTextBurnPaths(candidate)
			return nil
		}
	}

	ctx, cancel := context.WithTimeout(WithSubtitleSource(ctx, source), burnSubtitleStageTimeout)
	defer cancel()
	var readCooldown func() error
	if scope, ok := lease.(interface{ SubtitleInputCooldown(string) func() error }); ok {
		readCooldown = scope.SubtitleInputCooldown(spec.Input)
	}
	cooldown := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if readCooldown != nil {
			return readCooldown()
		}
		return nil
	}
	var reader io.ReaderAt
	var size int64
	openSource := sync.OnceFunc(func() {
		reader, size = openBurnSubtitleSource(ctx, *spec)
	})
	defer func() {
		if f, ok := reader.(*os.File); ok {
			_ = f.Close()
		}
	}()
	data, err := m.extractSubtitleArtifact(ctx, sub.Index, sub.Codec, format, func(ctx context.Context) ([]byte, error) {
		if codec == "copy" && spec.Info.Container == ContainerMatroska {
			openSource()
			if reader != nil {
				indexed, err := indexedBurnSubtitle(ctx, reader, size, *sub, format)
				if err == nil {
					return indexed, nil
				}
			}
			if err := cooldown(); err != nil {
				return nil, err
			}
		}
		data, err := m.extractBurnSubtitle(ctx, *spec, ffmpeg, sub.Index, format, codec, readTimeout)
		if cause := cooldown(); cause != nil {
			return nil, cause
		}
		return data, err
	})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(data) == 0 {
		// A selected track may be empty. The SRT demuxer cannot open an
		// empty file, but a valid ASS header renders no cues.
		data = []byte(subtitles.ASSHeader)
		path = filepath.Join(dir, "track.ass")
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(filepath.Dir(dir), ".burn-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if format == "ass" && spec.Info.Container == ContainerMatroska {
		openSource()
		if err := m.stageBurnFonts(ctx, *spec, ffmpeg, staging, reader, size, data, cooldown); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(staging, filepath.Base(path)), data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(staging, dir); err != nil {
		if _, statErr := os.Stat(path); statErr != nil {
			return err
		}
	}
	spec.setTextBurnPaths(path)
	return nil
}

func (s *runSpec) setTextBurnPaths(path string) {
	s.TextBurnPath = path
	fonts := filepath.Join(filepath.Dir(path), "fonts")
	if _, err := os.Stat(fonts); err == nil {
		s.TextBurnFonts = fonts
	}
}

func indexedBurnSubtitle(ctx context.Context, src io.ReaderAt, size int64, sub core.StreamInfo, format string) ([]byte, error) {
	track, cues, err := readIndexedTextTrack(ctx, src, size, sub.Index, core.SubtitleCodecName(sub.Codec), true)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if format == "ass" {
		// Legacy SSA uses different event columns. Leave its muxing to FFmpeg.
		header := strings.TrimRight(string(track.private), "\r\n\x00")
		if !strings.Contains(strings.ToLower(header), "[v4+ styles]") ||
			!strings.Contains(strings.ToLower(header), "[events]") {
			return nil, errNoSubtitleIndex
		}
		out.WriteString(header + "\n")
		for _, cue := range cues {
			// ReadOrder,Layer,Style,Name,MarginL,MarginR,MarginV,Effect,Text.
			parts := strings.SplitN(strings.TrimRight(cue.Text, "\r\n\x00"), ",", 3)
			if len(parts) != 3 {
				return nil, errNoSubtitleIndex
			}
			fmt.Fprintf(&out, "Dialogue: %s,%s,%s,%s\n", parts[1], subtext.FormatASSTimestamp(cue.Start), subtext.FormatASSTimestamp(cue.End), parts[2])
		}
	} else {
		for i, cue := range cues {
			fmt.Fprintf(&out, "%d\n%s --> %s\n%s\n\n", i+1, burnSRTTime(cue.Start), burnSRTTime(cue.End), strings.TrimRight(cue.Text, "\r\n\x00"))
		}
	}
	if out.Len() > subtitleEntryMax {
		return nil, errNoSubtitleIndex
	}
	return out.Bytes(), nil
}

func burnSRTTime(at time.Duration) string {
	ms := max(0, at.Milliseconds())
	return fmt.Sprintf("%02d:%02d:%02d,%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
}

// Keep range reads on the exact same input authority as the encoder. The
// range client follows no redirects and aborts a response that ignores Range.
func openBurnSubtitleSource(ctx context.Context, spec runSpec) (io.ReaderAt, int64) {
	if !isNetworkURL(spec.Input) {
		f, err := os.Open(spec.Input)
		if err != nil {
			return nil, 0
		}
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() {
			_ = f.Close()
			return nil, 0
		}
		return f, st.Size()
	}
	r := burnSubtitleRange{ctx: ctx, input: spec.burnSubtitleInput(true), headers: spec.commandHeaders()}
	var first [1]byte
	size, _, err := r.read(ctx, first[:], 0)
	if err != nil {
		return nil, 0
	}
	r.size = size
	return r, size
}

func (s runSpec) burnSubtitleInput(background bool) string {
	if len(s.InputScopeHeaders) == 0 || !isPreviewLoopback(s.Input) {
		return s.Input
	}
	u, err := url.Parse(s.Input)
	if err != nil {
		return s.Input
	}
	q := u.Query()
	q.Set("subtitle", "1")
	if background {
		q.Set("background", "1")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

type burnSubtitleRange struct {
	ctx     context.Context
	input   string
	headers map[string]string
	size    int64
}

func (r burnSubtitleRange) ReadAt(p []byte, off int64) (int, error) {
	return r.ReadMetadataAtContext(r.ctx, p, off)
}

func (r burnSubtitleRange) ReadMetadataAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	_, n, err := r.read(ctx, p, off)
	return n, err
}

func (r burnSubtitleRange) read(ctx context.Context, p []byte, off int64) (int64, int, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.input, nil)
	if err != nil {
		return 0, 0, err
	}
	for k, value := range r.headers {
		req.Header.Set(k, value)
	}
	req.Header.Set("User-Agent", cmp.Or(req.Header.Get("User-Agent"), "Ether"))
	req.Header.Set("Accept-Encoding", "identity")
	end := off + int64(len(p)) - 1
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, end))
	resp, err := previewPacketClient.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	var first, last, size int64
	n, _ := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d", &first, &last, &size)
	if resp.StatusCode != http.StatusPartialContent || n != 3 || first != off || last != end || size <= last ||
		(r.size != 0 && size != r.size) {
		return 0, 0, errors.New("transcode: subtitle source did not return the requested range")
	}
	n, err = io.ReadFull(resp.Body, p)
	return size, n, err
}

func (m *Manager) stageBurnFonts(ctx context.Context, spec runSpec, ffmpeg, dir string, src io.ReaderAt, size int64, script []byte, cooldown func() error) error {
	var fonts []subtitles.FontAttachment
	err := errNoSubtitleIndex
	if src != nil {
		fonts, err = subtitles.ReadMKVFontAttachments(ctx, src, size, script)
	}
	fontDir := filepath.Join(dir, "fonts")
	if err == nil {
		if len(fonts) == 0 {
			return nil
		}
		if err := os.Mkdir(fontDir, 0o700); err != nil {
			return err
		}
		for _, font := range fonts {
			name := fmt.Sprintf("%d-%s", font.Index, font.Name)
			if err := os.WriteFile(filepath.Join(fontDir, name), font.Data, 0o600); err != nil {
				return err
			}
		}
		return nil
	}
	if err := cooldown(); err != nil {
		return err
	}
	// Non-range inputs still expose Matroska attachments during demuxer
	// startup. Dump only attachment streams to fixed names and stop without
	// processing any video or subtitle packets.
	if err := os.Mkdir(fontDir, 0o700); err != nil {
		return err
	}
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-y"}
	args = append(args, inputSafetyArgs(spec.Input, spec.LiveInput)...)
	args = append(args, httpInputArgs(spec.Input, true)...)
	args = appendInputHeaders(args, spec.commandHeaders())
	for i := range subtitles.MaxFontAttachments {
		args = append(args, fmt.Sprintf("-dump_attachment:t:%d", i), filepath.Join(fontDir, fmt.Sprintf("attachment-%d.font", i)))
	}
	args = append(args, "-i", spec.burnSubtitleInput(false), "-map", fmt.Sprintf("0:%d", spec.Info.Video().Index), "-c:v", "copy", "-t", "0", "-f", "null", "-")
	var stderr tailWriter
	err = m.runner.Run(ctx, Command{Path: ffmpeg, Args: args, Stderr: &stderr})
	if cause := cooldown(); cause != nil {
		return cause
	}
	if err != nil {
		return fmt.Errorf("transcode: read subtitle fonts: %w: %s", err, tail(stderr.String(), 300))
	}
	return nil
}

func (m *Manager) extractBurnSubtitle(ctx context.Context, spec runSpec, ffmpeg string, index int, format, codec string, readTimeout time.Duration) ([]byte, error) {
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-xerror"}
	args = append(args, inputSafetyArgs(spec.Input, spec.LiveInput)...)
	httpArgs := httpInputArgs(spec.Input, true)
	if readTimeout > 0 && len(httpArgs) > 0 {
		httpArgs[1] = fmt.Sprint(readTimeout.Microseconds())
	}
	args = append(args, httpArgs...)
	args = appendInputHeaders(args, spec.commandHeaders())
	// The subtitles filter loads its script when it starts. Scan from the
	// beginning so a cue that started before a seek is present in that script.
	args = append(args, "-copyts", "-start_at_zero", "-i", spec.burnSubtitleInput(false), "-map", fmt.Sprintf("0:%d", index),
		"-c:s", codec, "-f", format, "pipe:1")
	var data bytes.Buffer
	var stderr tailWriter
	if err := m.runner.Run(ctx, Command{Path: ffmpeg, Args: args, Stdout: &data, Stderr: &stderr}); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("transcode: read subtitles: %w: %s", err, tail(stderr.String(), 300))
	}
	return data.Bytes(), nil
}
