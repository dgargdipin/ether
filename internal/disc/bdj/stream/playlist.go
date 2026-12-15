package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/iso"
)

const (
	maxMPLSBytes   = 2 << 20 // 2 MiB safety cap on MPLS metadata
	mplsClockHz    = 45000.0
	playlistBufLen = 64 * 1024
)

// PlaylistInfo holds the parsed Blu-ray MPLS metadata for one playlist.
type PlaylistInfo struct {
	Number          int
	Path            string
	Version         string
	ClipNames       []string
	PlayItems       []disc.BluRayPlayItem
	DurationSeconds float64
	RepeatedLoop    bool // all play items repeat the same clip and time range
}

// OpenCaseInsensitive opens a Blu-ray BDMV path from disc.Source, trying the
// provided path first and then standard uppercase/lowercase extension variants.
func openDiscPath(ctx context.Context, src disc.Source, candidates ...string) (disc.File, error) {
	if src == nil {
		return nil, errors.New("bdj/stream: nil disc source")
	}
	var lastErr error
	for _, p := range candidates {
		f, err := src.Open(ctx, p)
		if err == nil {
			return f, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("bdj/stream: no candidate paths")
	}
	return nil, lastErr
}

// ProbePlaylist reads BDMV/PLAYLIST/<NNNNN>.mpls from src and returns its
// ordered M2TS clip list and duration in seconds.
func ProbePlaylist(ctx context.Context, src disc.Source, playlistNum int) (*PlaylistInfo, error) {
	if playlistNum < 0 || playlistNum > 99999 {
		return nil, fmt.Errorf("bdj/stream: invalid playlist number %d", playlistNum)
	}
	name := fmt.Sprintf("%05d.MPLS", playlistNum)
	metadata := "BDMV/PLAYLIST/" + name
	f, err := openBluRayMember(ctx, src, metadata)
	if err != nil && ctx.Err() == nil {
		metadata = "BDMV/BACKUP/PLAYLIST/" + name
		f, err = openBluRayMember(ctx, src, metadata)
	}
	if err != nil {
		return nil, fmt.Errorf("bdj/stream: open playlist %05d: %w", playlistNum, err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxMPLSBytes+1))
	if err != nil {
		return nil, fmt.Errorf("bdj/stream: read playlist %05d: %w", playlistNum, err)
	}
	if len(data) > maxMPLSBytes {
		return nil, fmt.Errorf("bdj/stream: playlist %05d exceeds %d bytes", playlistNum, maxMPLSBytes)
	}
	pl, err := iso.ParseMPLS(data)
	if err != nil {
		return nil, fmt.Errorf("bdj/stream: parse playlist %05d: %w", playlistNum, err)
	}
	clips := make([]string, 0, len(pl.PlayItems))
	items := make([]disc.BluRayPlayItem, 0, len(pl.PlayItems))
	repeatedLoop := len(pl.PlayItems) > 1
	for _, item := range pl.PlayItems {
		if item.ClipName != "" {
			clips = append(clips, item.ClipName)
		}
		items = append(items, disc.BluRayPlayItem{Clip: item.ClipName, STCID: item.STCID, InTime: item.InTime, OutTime: item.OutTime})
		repeatedLoop = repeatedLoop && item == pl.PlayItems[0]
	}
	return &PlaylistInfo{
		Number:          playlistNum,
		Path:            metadata,
		Version:         pl.Version,
		ClipNames:       clips,
		PlayItems:       items,
		DurationSeconds: float64(pl.DurationTicks()) / mplsClockHz,
		RepeatedLoop:    repeatedLoop,
	}, nil
}

func openBluRayMember(ctx context.Context, src disc.Source, name string) (disc.File, error) {
	ext := path.Ext(name)
	return openDiscPath(ctx, src, strings.TrimSuffix(name, ext)+strings.ToLower(ext), name, strings.ToLower(name))
}

// openClip opens BDMV/STREAM/<clip>.m2ts from disc.Source.
func openClip(ctx context.Context, src disc.Source, clipName string) (disc.File, error) {
	return openDiscPath(ctx, src,
		fmt.Sprintf("BDMV/STREAM/%s.m2ts", clipName),
		fmt.Sprintf("BDMV/STREAM/%s.M2TS", clipName),
		fmt.Sprintf("bdmv/stream/%s.m2ts", clipName),
	)
}

// playlistFeeder exposes a disc playlist's M2TS clips over a private loopback
// HTTP server so FFmpeg can read remote/ISO-backed Blu-ray clips on every OS
// (macOS, Linux, Windows) without touching the local filesystem.
type playlistFeeder struct {
	video  videoSpec
	ln     net.Listener
	server *http.Server

	closeOnce sync.Once
}

func startPlaylistFeeder(ctx context.Context, src disc.Source, info *PlaylistInfo, loop bool) (*playlistFeeder, error) {
	if src == nil || info == nil || len(info.ClipNames) == 0 {
		return nil, errors.New("bdj/stream: playlist has no clips")
	}
	// Verify at least the first clip is readable before spawning FFmpeg
	// against it, and read its PMT (a few packets at the start of the clip)
	// to learn whether it carries audio. Every encoder run must emit the same
	// track set, so a clip without audio gets a silent track instead.
	intervals := feederIntervals(ctx, src, info)
	first, err := openBluRayMember(ctx, src, intervals[0].Path)
	if err != nil {
		return nil, fmt.Errorf("bdj/stream: open first clip %s: %w", info.ClipNames[0], err)
	}
	hasAudio, _ := clipHasAudio(first, clipProbeLimit)
	_ = first.Close()

	// The feeder can fail after FFmpeg has already begun decoding. Keep a
	// separate signal so the encoder sees the failure even if FFmpeg accepts
	// the truncated input.
	failure, fail := context.WithCancelCause(context.Background())
	return listenVideoFeeder(
		fmt.Sprintf("/playlist-%05d.m2ts", info.Number),
		videoSpec{Loop: loop, Audio: hasAudio, sourceFailure: failure},
		servePlaylist(src, intervals, loop, fail),
	)
}

// startPopupFeeder exposes just the play item's clip as a seekable input.
// Opening the clip and seeking happen on FFmpeg's HTTP requests.
func startPopupFeeder(src disc.Source, info *PlaylistInfo, position float64) (*playlistFeeder, error) {
	position = max(0, position)
	for i, item := range info.PlayItems {
		if item.Clip == "" || item.OutTime <= item.InTime {
			continue
		}
		duration := float64(item.OutTime-item.InTime) / mplsClockHz
		if position >= duration && i < len(info.PlayItems)-1 {
			position -= duration
			continue
		}
		// Keep an end-of-title cursor inside the clip.
		pts := float64(item.InTime)/mplsClockHz + min(position, max(0, duration-0.25))
		return listenVideoFeeder("/"+item.Clip+".m2ts", videoSpec{
			Still: true, StillPTS: pts,
		}, func(w http.ResponseWriter, r *http.Request) {
			f, err := openClip(r.Context(), src, item.Clip)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			defer f.Close()
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Cache-Control", "no-store")
			http.ServeContent(w, r, item.Clip+".m2ts", time.Time{}, f)
		})
	}
	return nil, errors.New("bdj/stream: popup playlist has no playable items")
}

func listenVideoFeeder(path string, video videoSpec, serve http.HandlerFunc) (*playlistFeeder, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("bdj/stream: listen loopback feeder: %w", err)
	}

	video.URL = "http://" + ln.Addr().String() + path
	pf := &playlistFeeder{
		video: video,
		ln:    ln,
		server: &http.Server{
			Handler:           serve,
			ReadHeaderTimeout: 5 * time.Second,
		},
	}

	go func() {
		_ = pf.server.Serve(ln)
	}()

	return pf, nil
}

// Video returns the encoder source for this feeder.
func (pf *playlistFeeder) Video() videoSpec {
	return pf.video
}

func (pf *playlistFeeder) Close() error {
	var err error
	pf.closeOnce.Do(func() {
		if pf.server != nil {
			err = pf.server.Close()
		} else if pf.ln != nil {
			err = pf.ln.Close()
		}
	})
	return err
}

func feederIntervals(ctx context.Context, src disc.Source, info *PlaylistInfo) []iso.BluRayInterval {
	items := make([]iso.MPLSPlayItem, 0, len(info.PlayItems))
	legacy := make([]iso.BluRayInterval, 0, len(info.ClipNames))
	for _, item := range info.PlayItems {
		items = append(items, iso.MPLSPlayItem{ClipName: item.Clip, STCID: item.STCID, InTime: item.InTime, OutTime: item.OutTime})
	}
	if resolved, ok := iso.ResolveBluRayPlaylist(ctx, info.Path, items, func(name string) (uint64, int) {
		f, err := openBluRayMember(ctx, src, name)
		if err != nil {
			return 0, 0
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return 0, 0
		}
		return uint64(max(0, st.Size())), 1
	}); ok {
		return iso.CoalesceBluRayIntervals(resolved.Items)
	}
	// Preserve read-time failure handling for a missing clip and support
	// callers that only supply a legacy list of clip names.
	for _, clip := range info.ClipNames {
		legacy = append(legacy, iso.BluRayInterval{Path: "BDMV/STREAM/" + clip + ".M2TS"})
	}
	return legacy
}

func servePlaylist(src disc.Source, clips []iso.BluRayInterval, loop bool, fail context.CancelCauseFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		flusher, _ := w.(http.Flusher)
		buf := make([]byte, playlistBufLen)
		started := false
		bounds := iso.BluRayByteRanges(func(name string) []byte {
			f, err := openBluRayMember(ctx, src, name)
			if err != nil {
				return nil
			}
			defer f.Close()
			data, err := io.ReadAll(io.LimitReader(f, iso.MaxCLPIBytes+1))
			if err != nil {
				return nil
			}
			return data
		})

		for {
			for _, clip := range clips {
				if ctx.Err() != nil {
					return
				}
				f, err := openBluRayMember(ctx, src, clip.Path)
				if err == nil {
					if !started {
						w.Header().Set("Content-Type", "video/mp2t")
						w.Header().Set("Cache-Control", "no-store")
						w.WriteHeader(http.StatusOK)
						started = true
					}
					var reader io.Reader = f
					if st, statErr := f.Stat(); statErr == nil && clip.OutTime > clip.InTime {
						off, n := bounds(clip, st.Size())
						reader = io.NewSectionReader(f, off, n)
					}
					var writeErr error
					err, writeErr = copyContext(ctx, w, reader, buf, flusher)
					_ = f.Close()
					if writeErr != nil {
						return
					}
				}
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					fail(fmt.Errorf("bdj/stream: feed clip %s: %w", clip.Path, err))
					if started {
						// Omit the final chunk (or reset the HTTP/2 stream).
						panic(http.ErrAbortHandler)
					}
					http.Error(w, "Could not read disc video.", http.StatusBadGateway)
					return
				}
			}
			if !loop {
				return
			}
		}
	}
}

// copyContext reports source errors separately from a canceled request or
// failed response write so only disc failures interrupt the encoder.
func copyContext(ctx context.Context, dst io.Writer, src io.Reader, buf []byte, flusher http.Flusher) (sourceErr, responseErr error) {
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return nil, werr
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr == io.EOF {
			return nil, nil
		}
		if rerr != nil {
			return rerr, nil
		}
	}
}
