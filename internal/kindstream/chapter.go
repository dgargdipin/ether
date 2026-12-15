package kindstream

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

type chapterFile struct {
	*os.File
	size int64
	once sync.Once
}

func (f *chapterFile) Size() int64  { return f.size }
func (f *chapterFile) Name() string { return "chapter.m4a" }
func (f *chapterFile) MIME() string { return "audio/mp4" }
func (f *chapterFile) Close() (err error) {
	f.once.Do(func() {
		name := f.File.Name()
		err = errors.Join(f.File.Close(), os.Remove(name))
	})
	return err
}

// CutAudioChapter produces a seekable chapter file. The existing range bridge
// lets FFmpeg seek to its start without downloading the whole book.
func CutAudioChapter(ctx context.Context, source ByteSource, ffmpeg string, marker core.Chapter) (ByteSource, error) {
	if source.Size() <= 0 || marker.Start < 0 || marker.End <= marker.Start || ffmpeg == "" {
		return nil, core.ErrNotAvailable
	}
	f, err := os.CreateTemp("", "ether-chapter-*.m4a")
	if err != nil {
		return nil, err
	}
	file := &chapterFile{File: f}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return nil, err
	}
	seconds := func(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'f', 6, 64) }
	_, err = probeViaLoopback(ctx, source, source.Size(), source.Name(), func(ctx context.Context, input string) (*struct{}, error) {
		cmd := mediaproc.CommandContext(ctx, mediaproc.EncodeTimeout, ffmpeg,
			"-nostdin", "-loglevel", "error", "-y", "-ss", seconds(marker.Start), "-i", input,
			"-t", seconds(marker.End-marker.Start), "-map", "0:a:0", "-map_metadata", "-1",
			"-map_chapters", "-1", "-c:a", "aac", "-movflags", "+faststart", "-f", "mp4", f.Name())
		return nil, cmd.Run()
	})
	if err == nil {
		file.File, err = os.Open(f.Name())
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return nil, err
	}
	stat, err := file.Stat()
	if err != nil || stat.Size() == 0 {
		_ = file.Close()
		return nil, core.ErrNotAvailable
	}
	file.size = stat.Size()
	return file, nil
}
