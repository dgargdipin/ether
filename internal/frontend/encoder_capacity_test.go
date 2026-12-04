package frontend

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestVideoEncoderCapacityCountsStreams(t *testing.T) {
	err := &transcode.EncoderCapacityError{Running: 2, Viewers: []string{"same-viewer"}}
	if got := VideoEncoderCapacityMessage(err, "en"); !strings.Contains(got, "2 other streams") {
		t.Fatalf("plural capacity message: %q", got)
	}
	if got := VideoEncoderCapacityMessage(&transcode.EncoderCapacityError{Running: 1}, "en"); !strings.Contains(got, "1 other stream.") {
		t.Fatalf("singular capacity message: %q", got)
	}
	locales := []string{"en", "de", "es", "fr", "it", "ja", "ko", "nl", "nb", "pl", "pt-BR", "ru", "sv", "tr", "uk", "zh-CN", "zh-TW", "da", "fi", "cs"}
	if len(locales) != len(videoEncoderCapacityText) {
		t.Fatal("locale coverage changed")
	}
	seen := map[string]bool{}
	for _, locale := range locales {
		msg := VideoEncoderCapacityMessage(err, locale)
		if seen[msg] || !strings.Contains(msg, "2") || strings.Contains(msg, "same-viewer") {
			t.Errorf("%s: invalid localized capacity message %q", locale, msg)
		}
		seen[msg] = true
	}
}
