package stream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	discapi "github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/disc/dvd"
	"github.com/braedonsaunders/ether/internal/iso"
	"github.com/braedonsaunders/ether/internal/iso/isotest"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/par2/par2test"
	"github.com/braedonsaunders/ether/internal/vault"
)

func TestOrdinaryDVDPlaybackUsesAuthoredMainTitle(t *testing.T) {
	image, err := os.ReadFile("../../testdata/disc/dvd/fixture.iso")
	if err != nil {
		t.Fatal(err)
	}
	disc, err := dvd.OpenISO(t.Context(), bytes.NewReader(image), int64(len(image)))
	if err != nil {
		t.Fatal(err)
	}
	feature, ok := dvd.ResolveMainFeature(disc)
	if !ok {
		t.Fatal("fixture main feature was not resolved")
	}
	fetcher := newFakeFetcher()
	doc := post(t, fetcher, 64<<10, postFile{name: "movie.iso", data: image})
	engine := newTestEngine(t, fetcher, nil, Options{})
	src := openSource(t, engine, "dvd-main-feature", doc)
	defer src.Close()
	if src.Name() != "dvd-title-1.vob" {
		t.Fatalf("ordinary DVD source name = %q", src.Name())
	}
	wantBytes := int64(0)
	for _, target := range feature.Targets {
		wantBytes += (int64(target.LastSector) - int64(target.FirstSector) + 1) * dvd.SectorSize
	}
	if src.Size() != wantBytes {
		t.Fatalf("ordinary DVD bytes = %d, want authored cells %d", src.Size(), wantBytes)
	}
	authored, ok := src.(interface{ AuthoredDuration() time.Duration })
	if !ok {
		t.Fatal("ordinary DVD source does not expose its authored duration")
	}
	if authored.AuthoredDuration() != feature.Duration {
		t.Fatalf("ordinary DVD duration = %v, want %v", authored.AuthoredDuration(), feature.Duration)
	}
}

func TestOrdinaryDVDPlaybackReplansLegacyVaultDiscLayouts(t *testing.T) {
	image, err := os.ReadFile("../../testdata/disc/dvd/fixture.iso")
	if err != nil {
		t.Fatal(err)
	}
	disc, err := dvd.OpenISO(t.Context(), bytes.NewReader(image), int64(len(image)))
	if err != nil {
		t.Fatal(err)
	}
	feature, ok := dvd.ResolveMainFeature(disc)
	if !ok {
		t.Fatal("fixture main feature was not resolved")
	}
	wantBytes := int64(0)
	for _, target := range feature.Targets {
		wantBytes += (int64(target.LastSector) - int64(target.FirstSector) + 1) * dvd.SectorSize
	}

	t.Run("ISO", func(t *testing.T) {
		fetcher := newFakeFetcher()
		xml := post(t, fetcher, 32<<10, postFile{name: "movie.iso", data: image})
		doc, err := nzb.Parse(xml)
		if err != nil {
			t.Fatal(err)
		}
		prefix := image[:min(len(image), 256)]
		layout := vault.Layout{
			Container: "raw",
			Volumes:   []vault.VolumeLayout{{File: 0, Size: int64(len(image)), Verified: true}},
			Members: []vault.Member{{
				Name: "movie.iso", Size: int64(len(image)), Stored: true,
				PrefixHash: fmt.Sprintf("%x", sha256.Sum256(prefix)),
				Extents:    []vault.Extent{{File: 0, Size: int64(len(image))}},
			}},
		}
		engine := newTestEngine(t, fetcher, nil, Options{})
		src, err := engine.OpenRecord(t.Context(), "legacy-iso", &vault.Record{NZB: doc, Layout: &layout})
		if err != nil {
			t.Fatal(err)
		}
		defer src.Close()
		assertAuthoredDVDSource(t, src, feature.Duration, wantBytes)
	})

	t.Run("multi-volume RAR VIDEO_TS", func(t *testing.T) {
		analysis, err := iso.Analyze(t.Context(), bytes.NewReader(image), int64(len(image)), nil)
		if err != nil {
			t.Fatal(err)
		}
		var files []archivetest.RARFile
		for _, file := range analysis.Files {
			if !strings.HasPrefix(strings.ToUpper(file.Path), "VIDEO_TS/") {
				continue
			}
			data := make([]byte, file.Size)
			at := 0
			for _, extent := range file.Extents {
				end := extent.Offset + extent.Length
				if extent.Offset < 0 || end > int64(len(image)) {
					t.Fatalf("bad fixture extent for %s", file.Path)
				}
				at += copy(data[at:], image[extent.Offset:end])
			}
			files = append(files, archivetest.RARFile{Name: "Shrek.2.DVD/" + file.Path, Data: data})
		}
		volumes := buildRAR(t, files, archivetest.RAROptions{Version: 5, VolumeSize: 48 << 10})
		if len(volumes) < 2 {
			t.Fatalf("RAR volumes = %d, want a multi-volume set", len(volumes))
		}
		fetcher := newFakeFetcher()
		xml := postVolumes(t, fetcher, 24<<10, volumes, newStyle("Shrek.2.DVD"))
		menuEngine := newTestEngine(t, fetcher, nil, Options{})
		menuSource, err := menuEngine.Open(core.WithDiscNavigation(t.Context()), "legacy-rar-menu", xml)
		if err != nil {
			t.Fatal(err)
		}
		legacy := legacyDiscVaultLayout(t, menuSource.(*source))
		if menuSource.(*source).plan.disc == nil {
			t.Fatal("fixture was not recognised as a VIDEO_TS folder")
		}
		if err := menuSource.Close(); err != nil {
			t.Fatal(err)
		}
		doc, err := nzb.Parse(xml)
		if err != nil {
			t.Fatal(err)
		}
		engine := newTestEngine(t, fetcher, nil, Options{})
		src, err := engine.OpenRecord(t.Context(), "legacy-rar", &vault.Record{NZB: doc, Layout: legacy})
		if err != nil {
			t.Fatal(err)
		}
		defer src.Close()
		assertAuthoredDVDSource(t, src, feature.Duration, wantBytes)
	})
}

func legacyDiscVaultLayout(t *testing.T, src *source) *vault.Layout {
	t.Helper()
	p := src.plan
	p.mu.Lock()
	layout := p.lay
	infos := slices.Clone(p.info)
	verified := slices.Clone(p.verified)
	p.mu.Unlock()
	out := &vault.Layout{Container: string(p.kind)}
	for i, posted := range p.vols {
		out.Volumes = append(out.Volumes, vault.VolumeLayout{File: posted.idx, Size: infos[i].size, Verified: verified[i]})
	}
	member := vault.Member{Name: p.member, Size: p.size, Stored: true}
	for _, extent := range layout.ext {
		member.Extents = append(member.Extents, vault.Extent{File: p.vols[extent.vol].idx, Offset: extent.off, Size: extent.size})
	}
	prefix := make([]byte, min(p.size, 256))
	if _, err := src.ReadAt(prefix, 0); err != nil {
		t.Fatal(err)
	}
	member.PrefixHash = fmt.Sprintf("%x", sha256.Sum256(prefix))
	out.Members = []vault.Member{member}
	return out
}

func assertAuthoredDVDSource(t *testing.T, src core.MediaSource, duration time.Duration, size int64) {
	t.Helper()
	stream := src.(*source)
	if stream.plan.restored {
		t.Fatal("legacy disc member was returned without replanning")
	}
	if src.Name() != "dvd-title-1.vob" || src.Size() != size {
		t.Fatalf("ordinary DVD source = %q (%d), want dvd-title-1.vob (%d)", src.Name(), src.Size(), size)
	}
	if stream.AuthoredDuration() != duration {
		t.Fatalf("ordinary DVD duration = %v, want %v", stream.AuthoredDuration(), duration)
	}
}

func TestOrdinaryBluRayFolderUsesMainPlaylist(t *testing.T) {
	clip1 := randBytes(121, 180_000)
	clip2 := randBytes(122, 140_000)
	bonus := randBytes(123, 100_000)
	mainPlaylist := isotest.MPLS([]isotest.PlayItem{{Clip: "00001", In: 0, Out: 90000}, {Clip: "00002", In: 45000, Out: 180000}})
	bonusPlaylist := isotest.MPLS([]isotest.PlayItem{{Clip: "00003", In: 0, Out: 45000}})
	fetcher := newFakeFetcher()
	volumes := buildRAR(t, []archivetest.RARFile{
		{Name: "BDMV/INDEX.BDMV", Data: []byte("INDX0200")},
		{Name: "BDMV/PLAYLIST/00800.MPLS", Data: mainPlaylist},
		{Name: "BDMV/PLAYLIST/00001.MPLS", Data: bonusPlaylist},
		{Name: "BDMV/STREAM/00001.M2TS", Data: clip1},
		{Name: "BDMV/STREAM/00002.M2TS", Data: clip2},
		{Name: "BDMV/STREAM/00003.M2TS", Data: bonus},
	}, archivetest.RAROptions{Version: 5, VolumeSize: 128 << 10})
	doc := postVolumes(t, fetcher, 64<<10, volumes, newStyle("bluray"))
	engine := newTestEngine(t, fetcher, nil, Options{})
	src := openSource(t, engine, "bluray-main-feature", doc)
	defer src.Close()
	want := append(append([]byte(nil), clip1...), clip2...)
	if src.Name() != "playlist-00800.m2ts" || src.Size() != int64(len(want)) {
		t.Fatalf("ordinary Blu-ray source = %q (%d), want playlist-00800.m2ts (%d)", src.Name(), src.Size(), len(want))
	}
	if got := readAll(t, src, 64<<10); !bytes.Equal(got, want) {
		t.Fatal("ordinary Blu-ray bytes do not follow the main playlist")
	}
	wantDuration := 5 * time.Second
	authored := src.(interface{ AuthoredDuration() time.Duration }).AuthoredDuration()
	if authored != wantDuration {
		t.Fatalf("ordinary Blu-ray duration = %v, want %v", authored, wantDuration)
	}
	image, err := src.(*source).OpenDisc(t.Context(), t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer image.Close()
	for _, tc := range []struct {
		playlist int
		same     bool
	}{{800, true}, {1, false}} {
		selected, err := image.Select(t.Context(), discapi.PlaybackTarget{Playlist: &tc.playlist})
		if err != nil {
			t.Fatal(err)
		}
		same := src.(*source).SameDiscPlayback(selected)
		_ = selected.Close()
		if same != tc.same {
			t.Fatalf("playlist %05d equivalence = %v", tc.playlist, same)
		}
	}
	// The menu engine already parsed this MPLS. Selecting with its items
	// must plan the same bytes without opening the navigation member again.
	bound := image.(*discImage)
	layout := *bound.d
	folder := *layout.folder
	open := folder.open
	folder.open = func(ctx context.Context, name string) (*plan, error) {
		if strings.HasSuffix(name, ".MPLS") {
			t.Errorf("authored selection reopened %s", name)
		}
		return open(ctx, name)
	}
	layout.folder = &folder
	bound.d = &layout
	playlist := 800
	selected, err := image.Select(t.Context(), discapi.PlaybackTarget{
		Playlist: &playlist,
		BluRayPlayItems: []discapi.BluRayPlayItem{
			{Clip: "00001", OutTime: 90000},
			{Clip: "00002", InTime: 45000, OutTime: 180000},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer selected.Close()
	if !src.(*source).SameDiscPlayback(selected) {
		t.Fatal("parsed play items selected a different byte stream")
	}
}

func TestDiscNavigationDoesNotFetchDVDTitleVOB(t *testing.T) {
	ifo := []byte("DVDVIDEO-VMG")
	menu := randBytes(110, 96<<10)
	title := randBytes(111, 4<<20)
	image := isotest.Build("DVD", []isotest.File{
		{Path: "VIDEO_TS/VIDEO_TS.IFO", Data: ifo},
		{Path: "VIDEO_TS/VIDEO_TS.BUP", Data: ifo},
		{Path: "VIDEO_TS/VIDEO_TS.VOB", Data: menu},
		{Path: "VIDEO_TS/VTS_01_0.IFO", Data: ifo},
		{Path: "VIDEO_TS/VTS_01_0.VOB", Data: menu},
		{Path: "VIDEO_TS/VTS_01_1.VOB", Data: title},
	})
	f := newFakeFetcher()
	doc := post(t, f, 64<<10, postFile{name: "dvd.iso", data: image})
	last := postID("dvd.iso", (len(image)+(64<<10)-1)/(64<<10))
	f.setMissing(last)
	e := newTestEngine(t, f, nil, Options{})
	ctx, cancel := context.WithTimeout(core.WithDiscNavigation(t.Context()), 5*time.Second)
	defer cancel()
	src, err := e.Open(ctx, "menu-first-dvd", doc)
	if err != nil {
		t.Fatalf("menu navigation opened title bytes: %v", err)
	}
	defer src.Close()
	media, err := src.(core.DiscMediaSource).OpenDisc(ctx, t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()
	file, err := media.Open(ctx, "VIDEO_TS/VIDEO_TS.VOB")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(menu))
	_, err = file.ReadAt(got, 0)
	_ = file.Close()
	if err != nil || !bytes.Equal(got, menu) {
		t.Fatalf("menu VOB read = %v", err)
	}
	if calls := f.calls(last); calls != 0 {
		t.Fatalf("title-only tail article fetched %d times", calls)
	}
}

func TestDiscNavigationLoadsPAR2AlongsideRARDirectory(t *testing.T) {
	image := isotest.Build("DVD", []isotest.File{
		{Path: "VIDEO_TS/VIDEO_TS.IFO", Data: []byte("DVDVIDEO-VMG")},
		{Path: "VIDEO_TS/VIDEO_TS.VOB", Data: randBytes(112, 96<<10)},
		{Path: "VIDEO_TS/VTS_01_1.VOB", Data: randBytes(113, 512<<10)},
	})
	volumes := buildRAR(t, []archivetest.RARFile{{Name: "dvd.iso", Data: image}}, archivetest.RAROptions{Version: 5, VolumeSize: int64(len(image) + 1<<20)})
	if len(volumes) != 1 {
		t.Fatalf("RAR volumes = %d, want 1", len(volumes))
	}
	f := newFakeFetcher()
	f.latency = 25 * time.Millisecond
	doc := post(t, f, 8<<20,
		postFile{name: "disc.rar", data: volumes[0]},
		postFile{name: "disc.par2", data: par2Index(4096, par2test.File{Name: "disc.rar", Data: volumes[0]})},
	)
	e := newTestEngine(t, f, nil, Options{})
	ctx, cancel := context.WithTimeout(core.WithDiscNavigation(t.Context()), 5*time.Second)
	defer cancel()
	src, err := e.Open(ctx, "parallel-menu-index", doc)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if got := f.maxInflight.Load(); got < 2 {
		t.Fatalf("peak article reads = %d, PAR2 index and RAR directory were serial", got)
	}
}

func TestDiscSourceDVDCellAcrossVOBs(t *testing.T) {
	first := randBytes(100, 128*2048)
	second := randBytes(101, 128*2048)
	ifo := []byte("DVDVIDEO-VMG")
	image := isotest.Build("DVD", []isotest.File{
		{Path: "VIDEO_TS/VIDEO_TS.IFO", Data: ifo},
		{Path: "VIDEO_TS/VTS_01_1.VOB", Data: first},
		{Path: "VIDEO_TS/VTS_01_2.VOB", Data: second},
	})
	for _, test := range []struct {
		name  string
		files []postFile
		image bool
	}{
		{name: "disc image", files: []postFile{{name: "dvd.iso", data: image}}, image: true},
		{name: "posted VIDEO_TS folder", files: []postFile{
			{name: "VIDEO_TS.IFO", data: ifo},
			{name: "VTS_01_1.VOB", data: first},
			{name: "VTS_01_2.VOB", data: second},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFakeFetcher()
			doc := post(t, f, 60_000, test.files...)
			e := newTestEngine(t, f, nil, Options{})
			openCtx := core.WithDiscNavigation(t.Context())
			src, err := e.Open(openCtx, "dvd", doc)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer src.Close()
			mediaSource, ok := src.(core.DiscMediaSource)
			if !ok {
				t.Fatal("normal playback source did not retain its disc")
			}
			start, cancel := context.WithCancel(t.Context())
			media, err := mediaSource.OpenDisc(start, t.Context())
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			defer media.Close()
			raw, rawErr := media.OpenImage(t.Context())
			if raw != nil {
				_ = raw.Close()
			}
			if (rawErr == nil) != test.image {
				t.Fatalf("raw image availability = %v, want %v", rawErr, test.image)
			}
			directory := media.(interface {
				ReadDir(context.Context, string) ([]fs.DirEntry, error)
			})
			list, err := directory.ReadDir(t.Context(), "video_ts")
			if err != nil {
				t.Fatal(err)
			}
			names := make([]string, 0, len(list))
			for _, child := range list {
				names = append(names, child.Name())
			}
			if !slices.Equal(names, []string{"VIDEO_TS.IFO", "VTS_01_1.VOB", "VTS_01_2.VOB"}) {
				t.Fatalf("disc directory = %v", names)
			}
			if got := src.(*source).DiscMenus().Engine("topMenu"); got != discapi.DVD {
				t.Fatalf("engine = %s", got)
			}
			if err := src.Close(); err != nil {
				t.Fatal(err)
			}
			member, err := media.Open(t.Context(), "video_ts/video_ts.ifo")
			if err != nil {
				t.Fatal(err)
			}
			defer member.Close()
			read := make([]byte, len(ifo))
			if _, err := member.ReadAt(read, 0); err != nil || !bytes.Equal(read, ifo) {
				t.Fatalf("IFO bytes: %q, %v", read, err)
			}
			cell, err := media.Select(t.Context(), discapi.PlaybackTarget{
				DVD: &discapi.DVDTarget{VTS: 1, FirstSector: 127, LastSector: 128},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer cell.Close()
			want := append(bytes.Clone(first[len(first)-2048:]), second[:2048]...)
			if actual := readAll(t, cell, 2048); !bytes.Equal(actual, want) {
				t.Fatal("cell consists of the wrong VOB sectors")
			}
		})
	}
}

type discBackendSource struct {
	*bytes.Reader
	closed int
}

func (s *discBackendSource) Name() string      { return "backend.iso" }
func (s *discBackendSource) ReleaseID() string { return "backend:release" }
func (s *discBackendSource) Close() error      { s.closed++; return nil }

func TestDiscSourceBackendISO(t *testing.T) {
	first := randBytes(103, 32*2048)
	second := randBytes(104, 32*2048)
	source := &discBackendSource{Reader: bytes.NewReader(isotest.Build("DVD", []isotest.File{
		{Path: "VIDEO_TS/VIDEO_TS.IFO", Data: []byte("DVDVIDEO-VMG")},
		{Path: "VIDEO_TS/VTS_01_1.VOB", Data: first},
		{Path: "VIDEO_TS/VTS_01_2.VOB", Data: second},
	}))}
	feature, err := ExpandDiscSource(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	if feature.Name() != "backend.vob" || !bytes.Equal(readAll(t, feature, 2048), append(bytes.Clone(first), second...)) {
		t.Fatal("backend image did not open as its normal playback feature")
	}
	media, err := feature.(core.DiscMediaSource).OpenDisc(t.Context(), t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := feature.Close(); err != nil {
		t.Fatal(err)
	}
	cell, err := media.Select(t.Context(), discapi.PlaybackTarget{DVD: &discapi.DVDTarget{VTS: 1, FirstSector: 31, LastSector: 32}})
	if err != nil {
		t.Fatal(err)
	}
	if err := media.Close(); err != nil {
		t.Fatal(err)
	}
	if source.closed != 0 {
		t.Fatal("selected cell lost its backing reader")
	}
	want := append(bytes.Clone(first[len(first)-2048:]), second[:2048]...)
	if !bytes.Equal(readAll(t, cell, 2048), want) {
		t.Fatal("incorrect range from backend image")
	}
	if err := cell.Close(); err != nil {
		t.Fatal(err)
	}
	if source.closed != 1 {
		t.Fatalf("backend closed %d times", source.closed)
	}
}

func discBDMVFixtureMembers(t *testing.T) []archivetest.RARFile {
	t.Helper()
	root := "../../testdata/disc/hdmv"
	var members []archivetest.RARFile
	err := filepath.WalkDir(filepath.Join(root, "BDMV"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		members = append(members, archivetest.RARFile{Name: "fixture/" + filepath.ToSlash(name), Data: data})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return members
}

func TestDiscSourceBDMVInStoredRAR(t *testing.T) {
	members := discBDMVFixtureMembers(t)
	volumes := buildRAR(t, members, archivetest.RAROptions{Version: 5, VolumeSize: 32 << 10})
	f := newFakeFetcher()
	doc := postVolumes(t, f, 8<<10, volumes, newStyle("hdmv"))
	e := newTestEngine(t, f, nil, Options{})
	src := openSource(t, e, "bdmv", doc)
	if got := src.(*source).DiscMenus().Engine("topMenu"); got != discapi.HDMV {
		t.Fatalf("engine = %s", got)
	}
	media, err := src.(core.DiscMediaSource).OpenDisc(t.Context(), t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()
	if _, err := media.OpenImage(t.Context()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("archive folder image = %v", err)
	}
	p := 1
	clip, err := media.Select(t.Context(), discapi.PlaybackTarget{Playlist: &p})
	if err != nil {
		t.Fatal(err)
	}
	defer clip.Close()
	if clip.Size() <= 0 || clip.Name() != "playlist-00001.m2ts" {
		t.Fatalf("selected %s, %d bytes", clip.Name(), clip.Size())
	}
}

func TestDiscRARLayoutPersistsAcrossRestart(t *testing.T) {
	members := discBDMVFixtureMembers(t)
	volumes := buildRAR(t, members, archivetest.RAROptions{Version: 5, VolumeSize: 8 << 10})
	if len(volumes) < 3 {
		t.Fatalf("RAR volumes = %d, want a split set", len(volumes))
	}
	f := newFakeFetcher()
	doc := postVolumes(t, f, 4<<10, volumes, newStyle("cached-hdmv"))
	dir := t.TempDir()
	open := func(e *Engine) *source {
		ctx, cancel := context.WithTimeout(core.WithDiscNavigation(t.Context()), 10*time.Second)
		defer cancel()
		media, err := e.Open(ctx, "cached-hdmv", doc)
		if err != nil {
			t.Fatal(err)
		}
		src := media.(*source)
		t.Cleanup(func() { _ = src.Close() })
		return src
	}

	firstEngine := New(f, nil, Options{DiscLayoutCacheDir: dir}, nil)
	first := open(firstEngine)
	if first.plan.invalidateLayout != nil {
		t.Fatal("freshly scanned RAR unexpectedly marked as a cached layout")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := firstEngine.Close(); err != nil {
		t.Fatal(err)
	}

	secondEngine := New(f, nil, Options{DiscLayoutCacheDir: dir}, nil)
	t.Cleanup(func() { _ = secondEngine.Close() })
	second := open(secondEngine)
	if second.plan.invalidateLayout == nil {
		t.Fatal("restart rescanned RAR instead of restoring its member layout")
	}
	release, identity := second.rel.digest, rarVolumeSetIdentity(second.plan.vols)
	second.plan.invalidateLayout()
	if _, ok := secondEngine.discLayouts.Get(release, rarLayoutCacheKind, identity); ok {
		t.Fatal("invalidated persistent RAR layout remained readable")
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	rescanned := open(secondEngine)
	if rescanned.plan.invalidateLayout != nil {
		t.Fatal("next open reused an invalidated RAR layout instead of rescanning")
	}
}

func TestDiscSourceBDMVPathsFromPAR2(t *testing.T) {
	members := discBDMVFixtureMembers(t)
	var posted []postFile
	var recovery []par2test.File
	for i, m := range members {
		posted = append(posted, postFile{name: obfName(i + 1), data: m.Data})
		recovery = append(recovery, par2test.File{Name: m.Name, Data: m.Data})
	}
	f := newFakeFetcher()
	doc := post(t, f, 8<<10, append(posted, postFile{name: "disc.par2", data: par2Index(4096, recovery...)})...)
	e := newTestEngine(t, f, nil, Options{})
	src := openSource(t, e, "par2-bdmv", doc)
	if got := src.(*source).DiscMenus().Engine("topMenu"); got != discapi.HDMV {
		t.Fatalf("recovered disc format = %s", got)
	}
}

func TestDiscSourceBDMVFlatPostFromPAR2(t *testing.T) {
	members := discBDMVFixtureMembers(t)
	backup := []byte("a different backup index")
	posted := []postFile{{name: "backup-index.bdmv", subject: `"index.bdmv" yEnc (1/1)`, yName: "index.bdmv", data: backup}}
	recovery := []par2test.File{{Name: "fixture/BDMV/BACKUP/index.bdmv", Data: backup}}
	var main []byte
	for _, m := range members {
		name := filepath.Base(m.Name)
		if name == "index.bdmv" {
			main = m.Data
		}
		posted = append(posted, postFile{name: name, data: m.Data})
		recovery = append(recovery, par2test.File{Name: m.Name, Data: m.Data})
	}
	f := newFakeFetcher()
	raw := post(t, f, 16<<10, append(posted, postFile{name: "disc.par2", data: par2Index(4096, recovery...)})...)
	doc, err := debrid.EpisodeNZB(raw, &core.ReleaseTarget{MovieTitles: []string{"Example Movie"}, MovieYear: 2026})
	if err != nil {
		t.Fatal(err)
	}
	e := newTestEngine(t, f, nil, Options{})
	src := openSource(t, e, "flat-par2-bdmv", doc)
	if got := src.(*source).DiscMenus().Engine("topMenu"); got != discapi.HDMV {
		t.Fatalf("flat disc format = %s", got)
	}
	media, err := src.(core.DiscMediaSource).OpenDisc(t.Context(), t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()
	for name, want := range map[string][]byte{"BDMV/index.bdmv": main, "BDMV/BACKUP/index.bdmv": backup} {
		if len(want) == 0 {
			t.Fatalf("fixture member %s is empty", name)
		}
		file, err := media.Open(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		data := make([]byte, len(want))
		_, err = file.ReadAt(data, 0)
		file.Close()
		if err != nil || !bytes.Equal(data, want) {
			t.Fatalf("incorrect bytes for %s: %v", name, err)
		}
	}
}
