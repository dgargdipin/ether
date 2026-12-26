package releaseparse

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/releasename"
)

func TestIsExecutableRelease(t *testing.T) {
	for _, ext := range strings.Fields("exe scr bat cmd com msi lnk vbs js jar apk ps1 pif hta") {
		for _, suffix := range []string{"", " - [PASSWORD]", " (passworded)", " (password protected)", "{{secret}}", ".par2", ".vol00+03.PAR2", ".001", " (Vol 2)", " (1/2)"} {
			name := "Artist.Album.2026.FLAC." + strings.ToUpper(ext) + suffix
			if !releasename.IsExecutable(name) {
				t.Errorf("executable name not rejected: %q", name)
			}
		}
	}
	for _, name := range []string{"Artist.Album.FLAC", "Artist.Com.Track.FLAC", "Band.Exe.Live.FLAC", "Film.2026.1080p.WEB-DL", "Book.EPUB", "Track Has an exe", "Startup.com", "Dot.Com.2020", "Movie.Name.JS", "The.Jar"} {
		if releasename.IsExecutable(name) {
			t.Errorf("media name rejected: %q", name)
		}
	}
	// An unambiguous executable extension counts without a media extension.
	for _, name := range []string{"The.Signal.1999.1080p.WEB-DL.Play.bat", "The.Bat", "Film.2026.1080p.WEB-DL.Setup.CMD"} {
		if !releasename.IsExecutable(name) {
			t.Errorf("unambiguous executable name not rejected: %q", name)
		}
	}
	for _, filename := range []string{"Startup.com", "Movie.Name.JS", "The.Jar"} {
		if !releasename.IsExecutableFile(filename) || !IsNonVideoRelease("", filename) || IsNonVideoRelease(filename, "") {
			t.Errorf("executable verdict did not respect file context for %q", filename)
		}
	}
}

func TestIsVideoRelease(t *testing.T) {
	videos := []string{
		"Dune.Part.Two.2024.2160p.UHD.BluRay.REMUX.DV.HDR10.HEVC.Atmos-GRP",
		"Severance.S01E01.1080p.WEB-DL.DDP5.1.H.264-NTb",
		"Show.Name.S02E05.HDTV.x265-GRP",
		"Classic.Film.1962.BDRip.AV1-GRP",
	}
	for _, name := range videos {
		if !IsVideoRelease(name) {
			t.Errorf("IsVideoRelease(%q) = false, want true", name)
		}
	}

	nonVideos := []string{
		"Isaac Asimov - Foundation (2020) [EPUB]",
		"Artist - Album Name (2024) [FLAC 24bit-96kHz]",
		"Dune Unabridged Audiobook [M4B 64kbps]",
		"Saga 067 (2024) (Digital) (Zone-Empire).cbz",
		"Plain Unstructured Document Release",
	}
	for _, name := range nonVideos {
		if IsVideoRelease(name) {
			t.Errorf("IsVideoRelease(%q) = true, want false", name)
		}
	}
}
