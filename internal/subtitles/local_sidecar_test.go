package subtitles_test

import (
	"io"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

func TestLocalSidecarOpenThroughService(t *testing.T) {
	subtitles.SetLocalSidecarOpener(func(ref string) ([]byte, string, string, error) {
		if ref != "localfile-7-0" {
			return nil, "", "", core.ErrNotFound
		}
		return []byte("1\n00:00:01,000 --> 00:00:02,000\nLocal line\n"), "srt", "en", nil
	})
	defer subtitles.SetLocalSidecarOpener(nil)

	svc := subtitles.New(subtitles.Options{})
	rc, format, err := svc.OpenFormat("ether-subtitle:localfile-7-0", "vtt")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	body, err := io.ReadAll(rc)
	if err != nil || format != "vtt" || !strings.HasPrefix(string(body), "WEBVTT") || !strings.Contains(string(body), "Local line") {
		t.Fatalf("local sidecar = %q %q %v", body, format, err)
	}
	if _, _, err := svc.OpenFormat("ether-subtitle:localfile-9-9", "srt"); err == nil {
		t.Fatal("unknown local sidecar opened")
	}
	if !subtitles.IsLocalSidecarID("ether-subtitle:localfile-7-0") || subtitles.IsLocalSidecarID("ether-subtitle:abc") {
		t.Fatal("id classification wrong")
	}
}
