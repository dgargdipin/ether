package artwork

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestSquareMusicPlaceholdersAreSquareAndCentered(t *testing.T) {
	artist := &core.Title{
		Key:        core.PluginKey(9001),
		Type:       core.TypeShow,
		Title:      "Signal Band",
		Year:       2026,
		MediaClass: core.MediaClassMusic,
		MediaRole:  core.MediaRoleArtist,
	}
	p, ok := ForTitle(artist)
	if !ok {
		t.Fatal("expected generated poster for artist without artwork")
	}
	if !p.Square {
		t.Fatal("artist placeholder Square = false, want true")
	}
	req := p.Request()
	if !req.Square {
		t.Fatal("artist PosterRequest Square = false, want true")
	}
	if req.Subtitle != "ARTIST · 2026" {
		t.Fatalf("artist subtitle = %q, want %q", req.Subtitle, "ARTIST · 2026")
	}
	req.Width = 600
	img := Compose(req, nil, nil)
	if b := img.Bounds(); b.Dx() != 600 || b.Dy() != 600 {
		t.Fatalf("artist placeholder bounds = %v, want 600x600 square", b)
	}
	if share := brightIn(img, 0.25, 0.75); share < 0.004 {
		t.Fatalf("artist title text missing from square centre band: share=%.4f", share)
	}
	if edgeShare := brightIn(img, 0.88, 1.0); edgeShare > 0.001 {
		t.Fatalf("artist title text bled into bottom edge band: share=%.4f", edgeShare)
	}

	album := &core.Title{
		Key:        core.PluginKey(9002),
		Type:       core.TypeSeason,
		Title:      "Quiet Echoes",
		Year:       2025,
		MediaClass: core.MediaClassMusic,
		MediaRole:  core.MediaRoleAlbum,
	}
	albumPoster := ForMusicFallback(album, "ALBUM")
	albumReq := albumPoster.Request()
	if !albumReq.Square || albumReq.Subtitle != "ALBUM · 2025" {
		t.Fatalf("album fallback request = %+v, want square ALBUM · 2025", albumReq)
	}
	albumImg := Compose(albumReq, nil, nil)
	if b := albumImg.Bounds(); b.Dx() != b.Dy() {
		t.Fatalf("album placeholder bounds = %v, want square", b)
	}
	if share := brightIn(albumImg, 0.25, 0.75); share < 0.004 {
		t.Fatalf("album title text missing from square centre band: share=%.4f", share)
	}

	// Portrait video placeholders remain 2:3 and keep distinct stamps from square music art.
	movie := &core.Title{
		Key:   core.MovieKey(42),
		Type:  core.TypeMovie,
		Title: "Signal Band",
		Year:  2026,
	}
	mp, ok := ForTitle(movie)
	if !ok || mp.Square {
		t.Fatalf("movie poster = (%+v, %v), want non-square poster", mp, ok)
	}
	movieImg := Compose(mp.Request(), nil, nil)
	if b := movieImg.Bounds(); b.Dx() != 600 || b.Dy() != 900 {
		t.Fatalf("movie placeholder bounds = %v, want 600x900 portrait", b)
	}
	squareCopy := mp
	squareCopy.Square = true
	if mp.Stamp() == squareCopy.Stamp() {
		t.Fatal("square and portrait generated posters must produce distinct stamps to bust client caches")
	}
}
