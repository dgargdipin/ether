package vela

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/requestlog"
)

func TestMediaRequestLogOmitsSecrets(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := httptest.NewRequest(http.MethodGet, "/sessions/media/s1/archive/private-key/private-file.ts?api_key=private-api", nil)
	r.Header.Set("Authorization", "Bearer private-token")
	r.Header.Set("Range", "bytes=1-3")
	out := &requestlog.Recorder{ResponseWriter: httptest.NewRecorder()}
	out.Header().Set("Content-Range", "bytes 1-3/10")
	out.WriteHeader(http.StatusPartialContent)
	_, _ = out.Write([]byte("abc"))

	tail := strings.TrimPrefix(r.URL.Path, "/sessions/media/s1/")
	logMediaRequest(log, r, out, time.Now(), tail, "s1", "device1")
	line := logs.String()
	if strings.Contains(line, "private-") {
		t.Fatalf("logged a secret: %s", line)
	}
	for _, want := range []string{"level=DEBUG", "session=s1", "client=device1", "path=/sessions/media/{session}/archive/{grant}/{segment}.ts", `range="bytes=1-3"`, "status=206", `contentRange="bytes 1-3/10"`, "bytes=3", "writeFailed=false", "clientAborted=false"} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %q in %s", want, line)
		}
	}
}
