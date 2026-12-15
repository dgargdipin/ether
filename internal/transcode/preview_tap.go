package transcode

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// SetSeekPreviewTap makes a demanded JPEG available from an ordinary video
// encoder's existing input decoder when a run opens near the requested slot.
func (m *Manager) SetSeekPreviewTap(previews *Thumbnails) { m.seekPreviews.Store(previews) }

type previewTap struct {
	store   *Thumbnails
	source  string
	job     *thumbJob
	current func() bool
	at      time.Duration
	path    string
	done    chan struct{}
}

func (m *Manager) appendPreviewTap(spec runSpec, args []string, sequence int) ([]string, *previewTap) {
	t := m.seekPreviews.Load()
	if t == nil || spec.LiveInput || spec.LoopInput || spec.ArchiveInput || spec.CopyTimestamps ||
		spec.RTXTimeline || spec.ChunkDir != "" || !spec.Decision.EncodesVideo(spec.Info) ||
		slices.Contains(args, "-hwaccel_output_format") {
		return args, nil
	}
	video := spec.Info.Video()
	if video == nil || keepsHDR(video) && !spec.Features.hasFilter("lut3d") {
		return args, nil
	}
	at := (spec.Start + t.interval - 1) / t.interval * t.interval
	if at-spec.Start > time.Second {
		return args, nil // Do not hold the main mux waiting for a distant side output.
	}
	tap := t.claimPreviewTap(spec.Input, spec.Dir, sequence, at)
	if tap == nil {
		return args, nil
	}
	picture, err := previewPictureFilter(t.width, video, tap.path+".cube")
	if err != nil {
		tap.finish(nil)
		return args, nil
	}
	filter := "select='gte(t," + strconv.FormatFloat((at-spec.Start).Seconds(), 'f', 6, 64) + ")'," + picture
	args = append(args, "-map", inputStream(spec, video), "-vf", filter,
		"-c:v", "mjpeg", "-q:v", strconv.Itoa(t.quality), "-threads", "1", "-frames:v", "1",
		"-fps_mode", "passthrough", "-f", "image2", "-update", "1", "-atomic_writing", "1", tap.path)
	return args, tap
}

func (t *Thumbnails) claimPreviewTap(input, dir string, sequence int, at time.Duration) *previewTap {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.disabled {
		return nil
	}
	for key, job := range t.running {
		src := job.source
		if job.canceled || job.previewDone || job.tap != nil || src.LocalLifetime != nil || src.InputURL != input || at >= src.Info.Duration || src.Request == nil {
			continue
		}
		req := src.Request
		if req.Coarse {
			if at%core.TrickplayCoarseInterval != 0 {
				continue
			}
		} else if at < req.Start || at >= req.Start+time.Duration(req.Slots)*t.interval {
			continue
		}
		if len(t.entries[key].frames[at]) != 0 {
			continue
		}
		tap := &previewTap{
			store: t, source: key, job: job, current: src.Current, at: at, done: make(chan struct{}),
			path: filepath.Join(dir, fmt.Sprintf("seek-preview-%d.jpg", sequence)),
		}
		job.tap = tap
		return tap
	}
	return nil
}

func (p *previewTap) collect(exited bool) bool {
	raw, err := os.ReadFile(p.path)
	if err != nil && !exited {
		return false
	}
	p.finish(raw)
	if err == nil {
		p.store.log.Debug("collected seek preview from playback encoder", "key", p.source, "slot", p.at)
	}
	return true
}

func (p *previewTap) finish(raw []byte) {
	_ = os.Remove(p.path + ".cube")
	if raw != nil {
		_ = os.Remove(p.path)
	}
	raw = limitPreviewJPEG(raw)
	valid := len(raw) > 0 && (p.current == nil || p.current())
	t := p.store
	t.mu.Lock()
	defer t.mu.Unlock()
	if p.job.tap != p {
		return
	}
	p.job.tap = nil
	if valid && t.running[p.source] == p.job {
		t.publishPreviewLocked(p.source, p.at, raw)
	}
	close(p.done)
}
