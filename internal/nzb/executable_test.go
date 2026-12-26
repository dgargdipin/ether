package nzb

import (
	"errors"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestParseMediaExecutablePayload(t *testing.T) {
	file := func(name string, size int) string {
		return fmt.Sprintf(`<file subject="&quot;%s&quot; yEnc (1/1)"><segments><segment bytes="%d" number="1">%s@test</segment></segments></file>`, name, size, name)
	}
	unquoted := func(name string) string {
		return fmt.Sprintf(`<file subject="%s yEnc (1/1)"><segments><segment bytes="25" number="1">file@test</segment></segments></file>`, name)
	}
	for _, tc := range []struct {
		name, files string
		rejected    bool
	}{
		{"only executable", file("album.flac.EXE", 25), true},
		{"unquoted executable", unquoted("album.flac.EXE"), true},
		{"unquoted COM executable", unquoted("album.COM"), true},
		{"unquoted media with promo domain", unquoted("Movie.mkv - Visit Site.com"), false},
		{"dominant executable", file("book.epub", 10) + file("book.JS", 25), true},
		{"repair volume is a sidecar", file("album.exe.001", 25) + file("album.exe.vol00+01.par2", 50), true},
		{"executable ties largest", file("album.flac", 25) + file("album.scr", 25), true},
		{"media larger than executable", file("album.scr", 25) + file("album.flac", 50), false},
		{"parity name is not payload", file("album.flac", 25) + file("album.exe.par2", 50), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte("<nzb>" + tc.files + "</nzb>")
			_, err := ParseMedia(data)
			if tc.rejected && !errors.Is(err, core.ErrNotMediaFile) || !tc.rejected && err != nil {
				t.Fatalf("ParseMedia error = %v, want executable rejection %v", err, tc.rejected)
			}
		})
	}
}
