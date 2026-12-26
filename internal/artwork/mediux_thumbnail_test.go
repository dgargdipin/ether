package artwork

import (
	"bytes"
	"encoding/binary"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestMediUXThumbnailOnlyAdmitsBoundedAVIF(t *testing.T) {
	data := thumbnailAVIF(300, 450)
	cases := []struct {
		name string
		body []byte
		want bool
	}{
		{"approved rendition", data, true},
		{"HTML served as image", []byte("<html>wrong response</html>"), false},
		{"truncated box", data[:len(data)-1], false},
		{"huge dimensions", thumbnailAVIF(300, 16384), false},
		{"oversized body", make([]byte, maxMediUXThumbnailBytes+1), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			im := NewImages(ImagesOptions{Dir: t.TempDir()})
			defer im.Close()
			var requests atomic.Int32
			im.guardedClient.Transport = artworkRoundTripper(func(r *http.Request) (*http.Response, error) {
				requests.Add(1)
				if r.URL.Host != "img.mediux.io" || !strings.HasPrefix(r.URL.Path, "/assets/w300/") {
					t.Errorf("non-thumbnail request: %s", r.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"image/avif"}},
					Body: io.NopCloser(bytes.NewReader(tc.body)), Request: r}, nil
			})
			const url = "https://img.mediux.io/assets/w300/01939ed5-056e-7804-9199-2f2bd6380ffe.avif"
			body, ct, err := im.GetMediUXImage(t.Context(), url)
			if tc.want && (err != nil || ct != "image/avif" || !bytes.Equal(body, data)) ||
				!tc.want && err == nil {
				t.Fatalf("got %d bytes, %s, %v", len(body), ct, err)
			}
			if tc.want {
				body, ct, err = im.GetMediUXImage(t.Context(), url)
				if err != nil || ct != "image/avif" || !bytes.Equal(body, data) {
					t.Fatalf("cached rendition: %s %v", ct, err)
				}
			}
			if requests.Load() != 1 {
				t.Fatalf("thumbnail triggered %d transfers", requests.Load())
			}
		})
	}
}

func TestMediUXOriginalAVIFUsesStillImageBounds(t *testing.T) {
	body := thumbnailAVIF(3000, 4000)
	if ct := mediuxOriginalAVIFPolicy.contentType(body); ct != "image/avif" {
		t.Fatalf("bounded original AVIF returned %q", ct)
	}
	if ct := mediuxThumbnailType(body); ct != "" {
		t.Fatalf("original exceeded thumbnail dimensions but returned %q", ct)
	}
	for _, body := range [][]byte{thumbnailAVIF(10000, 5000), thumbnailAVIF(20000, 1), body[:len(body)-1]} {
		if ct := mediuxOriginalAVIFPolicy.contentType(body); ct != "" {
			t.Fatalf("invalid or oversized original returned %q", ct)
		}
	}
}

func thumbnailAVIF(w, h uint32) []byte {
	box := func(kind string, payload []byte) []byte {
		header := make([]byte, 8)
		binary.BigEndian.PutUint32(header, uint32(len(payload)+8))
		copy(header[4:], kind)
		return append(header, payload...)
	}
	ftyp := box("ftyp", []byte("avif\x00\x00\x00\x00mif1avif"))
	ispe := make([]byte, 12)
	binary.BigEndian.PutUint32(ispe[4:], w)
	binary.BigEndian.PutUint32(ispe[8:], h)
	meta := box("meta", append(make([]byte, 4), box("iprp", box("ipco", box("ispe", ispe)))...))
	return append(append(ftyp, meta...), box("mdat", []byte{0, 42, 0})...)
}
