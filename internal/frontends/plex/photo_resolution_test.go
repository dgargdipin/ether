package plex

import (
	"bytes"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func TestPhotoPosterResolution(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		width := 300
		switch {
		case strings.Contains(r.URL.Path, "/w500/"):
			width = 500
		case strings.Contains(r.URL.Path, "/w780/"):
			width = 780
		case strings.Contains(r.URL.Path, "/original/"):
			width = 1000
		}
		w.Header().Set("Content-Type", "image/jpeg")
		// This poster is wider than 2:3, so even w500 is too short
		// for a 300 × 525 cover request.
		_ = jpeg.Encode(w, image.NewGray(image.Rect(0, 0, width, width)), nil)
	}))
	defer upstream.Close()
	f := newFixture(func(d *testServerDeps) {
		setDepsHTTPClient(d, upstream.Client())
	})
	defer f.srv.Close()
	f.srv.setImageURL(func(path, size string) string { return upstream.URL + "/t/p/" + size + path })
	thumb := "/library/metadata/" + fightClub.Key.String() + "/thumb/1"
	photo := "/photo/:/transcode?url=" + url.QueryEscape(thumb)
	for _, tt := range []struct {
		name, path    string
		width, height int
	}{
		{"fit", photo + "&width=300&height=525&minSize=0&upscale=0", 300, 300},
		{"cover", photo + "&width=300&height=525&minSize=1&upscale=0", 525, 525},
		{"height only", photo + "&height=525", 525, 525},
		{"upscale", photo + "&width=1500&height=1500&minSize=1&upscale=1", 1500, 1500},
		{"keep small original", photo + "&width=1500&height=1500&minSize=1&upscale=0", 1000, 1000},
		{"unsized TV", thumb, 780, 780},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := f.get(t, tt.path, "X-Plex-Product", "Plex for Roku", "X-Plex-Platform", "Roku")
			cfg, _, err := image.DecodeConfig(bytes.NewReader(resp.Body.Bytes()))
			if resp.Code != http.StatusOK || err != nil || cfg.Width != tt.width || cfg.Height != tt.height {
				t.Fatalf("response %d, %d×%d, %d bytes, %v; want %d×%d", resp.Code, cfg.Width, cfg.Height, resp.Body.Len(), err, tt.width, tt.height)
			}
			t.Logf("%d×%d, %d bytes", cfg.Width, cfg.Height, resp.Body.Len())
		})
	}
}

func TestPhotoPosterResolutionAcrossReleases(t *testing.T) {
	for _, source := range []struct {
		name           string
		heightForWidth func(int) int
	}{
		{"portrait", func(width int) int { return width * 3 / 2 }},
		{"square", func(width int) int { return width }},
	} {
		t.Run(source.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path := strings.TrimPrefix(r.URL.Path, "/t/p/")
				bucket, _, _ := strings.Cut(path, "/")
				width := 1000
				if bucket != "original" {
					var err error
					width, err = strconv.Atoi(strings.TrimPrefix(bucket, "w"))
					if err != nil || width <= 0 {
						http.Error(w, "invalid image width", http.StatusBadRequest)
						return
					}
				}
				w.Header().Set("Content-Type", "image/jpeg")
				if err := jpeg.Encode(w, image.NewGray(image.Rect(0, 0, width, source.heightForWidth(width))), nil); err != nil {
					t.Error(err)
				}
			}))
			defer upstream.Close()
			f := newFixture(func(d *testServerDeps) { setDepsHTTPClient(d, upstream.Client()) })
			defer f.srv.Close()
			f.srv.setImageURL(func(path, size string) string { return upstream.URL + "/t/p/" + size + path })

			thumb := "/library/metadata/" + fightClub.Key.String() + "/thumb/1"
			photo := "/photo/:/transcode?url=" + url.QueryEscape(thumb)
			for _, tc := range []struct {
				name, query      string
				portrait, square image.Point
			}{
				{"direct", "", image.Pt(780, 1170), image.Pt(780, 780)},
				{"240x360", "width=240&height=360", image.Pt(240, 360), image.Pt(240, 240)},
				{"240x360 cover upscale", "width=240&height=360&minSize=1&upscale=1", image.Pt(240, 360), image.Pt(360, 360)},
				{"300x525 cover", "width=300&height=525&minSize=1&upscale=0", image.Pt(350, 525), image.Pt(525, 525)},
				{"320x480", "width=320&height=480", image.Pt(342, 513), image.Pt(342, 342)},
				{"480x720", "width=480&height=720", image.Pt(500, 750), image.Pt(500, 500)},
				{"500x500", "width=500&height=500", image.Pt(500, 750), image.Pt(500, 500)},
				{"height only", "height=525", image.Pt(350, 525), image.Pt(525, 525)},
			} {
				t.Run(tc.name, func(t *testing.T) {
					path := thumb
					if tc.query != "" {
						path = photo + "&" + tc.query
					}
					want := tc.portrait
					if source.name == "square" {
						want = tc.square
					}
					resp := f.get(t, path, "X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android")
					cfg, kind, err := image.DecodeConfig(bytes.NewReader(resp.Body.Bytes()))
					if resp.Code != http.StatusOK || err != nil || kind != "jpeg" || image.Pt(cfg.Width, cfg.Height) != want {
						t.Fatalf("response %d, %s %d×%d, %v; want JPEG %d×%d", resp.Code, kind, cfg.Width, cfg.Height, err, want.X, want.Y)
					}
				})
			}
		})
	}
}
