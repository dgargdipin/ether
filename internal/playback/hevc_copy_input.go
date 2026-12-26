package playback

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

const (
	copyMovieLimit = 48 << 20
	copySyncPrefix = 1 << 20
)

type hevcCopyPatch struct {
	at   int64
	data []byte
}

type hevcCopyView struct {
	size    int64
	patches []hevcCopyPatch
}

// Read the same generation through the normal encoder producer accounting.
type hevcCopyReader struct {
	m   *Manager
	g   *generation
	ctx context.Context
}

func (r hevcCopyReader) ReadAt(p []byte, off int64) (int, error) {
	dst := bytes.NewBuffer(p[:0])
	n, readErr, writeErr := r.m.copyFrom(r.ctx, dst, r.g, off, int64(len(p)), nil, false)
	return int(n), errors.Join(readErr, writeErr)
}

func (m *Manager) hevcCopyInput(ctx context.Context, g *generation) (*hevcCopyView, error) {
	g.hevcCopyMu.Lock()
	defer g.hevcCopyMu.Unlock()
	if g.hevcCopy != nil {
		return g.hevcCopy, nil
	}
	r := &indexReader{ctx: ctx, src: hevcCopyReader{m, g, ctx}, size: g.src.Size(), left: copyMovieLimit + copySyncPrefix + (32 << 10)}
	var first core.KeyframePoint
	g.mu.Lock()
	if g.info.KeyframesSource == core.KeyframeIndexMP4STSS && len(g.info.Keyframes) > 0 {
		first = g.info.Keyframes[0]
	}
	g.mu.Unlock()
	view, err := buildHEVCCopyView(r, first)
	if err == nil {
		g.hevcCopy = view
	}
	return view, err
}

func buildHEVCCopyView(r *indexReader, first core.KeyframePoint) (*hevcCopyView, error) {
	view := &hevcCopyView{size: r.size}
	var movieStart, movieSize, movieHeader int64
	for off, boxes := int64(0), 0; off < r.size; boxes++ {
		if boxes == 1024 {
			return nil, errIndex
		}
		kind, size, header, err := r.mp4BoxHeader(off, r.size)
		if err != nil {
			return nil, err
		}
		if kind == "moov" {
			if movieSize != 0 || size > copyMovieLimit {
				return nil, errIndex
			}
			movieStart, movieSize, movieHeader = off, size, header
		}
		off += size
	}
	if movieSize == 0 {
		return nil, errIndex
	}
	movie, err := r.read(movieStart, int(movieSize))
	if err != nil {
		return nil, err
	}
	// Reuse the published sync index when possible. Older probes may lack
	// the sample size, so recover it from the movie box already in memory.
	repaired, err := transcode.CompleteHEVCMovieBox(movie, func(track []byte) ([]byte, error) {
		if first.SampleSize == 0 {
			points, _, err := mp4Track(track, r.size, mp4Scale(child(movie[movieHeader:], "mvhd")))
			if err != nil || len(points) == 0 {
				return nil, errIndex
			}
			first.Offset, first.SampleSize = points[0].Offset, points[0].SampleSize
		}
		if first.SampleSize == 0 || first.Offset < 0 || first.Offset > r.size-int64(first.SampleSize) {
			return nil, errIndex
		}
		return r.read(first.Offset, min(int(first.SampleSize), copySyncPrefix))
	})
	if err != nil || repaired == nil {
		return view, err
	}
	if movieStart+movieSize == r.size {
		view.patches = []hevcCopyPatch{{movieStart, repaired}}
		view.size = movieStart + int64(len(repaired))
		return view, nil
	}
	// Move the repaired moov to EOF. All stco/co64 offsets keep pointing
	// into the original media. Change the old atom's type so MOV skips it.
	view.patches = append(view.patches, hevcCopyPatch{movieStart + 4, []byte("free")})
	// A terminal atom with size zero extends to EOF. Give it an explicit
	// size before appending a new top-level box.
	for off := movieStart + movieSize; off < r.size; {
		_, size, _, err := r.mp4BoxHeader(off, r.size)
		if err != nil {
			return nil, err
		}
		if off+size == r.size {
			sizeField, err := r.read(off, 4)
			if err != nil {
				return nil, err
			}
			if binary.BigEndian.Uint32(sizeField) == 0 {
				if size > math.MaxUint32 {
					return nil, fmt.Errorf("MP4 terminal box is too large to append a movie box")
				}
				view.patches = append(view.patches, hevcCopyPatch{off, binary.BigEndian.AppendUint32(nil, uint32(size))})
			}
		}
		off += size
	}
	if int64(len(repaired)) > math.MaxInt64-r.size {
		return nil, errIndex
	}
	view.patches = append(view.patches, hevcCopyPatch{r.size, repaired})
	view.size += int64(len(repaired))
	return view, nil
}

func (v *hevcCopyView) writeRange(w io.Writer, start, length int64, raw func(io.Writer, int64, int64) error) error {
	end := start + length
	for _, patch := range v.patches {
		if end <= patch.at {
			break
		}
		stop := patch.at + int64(len(patch.data))
		if start >= stop {
			continue
		}
		if start < patch.at {
			if err := raw(w, start, patch.at-start); err != nil {
				return err
			}
			start = patch.at
		}
		chunk := patch.data[start-patch.at : min(end, stop)-patch.at]
		if n, err := w.Write(chunk); err != nil {
			return err
		} else if n != len(chunk) {
			return io.ErrShortWrite
		}
		start += int64(len(chunk))
	}
	if start < end {
		return raw(w, start, end-start)
	}
	return nil
}
