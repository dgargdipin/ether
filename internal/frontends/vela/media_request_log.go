package vela

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/requestlog"
)

var mediaRequestRecorders = sync.Pool{New: func() any { return new(requestlog.Recorder) }}

func logMediaRequest(log *slog.Logger, r *http.Request, out *requestlog.Recorder, start time.Time, tail, sessionID, clientID string) {
	aborted := errors.Is(r.Context().Err(), context.Canceled)
	status, written := out.Status, out.Bytes
	if status == 0 && !aborted {
		status = http.StatusOK
	}
	if r.Method == http.MethodHead {
		written = 0
	}
	log.LogAttrs(r.Context(), slog.LevelDebug, "request",
		slog.String("frontend", "vela"), slog.String("session", sessionID), slog.String("client", clientID),
		slog.String("method", r.Method), slog.String("path", mediaLogPath(tail)),
		slog.String("range", r.Header.Get("Range")), slog.Int("status", status),
		slog.String("contentRange", out.ContentRange), slog.Int64("bytes", written),
		slog.Duration("dur", time.Since(start)), slog.Bool("writeFailed", out.WriteFailed), slog.Bool("clientAborted", aborted))
}

// mediaLogPath only emits known route components. The usual grant is the
// first component, whereas catch-up puts its key after /archive. Relay
// resource names can also be opaque, so never copy arbitrary path components.
func mediaLogPath(tail string) string {
	const base = "/sessions/media/{session}/"
	key, resource, ok := strings.Cut(tail, "/")
	if !ok {
		return base + "{resource}"
	}
	if key == "archive" {
		_, resource, _ = strings.Cut(resource, "/")
		return base + "archive/{grant}/" + mediaLogResource(resource)
	}
	for _, prefix := range [...]string{"live/", "disc/"} {
		if rest, ok := strings.CutPrefix(resource, prefix); ok {
			return base + "{grant}/" + prefix + mediaLogResource(rest)
		}
	}
	return base + "{grant}/" + mediaLogResource(resource)
}

func mediaLogResource(resource string) string {
	name := path.Base(resource)
	switch name {
	case "file", "stream", "stream.mp4", "stream.mkv", "stream.ts", "preview.mp4", "master.m3u8", "index.m3u8", "init.mp4":
		return name
	}
	switch path.Ext(name) {
	case ".m3u8":
		return "{playlist}.m3u8"
	case ".ts":
		return "{segment}.ts"
	case ".m4s":
		return "{segment}.m4s"
	default:
		return "{resource}"
	}
}
