package transcodebench

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hlstest"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type replaySegment struct {
	hlstest.Segment
	name    string
	mapName string
}

func consumeHLS(ctx context.Context, sess core.HLSSession, cfg Config, retained *os.File, start time.Time, out *SessionResult) {
	var dir string
	var replay []replaySegment
	if cfg.OutputDir != "" {
		dir = filepath.Dir(retained.Name())
		defer func() {
			if err := writeReplay(dir, replay); err != nil && out.Error == "" {
				out.Error = fmt.Sprintf("write replay playlist: %v", err)
			}
		}()
	}

	var delivered time.Duration
	var next int
	var mapURI, mapName string
	for {
		playlist, err := readPlaylist(ctx, sess, dir, out)
		if err != nil {
			out.Error = err.Error()
			return
		}
		for _, seg := range playlist.Segments {
			if seg.Sequence < next {
				continue
			}
			if err := ctx.Err(); err != nil {
				out.Error = err.Error()
				return
			}
			if seg.Gap || (out.Segments > 0 && seg.Sequence != next) {
				out.Error = fmt.Sprintf("playlist gap at segment %d", next)
				return
			}
			if cfg.Paced && out.Segments > 0 {
				if err := waitForPlaylist(ctx, delivered-time.Since(start)); err != nil {
					out.Error = err.Error()
					return
				}
			}

			if seg.Map != "" && seg.Map != mapURI {
				u, _ := url.Parse(seg.Map) // validated by the playlist reader
				ext := filepath.Ext(u.Path)
				if ext == "" { // segmented Matroska advertises a bare header URI
					ext = ".mkv"
				}
				mapName = "init" + ext
				if mapURI != "" {
					mapName = fmt.Sprintf("init-%05d%s", seg.Sequence, ext)
				}
				n, err := saveMedia(ctx, sess, seg.Map, transcode.InitSegment, retained, dir, mapName)
				if err != nil {
					out.Error = fmt.Sprintf("initialization segment: %v", err)
					return
				}
				out.InitBytes += n
				mapURI = seg.Map
			}

			u, _ := url.Parse(seg.URI) // validated by the playlist reader
			index, ok := transcode.ParseSegmentName(u.Path)
			if !ok || index == transcode.InitSegment {
				out.Error = fmt.Sprintf("invalid media URI for segment %d", seg.Sequence)
				return
			}
			name := fmt.Sprintf("seg-%05d%s", seg.Sequence, filepath.Ext(u.Path))
			n, err := saveMedia(ctx, sess, seg.URI, index, retained, dir, name)
			if err != nil {
				out.Error = fmt.Sprintf("segment %d: %v", seg.Sequence, err)
				return
			}
			out.deliveryFinished = time.Now()
			if out.Segments == 0 {
				out.StartupMs = out.deliveryFinished.Sub(start).Milliseconds()
			}
			out.Bytes += n
			out.Segments++
			delivered += seg.Duration
			out.DeliveredSec = delivered.Seconds()
			out.MediaSec = min(delivered, cfg.Duration).Seconds()
			if dir != "" {
				replay = append(replay, replaySegment{seg, name, mapName})
			}
			if delivered >= cfg.Duration {
				return
			}
			next = seg.Sequence + 1
		}
		if playlist.Ended {
			out.SourceShort = true
			out.Error = fmt.Sprintf("source ended after %s of %s requested", delivered, cfg.Duration)
			return
		}
		// Growing playlists advertise each resource only once it exists.
		if err := waitForPlaylist(ctx, 100*time.Millisecond); err != nil {
			out.Error = err.Error()
			return
		}
	}
}

func waitForPlaylist(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func readPlaylist(ctx context.Context, sess core.HLSSession, dir string, out *SessionResult) (hlstest.Playlist, error) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://example.com/index.m3u8", nil)
	sess.ServePlaylist(rec, req)
	if rec.Code != http.StatusOK {
		return hlstest.Playlist{}, fmt.Errorf("playlist: HTTP %d", rec.Code)
	}
	out.PlaylistB = rec.Body.Len()
	if dir != "" {
		if err := os.WriteFile(filepath.Join(dir, "wire.m3u8"), rec.Body.Bytes(), 0o644); err != nil {
			return hlstest.Playlist{}, fmt.Errorf("write wire playlist: %w", err)
		}
	}
	return hlstest.ParsePlaylist(req.URL, rec.Body.Bytes())
}

func saveMedia(ctx context.Context, sess core.HLSSession, uri string, index int, retained *os.File, dir, name string) (int64, error) {
	offset, err := retained.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	sinks := []io.Writer{retained}
	var file *os.File
	if dir != "" {
		file, err = os.Create(filepath.Join(dir, name))
		if err != nil {
			return 0, err
		}
		sinks = append(sinks, file)
	}
	sw := newStreamWriter(sinks...)
	sess.ServeSegment(sw, httptest.NewRequestWithContext(ctx, http.MethodGet, uri, nil), index)
	switch {
	case sw.status != http.StatusOK:
		err = fmt.Errorf("HTTP %d: %s", sw.status, strings.TrimSpace(truncate(string(sw.snippet), 300)))
	case sw.err != nil:
		err = sw.err
	case sw.count == 0:
		err = fmt.Errorf("empty response")
	default:
		if length := sw.Header().Get("Content-Length"); length != "" {
			if expected, parseErr := strconv.ParseInt(length, 10, 64); parseErr != nil || sw.count != expected {
				err = fmt.Errorf("incomplete response")
			}
		}
	}
	if file != nil {
		err = errors.Join(err, file.Close())
	}
	if err != nil {
		err = errors.Join(err, retained.Truncate(offset))
		if file != nil {
			err = errors.Join(err, os.Remove(file.Name()))
		}
		return 0, err
	}
	return sw.count, nil
}

func writeReplay(dir string, replay []replaySegment) error {
	var body strings.Builder
	target, version, first := 1, 3, 0
	if len(replay) > 0 {
		first = replay[0].Sequence
	}
	for _, seg := range replay {
		target = max(target, int(math.Ceil(seg.Duration.Seconds())))
		if seg.mapName != "" {
			version = 7
		}
	}
	fmt.Fprintf(&body, "#EXTM3U\n#EXT-X-VERSION:%d\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n", version, target, first)
	body.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	var mapName string
	for _, seg := range replay {
		if seg.Discontinuity {
			body.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		if seg.mapName != "" && (seg.mapName != mapName || seg.Discontinuity) {
			fmt.Fprintf(&body, "#EXT-X-MAP:URI=%q\n", seg.mapName)
			mapName = seg.mapName
		}
		fmt.Fprintf(&body, "#EXTINF:%.9f,\n%s\n", seg.Duration.Seconds(), seg.name)
	}
	body.WriteString("#EXT-X-ENDLIST\n")
	return os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte(body.String()), 0o644)
}
