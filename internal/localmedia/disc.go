package localmedia

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/iso"
)

// Disc folder playback (spec item 7): a BDMV or VIDEO_TS folder is
// played as its main feature — the longest Blu-ray playlist's clips
// in order, or the largest DVD title set's VOBs in order — byte-
// concatenated at the stream layer, which is exact for MPEG-TS and
// MPEG-PS. Disc menus for folder sources are not offered: the disc
// session engine (internal/disc) takes ISO images and mounted
// sources; an .iso local file keeps that full path because it opens
// as an ordinary file and stream.ExpandDiscSource expands it
// downstream.

// DiscRootOf normalises a stored disc-folder path to the folder that
// holds BDMV/ or VIDEO_TS/. Stored relpaths name either that folder
// or the BDMV/VIDEO_TS child itself.
func DiscRootOf(abs string) string {
	base := strings.ToUpper(filepath.Base(abs))
	if base == "BDMV" || base == "VIDEO_TS" {
		return filepath.Dir(abs)
	}
	return abs
}

// IsDiscFolderPath reports whether abs is a disc root (or its
// BDMV/VIDEO_TS child) rather than a file.
func IsDiscFolderPath(abs string) bool {
	return isDiscFolderPath(abs, os.Open)
}

func isDiscFolderPath(abs string, open func(string) (*os.File, error)) bool {
	root := DiscRootOf(abs)
	for _, sub := range []string{"BDMV", "VIDEO_TS"} {
		if st, err := discStat(filepath.Join(root, sub), open); err == nil && st.IsDir() {
			return true
		}
	}
	return false
}

// DiscFeatureFiles returns the main feature's files of a disc folder
// in play order, plus a display name carrying a stream extension.
func DiscFeatureFiles(abs string) ([]string, string, error) {
	return discFeatureFiles(abs, os.Open)
}

func discFeatureFiles(abs string, open func(string) (*os.File, error)) ([]string, string, error) {
	root := DiscRootOf(abs)
	if files, ok := blurayFeature(root, open); ok {
		return files, filepath.Base(root) + ".m2ts", nil
	}
	if files, ok := dvdFeature(root, open); ok {
		return files, filepath.Base(root) + ".vob", nil
	}
	return nil, "", core.ErrNotAvailable
}

func blurayFeature(root string, open func(string) (*os.File, error)) ([]string, bool) {
	playlistDir := filepath.Join(root, "BDMV", "PLAYLIST")
	streamDir := filepath.Join(root, "BDMV", "STREAM")
	entries, err := discReadDir(playlistDir, open)
	if err != nil {
		return largestStream(streamDir, ".m2ts", open)
	}
	var best *iso.MPLSPlayList
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".mpls") {
			continue
		}
		f, err := open(filepath.Join(playlistDir, e.Name()))
		if err != nil {
			continue
		}
		data, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil {
			continue
		}
		pl, err := iso.ParseMPLS(data)
		if err != nil || len(pl.PlayItems) == 0 {
			continue
		}
		if best == nil || pl.DurationTicks() > best.DurationTicks() {
			best = pl
		}
	}
	if best == nil {
		// No readable playlist: the largest stream is the usual
		// single-file feature rip.
		return largestStream(streamDir, ".m2ts", open)
	}
	var files []string
	for _, it := range best.PlayItems {
		p := filepath.Join(streamDir, it.ClipName+".m2ts")
		if _, err := discStat(p, open); err != nil {
			p = filepath.Join(streamDir, it.ClipName+".M2TS")
			if _, err := discStat(p, open); err != nil {
				return largestStream(streamDir, ".m2ts", open)
			}
		}
		files = append(files, p)
	}
	return files, len(files) > 0
}

func largestStream(dir, ext string, open func(string) (*os.File, error)) ([]string, bool) {
	entries, err := discReadDir(dir, open)
	if err != nil {
		return nil, false
	}
	var best string
	var bestSize int64
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ext) {
			continue
		}
		fi, err := e.Info()
		if err == nil && fi.Size() > bestSize {
			best, bestSize = filepath.Join(dir, e.Name()), fi.Size()
		}
	}
	if best == "" {
		return nil, false
	}
	return []string{best}, true
}

var vobTitleRE = regexp.MustCompile(`(?i)^VTS_(\d\d)_(\d)\.VOB$`)

func dvdFeature(root string, open func(string) (*os.File, error)) ([]string, bool) {
	dir := filepath.Join(root, "VIDEO_TS")
	entries, err := discReadDir(dir, open)
	if err != nil {
		return nil, false
	}
	type vob struct {
		path string
		part string
		size int64
	}
	sets := map[string][]vob{}
	sizes := map[string]int64{}
	for _, e := range entries {
		m := vobTitleRE.FindStringSubmatch(e.Name())
		if m == nil || m[2] == "0" { // _0 is the menu VOB
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		sets[m[1]] = append(sets[m[1]], vob{filepath.Join(dir, e.Name()), m[2], fi.Size()})
		sizes[m[1]] += fi.Size()
	}
	var bestSet string
	var bestSize int64
	for set, size := range sizes {
		if size > bestSize {
			bestSet, bestSize = set, size
		}
	}
	if bestSet == "" {
		return nil, false
	}
	vobs := sets[bestSet]
	sort.Slice(vobs, func(i, j int) bool { return vobs[i].part < vobs[j].part })
	files := make([]string, len(vobs))
	for i, v := range vobs {
		files[i] = v.path
	}
	return files, true
}

func discStat(name string, open func(string) (*os.File, error)) (os.FileInfo, error) {
	f, err := open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

func discReadDir(name string, open func(string) (*os.File, error)) ([]os.DirEntry, error) {
	f, err := open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})
	return entries, err
}
