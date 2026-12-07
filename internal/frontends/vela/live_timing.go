package vela

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

func serverTiming(name string, elapsed time.Duration) string {
	return fmt.Sprintf("%s;dur=%.2f", name, float64(elapsed)/float64(time.Millisecond))
}

type serverTimingWriter struct {
	http.ResponseWriter
	ctx    context.Context
	dbTime func() time.Duration
	start  time.Time
	wrote  bool
	phases []string
}

func timeLiveGuide(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, *http.Request) {
	return timeResponse(w, r, "epg", "artwork", "encode")
}

func timeResponse(w http.ResponseWriter, r *http.Request, phases ...string) (http.ResponseWriter, *http.Request) {
	ctx := r.Context()
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	ctx, dbTime := frontend.WithDatabaseTiming(frontend.WithSearchTiming(ctx))
	return &serverTimingWriter{ResponseWriter: w, ctx: ctx, dbTime: dbTime, start: time.Now(), phases: phases}, r.WithContext(ctx)
}

func (w *serverTimingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *serverTimingWriter) WriteHeader(code int) {
	if !w.wrote {
		w.wrote = true
		spans := frontend.SearchTimings(w.ctx)
		if _, measured := spans["epg"]; !measured && spans != nil {
			spans["epg"] = spans["guide_reader"]
		}
		// DB time overlaps the request phases.
		metrics := []string{serverTiming("db", w.dbTime())}
		for _, phase := range w.phases {
			metrics = append(metrics, serverTiming(phase, spans[phase]))
		}
		metrics = append(metrics, serverTiming("total", time.Since(w.start)))
		w.Header().Set("Server-Timing", strings.Join(metrics, ", "))
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *serverTimingWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}
