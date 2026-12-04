package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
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
	f, err := openDiscPath(ctx, src,
		fmt.Sprintf("BDMV/PLAYLIST/%05d.mpls", playlistNum),
		fmt.Sprintf("BDMV/PLAYLIST/%05d.MPLS", playlistNum),
		fmt.Sprintf("bdmv/playlist/%05d.mpls", playlistNum),
	)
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
		items = append(items, disc.BluRayPlayItem{Clip: item.ClipName, InTime: item.InTime, OutTime: item.OutTime})
		repeatedLoop = repeatedLoop && item == pl.PlayItems[0]
	}
	return &PlaylistInfo{
		Number:          playlistNum,
		Version:         pl.Version,
		ClipNames:       clips,
		PlayItems:       items,
		DurationSeconds: float64(pl.DurationTicks()) / mplsClockHz,
		RepeatedLoop:    repeatedLoop,
	}, nil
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
	src  disc.Source
	info *PlaylistInfo
	loop bool
	// hasAudio is true when the first clip's PMT declares an audio stream,
	// so FFmpeg's 0:a:0 exists and the encoder maps it instead of silence.
	hasAudio bool

	ln     net.Listener
	server *http.Server
	url    string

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
	first, err := openClip(ctx, src, info.ClipNames[0])
	if err != nil {
		return nil, fmt.Errorf("bdj/stream: open first clip %s: %w", info.ClipNames[0], err)
	}
	hasAudio, _ := clipHasAudio(first, clipProbeLimit)
	_ = first.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("bdj/stream: listen loopback feeder: %w", err)
	}

	pf := &playlistFeeder{
		src:      src,
		info:     info,
		loop:     loop,
		hasAudio: hasAudio,
		ln:       ln,
		url:      fmt.Sprintf("http://%s/playlist-%05d.m2ts", ln.Addr().String(), info.Number),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", pf.serveM2TS)
	pf.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		_ = pf.server.Serve(ln)
	}()

	return pf, nil
}

// Video returns the encoder source for this feeder.
func (pf *playlistFeeder) Video() videoSpec {
	return videoSpec{URL: pf.url, Loop: pf.loop, Audio: pf.hasAudio}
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

func (pf *playlistFeeder) serveM2TS(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, playlistBufLen)

	for {
		for _, clip := range pf.info.ClipNames {
			if ctx.Err() != nil {
				return
			}
			f, err := openClip(ctx, pf.src, clip)
			if err != nil {
				return
			}
			err = copyContext(ctx, w, f, buf, flusher)
			_ = f.Close()
			if err != nil {
				return
			}
		}
		if !pf.loop {
			return
		}
	}
}

func copyContext(ctx context.Context, dst io.Writer, src io.Reader, buf []byte, flusher http.Flusher) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}
