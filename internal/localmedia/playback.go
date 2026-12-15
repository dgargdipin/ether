package localmedia

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
)

// multiFileSource is a core.MediaSource over several files read as
// one byte stream: stacked parts (cd1/cd2) and disc-folder features
// play as one item in every frontend, concatenated at the stream
// layer. Byte concatenation is exact for MPEG-TS/PS parts and disc
// clips; for other containers playback of later parts depends on the demuxer.
type multiFileSource struct {
	files     []*os.File
	ends      []int64 // cumulative end offset per file
	size      int64
	name      string
	releaseID string

	mu     sync.Mutex
	failed bool
	onFail func()
}

var _ core.MediaSource = (*multiFileSource)(nil)

func openMultiFileSource(paths []string, name, releaseID string, onFail func(), open func(string) (*os.File, error)) (*multiFileSource, error) {
	s := &multiFileSource{name: name, releaseID: releaseID, onFail: onFail}
	for _, p := range paths {
		f, err := open(p)
		if err != nil {
			_ = s.Close()
			return nil, core.ErrNotAvailable
		}
		fi, err := f.Stat()
		if err != nil || !fi.Mode().IsRegular() {
			_ = f.Close()
			_ = s.Close()
			return nil, core.ErrNotAvailable
		}
		s.files = append(s.files, f)
		s.size += fi.Size()
		s.ends = append(s.ends, s.size)
	}
	if len(s.files) == 0 || s.size <= 0 {
		_ = s.Close()
		return nil, core.ErrNotAvailable
	}
	return s, nil
}

func (s *multiFileSource) noteFail() {
	s.mu.Lock()
	first := !s.failed
	s.failed = true
	cb := s.onFail
	s.mu.Unlock()
	if first && cb != nil {
		cb()
	}
}

func (s *multiFileSource) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("localmedia: negative offset")
	}
	if off >= s.size {
		return 0, io.EOF
	}
	idx := sort.Search(len(s.ends), func(i int) bool { return off < s.ends[i] })
	var total int
	for total < len(p) && idx < len(s.ends) {
		end := s.ends[idx]
		if off == end {
			idx++
			continue
		}
		var start int64
		if idx > 0 {
			start = s.ends[idx-1]
		}
		want := int(min(int64(len(p)-total), end-off))
		n, err := s.files[idx].ReadAt(p[total:total+want], off-start)
		total += n
		off += int64(n)
		if n != want || (err != nil && !errors.Is(err, io.EOF)) {
			s.noteFail()
			return total, fmt.Errorf("%w: local file read failed", core.ErrSourceUnavailable)
		}
	}
	if total < len(p) {
		return total, io.EOF
	}
	return total, nil
}

func (s *multiFileSource) Size() int64       { return s.size }
func (s *multiFileSource) Name() string      { return s.name }
func (s *multiFileSource) ReleaseID() string { return s.releaseID }
func (s *multiFileSource) Close() error {
	var err error
	for _, f := range s.files {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}
	return err
}

// NoteFileUnreadable marks a file's root offline after a playback
// read or open failure (spec item 5: offline deletes nothing). The
// next successful scan marks it online again. It lets mid-play
// failover stop offering this root's files at once, instead of
// retrying a dead disk for every alternate.
func (s *Service) NoteFileUnreadable(ctx context.Context, fileID int64) error {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return err
	}
	root, err := s.GetRoot(ctx, f.RootID)
	if err != nil {
		return err
	}
	_, err = s.applyRootStatus(ctx, root, RootStatus{Reason: "drive offline"}, false, 0)
	return err
}

func (s *Service) failHook(root Root, fileID int64) func() {
	return func() {
		ctx := context.Background()
		if _, err := s.applyRootStatus(ctx, root, RootStatus{Reason: "drive offline"}, false, 0); err != nil {
			s.log.DebugContext(ctx, "could not mark local root offline", "file", fileID, "err", err)
		}
	}
}

// OpenSource opens a local file as a playback source: a single file
// (including .iso images, expanded downstream), stacked parts as
// one stream, or a disc folder's main feature. A read failure mid-
// play is reported as core.ErrSourceUnavailable and marks the root
// offline, so the playback manager fails over to a streaming
// release the way it does for a dead debrid link. .strm files are
// refused here: they are links, resolved at prepare time only.
func (s *Service) OpenSource(ctx context.Context, fileID int64, releaseID string) (core.MediaSource, error) {
	return s.openSource(ctx, fileID, "", releaseID)
}

func (s *Service) openSource(ctx context.Context, fileID int64, guid, releaseID string) (core.MediaSource, error) {
	full, root, f, err := s.libraryFilePath(ctx, fileID)
	if err != nil {
		return nil, err
	}
	stack, err := s.stackManifest(ctx, fileID)
	if err != nil {
		return nil, core.ErrNotAvailable
	}
	if guid != "" || strings.HasPrefix(releaseID, "local:") {
		if err := s.validateRelease(ctx, f, stack, guid, releaseID); err != nil {
			return nil, err
		}
	}
	if f.Kind == KindStrm || f.Unreadable || f.MatchState == StateIgnored {
		return nil, core.ErrNotAvailable
	}
	hook := s.failHook(root, fileID)
	open := s.fileOpener(ctx, root)
	if len(stack.members) > 0 {
		return stack.open(root.Path, path.Base(f.RelPath), releaseID, hook, open)
	}
	if f.Kind == KindDisc && isDiscFolderPath(full, open) {
		files, name, err := discFeatureFiles(full, open)
		if err != nil {
			hook()
			return nil, err
		}
		return openMultiFileSource(files, name, releaseID, hook, open)
	}
	file, err := open(full)
	if err != nil {
		hook()
		return nil, core.ErrNotAvailable
	}
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		_ = file.Close()
		hook()
		return nil, core.ErrNotAvailable
	}
	return &singleFileSource{multiFileSource: multiFileSource{
		files: []*os.File{file}, ends: []int64{fi.Size()}, size: fi.Size(),
		name: path.Base(f.RelPath), releaseID: releaseID, onFail: hook,
	}, file: file}, nil
}

func (m stackManifest) open(rootPath, name, releaseID string, hook func(), open func(string) (*os.File, error)) (*multiFileSource, error) {
	source := &multiFileSource{name: name, releaseID: releaseID, size: m.size, onFail: hook}
	for _, member := range m.members {
		file, err := open(filepath.Join(rootPath, filepath.FromSlash(member.diskPath)))
		if err != nil {
			_ = source.Close()
			return nil, core.ErrNotAvailable
		}
		source.files = append(source.files, file)
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() != member.version.Size {
			_ = source.Close()
			return nil, core.ErrNotAvailable
		}
		if !member.version.Key.IsZero() {
			dev, ino, _ := core.OpenFileID(file, info)
			current := scan.FileVersion{Size: info.Size(), ModTime: info.ModTime(), Key: scan.FileKey{Volume: dev, Index: ino}}
			if member.version.Changed(current) {
				_ = source.Close()
				return nil, core.ErrNotAvailable
			}
		}
		source.ends = append(source.ends, member.end)
	}
	return source, nil
}

// singleFileSource also satisfies core.LocalFileSource, which the
// session layer uses for change detection and direct file inputs.
type singleFileSource struct {
	multiFileSource
	file *os.File
}

var _ core.LocalFileSource = (*singleFileSource)(nil)

func (s *singleFileSource) LocalFile() *os.File { return s.file }

// OpenSourceGUID opens a current local-file playback selection.
func (s *Service) OpenSourceGUID(ctx context.Context, guid, releaseID string) (core.MediaSource, error) {
	id, ok := ParseGUID(guid)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return s.openSource(ctx, id, guid, releaseID)
}

// External subtitle formats Ether can serve as timed text. Image-
// based sidecars (.sup, .idx/.sub) are not offered as external text
// tracks.
var textSidecarExts = map[string]string{
	".srt": "srt", ".vtt": "webvtt", ".ass": "ass", ".ssa": "ssa", ".sub": "sub",
}

// SidecarRefPrefix namespaces native local-file sidecar subtitle
// ids inside the subtitle service's ExternalURL space:
// "ether-subtitle:localfile-<file id>-<sidecar id>".
const SidecarRefPrefix = "localfile-"

// SidecarRef builds the subtitle-service id for one stored sidecar.
func SidecarRef(fileID int64, id int) string {
	return fmt.Sprintf("%s%d-%d", SidecarRefPrefix, fileID, id)
}

// ParseSidecarRef reads a SidecarRef back.
func ParseSidecarRef(ref string) (fileID int64, id int, ok bool) {
	rest, cut := strings.CutPrefix(ref, SidecarRefPrefix)
	if !cut {
		return 0, 0, false
	}
	file, slot, found := strings.Cut(rest, "-")
	fileID, fileErr := strconv.ParseInt(file, 10, 64)
	id, idErr := strconv.Atoi(slot)
	return fileID, id, found && fileErr == nil && idErr == nil && fileID > 0 && id >= 0
}

// SidecarStreams returns a file's stored text sidecars as external
// subtitle streams (spec item 7), with language and forced/SDH
// flags, in the same shape provider sidecars take.
func (s *Service) SidecarStreams(ctx context.Context, fileID int64) ([]core.StreamInfo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT sc.relpath, sc.language, sc.forced, sc.sdh, sc.is_default, i.sidecar_id
		FROM local_sidecars sc JOIN local_sidecar_ids i ON i.file_id=sc.file_id AND i.relpath=sc.relpath
		WHERE sc.file_id=? ORDER BY sc.relpath`, fileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.StreamInfo
	for rows.Next() {
		var sc Sidecar
		var forced, sdh, def, id int
		if err := rows.Scan(&sc.RelPath, &sc.Language, &forced, &sdh, &def, &id); err != nil {
			return nil, err
		}
		sc.Forced, sc.SDH, sc.Default = forced != 0, sdh != 0, def != 0
		if stream, ok := textSidecarStream(fileID, id, sc); ok {
			out = append(out, stream)
		}
	}
	return out, rows.Err()
}

func textSidecarStream(fileID int64, id int, sc Sidecar) (core.StreamInfo, bool) {
	codec, ok := textSidecarExts[strings.ToLower(path.Ext(sc.RelPath))]
	if !ok {
		return core.StreamInfo{}, false
	}
	st := core.StreamInfo{
		Type: "subtitle", Codec: codec, Language: sc.Language,
		Title: path.Base(sc.RelPath), Forced: sc.Forced, Default: sc.Default,
		External: true, ExternalURL: "ether-subtitle:" + SidecarRef(fileID, id),
		ProviderTitle: "Local files",
	}
	if sc.SDH {
		hi := true
		st.HearingImpaired = &hi
	}
	return st, true
}

// OpenSidecar opens one offered sidecar by its stable id.
func (s *Service) OpenSidecar(ctx context.Context, fileID int64, id int) ([]byte, string, error) {
	raw, codec, _, err := s.OpenSidecarWithLanguage(ctx, fileID, id)
	return raw, codec, err
}

// OpenSidecarWithLanguage also returns the recorded language for text decoding.
func (s *Service) OpenSidecarWithLanguage(ctx context.Context, fileID int64, id int) ([]byte, string, string, error) {
	var sc Sidecar
	err := s.db.QueryRowContext(ctx, `SELECT sc.relpath, sc.language
		FROM local_sidecar_ids i JOIN local_sidecars sc ON sc.file_id=i.file_id AND sc.relpath=i.relpath
		WHERE i.file_id=? AND i.sidecar_id=?`, fileID, id).Scan(&sc.RelPath, &sc.Language)
	if err == sql.ErrNoRows {
		return nil, "", "", core.ErrNotFound
	}
	if err != nil {
		return nil, "", "", err
	}
	codec, ok := textSidecarExts[strings.ToLower(path.Ext(sc.RelPath))]
	if !ok {
		return nil, "", "", core.ErrNotFound
	}
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return nil, "", "", err
	}
	root, err := s.GetRoot(ctx, f.RootID)
	if err != nil {
		return nil, "", "", err
	}
	if !root.Online || !f.MissingSince.IsZero() {
		return nil, "", "", ErrRootOffline
	}
	full := filepath.Join(root.Path, filepath.FromSlash(sc.RelPath))
	file, err := s.fileOpener(ctx, root)(full)
	if err != nil {
		return nil, "", "", core.ErrNotAvailable
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, "", "", core.ErrNotAvailable
	}
	return data, codec, sc.Language, nil
}

// TitleSidecarStreams returns the external subtitle streams of
// every matched local file for one title (movie: season<0), for the
// frontend sidecar catalog. Indexed reads only.
func (s *Service) TitleSidecarStreams(ctx context.Context, id TitleIdentity, season, episode int) ([]core.StreamInfo, error) {
	rels, err := s.LocalReleases(ctx, id, season, episode)
	if err != nil {
		return nil, err
	}
	var out []core.StreamInfo
	for _, rel := range rels {
		fileID, ok := ParseGUID(rel.GUID)
		if !ok {
			continue
		}
		streams, err := s.SidecarStreams(ctx, fileID)
		if err != nil {
			return nil, err
		}
		out = append(out, streams...)
	}
	return out, nil
}

// NextEpisodeFile returns the matched local file for the episode
// right after a file's last episode in the same season, for lazy
// next-episode preparation while the current episode plays.
func (s *Service) NextEpisodeFile(ctx context.Context, fileID int64) (File, bool, error) {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return File{}, false, err
	}
	if f.MatchKind != "episode" || len(f.Episodes) == 0 {
		return File{}, false, nil
	}
	last := f.Episodes[len(f.Episodes)-1]
	id := TitleIdentity{Key: f.TitleKey, TMDB: f.TMDB, IMDB: f.IMDB, TVDB: f.TVDB, AniDB: f.AniDB}
	rels, err := s.LocalReleases(ctx, id, last.Season, last.Episode+1)
	if err != nil || len(rels) == 0 {
		return File{}, false, err
	}
	nextID, ok := ParseGUID(rels[0].GUID)
	if !ok {
		return File{}, false, nil
	}
	next, err := s.GetFile(ctx, nextID)
	return next, err == nil, err
}
