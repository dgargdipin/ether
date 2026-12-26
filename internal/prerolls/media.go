package prerolls

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

// Converter probes a source clip and converts it for direct play.
type Converter interface {
	// Probe reads the source's streams and duration.
	Probe(ctx context.Context, path string) (*core.MediaInfo, error)
	// Convert writes an H.264 High / AAC stereo MP4 (at most 1080p,
	// faststart) to out.
	Convert(ctx context.Context, in, out string, info *core.MediaInfo) error
	// Thumbnail writes one JPEG frame taken at offset to out.
	Thumbnail(ctx context.Context, in, out string, at time.Duration) error
}

// Upload streams a clip from r into the pre-roll folder and queues its
// conversion. It stops reading at the per-file cap.
func (s *Service) Upload(ctx context.Context, id string, r io.Reader) (Preroll, error) {
	cur, err := s.byID(ctx, id)
	if err != nil {
		return Preroll{}, err
	}
	if s.conv == nil {
		return Preroll{}, ErrConverterUnavailable
	}
	// Stage the request without holding the publication lock while the
	// client sends bytes. Recheck capacity before moving it into the folder.
	remaining := s.maxTotal - s.usedBytes()
	if remaining <= 0 {
		return Preroll{}, ErrStorageFull
	}
	f, err := os.CreateTemp(filepath.Dir(s.dir), ".preroll-upload-")
	if err != nil {
		return Preroll{}, err
	}
	defer os.Remove(f.Name())
	n, err := io.Copy(f, io.LimitReader(r, min(s.maxFile, remaining)+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Preroll{}, err
	}
	switch {
	case n > s.maxFile:
		return Preroll{}, ErrTooLarge
	case n > remaining:
		return Preroll{}, ErrStorageFull
	case n == 0:
		return Preroll{}, invalid("file", "the file is empty")
	}
	s.mediaMu.Lock()
	defer s.mediaMu.Unlock()
	if n > s.maxTotal-s.usedBytes() {
		return Preroll{}, ErrStorageFull
	}
	generation := newPublicID()
	tmp := s.path(cur.seq, "."+generation+".upload")
	if err := os.Rename(f.Name(), tmp); err != nil {
		return Preroll{}, err
	}
	return s.attach(ctx, cur, SourceUpload, tmp, generation)
}

// AttachPath uses a file on the server as the clip source. The file is
// only read; Ether converts it into its own folder.
func (s *Service) AttachPath(ctx context.Context, id, path string) (Preroll, error) {
	cur, err := s.byID(ctx, id)
	if err != nil {
		return Preroll{}, err
	}
	if s.conv == nil {
		return Preroll{}, ErrConverterUnavailable
	}
	path, err = checkSourcePath(path, s.maxFile)
	if err != nil {
		return Preroll{}, err
	}
	s.mediaMu.Lock()
	defer s.mediaMu.Unlock()
	if s.usedBytes() >= s.maxTotal {
		return Preroll{}, ErrStorageFull
	}
	return s.attach(ctx, cur, SourcePath, path, newPublicID())
}

// checkSourcePath requires an absolute path to a readable regular file
// within the size cap.
func checkSourcePath(path string, maxBytes int64) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" || !filepath.IsAbs(path) {
		return "", invalid("path", "use the full path of a video file on the server")
	}
	path = filepath.Clean(path)
	st, err := os.Stat(path)
	if err != nil {
		return "", invalid("path", "the server cannot find that file")
	}
	if !st.Mode().IsRegular() {
		return "", invalid("path", "that path is not a video file")
	}
	if st.Size() > maxBytes {
		return "", invalid("path", "the file is larger than %d MB", maxBytes>>20)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", invalid("path", "the server cannot read that file")
	}
	_ = f.Close()
	return path, nil
}

// usedBytes is the size of the pre-roll folder.
func (s *Service) usedBytes() int64 {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0
	}
	var total int64
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
	}
	return total
}

func fileBytes(path string) int64 {
	if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
		return st.Size()
	}
	return 0
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

func (s *Service) convert(ctx context.Context, p Preroll, part, thumb string) videoUpdate {
	input := p.sourcePath
	failed := func(problem string) videoUpdate { return videoUpdate{state: StateFailed, problem: problem} }
	pctx, cancel := context.WithTimeout(ctx, time.Minute)
	info, err := s.conv.Probe(pctx, input)
	cancel()
	if err != nil || info == nil || info.Video() == nil {
		return failed(ProblemUnreadable)
	}
	if info.Duration <= 0 {
		return failed(ProblemUnreadable)
	}
	if info.Duration > MaxDuration {
		return failed(ProblemTooLong)
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	err = s.conv.Convert(cctx, input, part, info)
	cancel()
	if err != nil {
		_ = os.Remove(part)
		if ctx.Err() == nil {
			s.log.Warn("convert pre-roll", "preroll", p.seq, "err", err)
		}
		return failed(ProblemConvertFailed)
	}
	v := s.outputMetadata(ctx, part)
	if v.state == StateReady {
		tctx, cancel := context.WithTimeout(ctx, time.Minute)
		if err := s.conv.Thumbnail(tctx, part, thumb, min(time.Duration(v.durationMs)*time.Millisecond/3, 5*time.Second)); err != nil {
			_ = os.Remove(thumb)
		}
		cancel()
	}
	return v
}

func (s *Service) outputMetadata(ctx context.Context, path string) videoUpdate {
	failed := func(problem string) videoUpdate { return videoUpdate{state: StateFailed, problem: problem} }
	pctx, cancel := context.WithTimeout(ctx, time.Minute)
	out, err := s.conv.Probe(pctx, path)
	cancel()
	st, serr := os.Stat(path)
	if err != nil || out == nil || out.Video() == nil || serr != nil || !st.Mode().IsRegular() || st.Size() == 0 || out.Duration <= 0 {
		return failed(ProblemConvertFailed)
	}
	if out.Duration > MaxDuration {
		return failed(ProblemTooLong)
	}
	vid := out.Video()
	bitrate := out.BitrateKbps
	if bitrate <= 0 && out.Duration > 0 {
		bitrate = int(st.Size() * 8 / 1000 / int64(max(out.Duration/time.Second, 1)))
	}
	return videoUpdate{
		state: StateReady, durationMs: out.Duration.Milliseconds(), width: vid.Width, height: vid.Height,
		bitrate: bitrate, size: st.Size(), info: out,
	}
}

// FFmpeg converts with the bundled FFmpeg (internal/transcode discovery).
type FFmpeg struct {
	OperatorPolicy operatorpolicy.Policy
	// Path returns the ffmpeg executable; "" means unavailable.
	Path func() string
	// ProbeFunc reads media info (the transcoder's ffprobe).
	ProbeFunc func(ctx context.Context, input string) (*core.MediaInfo, error)
}

// Probe implements Converter.
func (f FFmpeg) Probe(ctx context.Context, path string) (*core.MediaInfo, error) {
	if f.ProbeFunc == nil {
		return nil, errors.New("prerolls: no prober")
	}
	return f.ProbeFunc(ctx, path)
}

func (f FFmpeg) bin() (string, error) {
	if f.Path == nil {
		return "", errors.New("prerolls: ffmpeg not found")
	}
	p := f.Path()
	if p == "" {
		return "", errors.New("prerolls: ffmpeg not found")
	}
	return p, nil
}

// convertArgs builds the conversion command. A clip without audio gets a
// silent stereo track so every client sees the same stream layout.
func convertArgs(in, out string, info *core.MediaInfo) []string {
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y", "-i", in}
	hasAudio := false
	for _, st := range info.Streams {
		if st.Type == "audio" {
			hasAudio = true
			break
		}
	}
	if !hasAudio {
		args = append(args, "-f", "lavfi", "-i", "anullsrc=channel_layout=stereo:sample_rate=48000")
	}
	args = append(args, "-map", "0:v:0")
	if hasAudio {
		args = append(args, "-map", "0:a:0")
	} else {
		args = append(args, "-map", "1:a:0", "-shortest")
	}
	return append(args,
		"-t", strconv.Itoa(int(MaxDuration/time.Second)),
		"-vf", "scale=w='min(1920,iw)':h='min(1080,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2,format=yuv420p",
		"-c:v", "libx264", "-profile:v", "high", "-level:v", "4.1", "-preset", "medium", "-crf", "20",
		"-maxrate", "12M", "-bufsize", "24M",
		"-c:a", "aac", "-ac", "2", "-ar", "48000", "-b:a", "192k",
		"-sn", "-dn", "-map_metadata", "-1", "-map_chapters", "-1",
		"-movflags", "+faststart", "-f", "mp4", out)
}

// Convert implements Converter.
func (f FFmpeg) Convert(ctx context.Context, in, out string, info *core.MediaInfo) error {
	if err := f.OperatorPolicy.Require(operatorpolicy.VideoEncode); err != nil {
		return err
	}
	bin, err := f.bin()
	if err != nil {
		return err
	}
	return run(ctx, bin, convertArgs(in, out, info))
}

// Thumbnail implements Converter.
func (f FFmpeg) Thumbnail(ctx context.Context, in, out string, at time.Duration) error {
	bin, err := f.bin()
	if err != nil {
		return err
	}
	return run(ctx, bin, []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-ss", strconv.FormatFloat(at.Seconds(), 'f', 3, 64), "-i", in, "-frames:v", "1",
		"-vf", "scale=w='min(640,iw)':h=-2", "-q:v", "4", "-f", "image2", "-c:v", "mjpeg", out})
}

func run(ctx context.Context, bin string, args []string) error {
	cmd := mediaproc.CommandContext(ctx, mediaproc.EncodeTimeout, bin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderr, n: 4096}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

type limitedWriter struct {
	w io.Writer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n > 0 {
		k := min(len(p), l.n)
		_, _ = l.w.Write(p[:k])
		l.n -= k
	}
	return len(p), nil
}
