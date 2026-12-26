package app

import (
	"cmp"
	"context"
	"errors"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/arrdownload"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

type arrDownloadSource struct{ app *App }

func (s arrDownloadSource) Prepare(ctx context.Context, grab arrdownload.Grab) (arrdownload.Prepared, error) {
	if grab.Protocol == core.ProtocolTorrent {
		return s.prepareTorrent(ctx, grab)
	}
	if s.app.vault == nil || s.app.engine == nil {
		return arrdownload.Prepared{}, errors.New("Ether's Usenet sources are unavailable")
	}
	name := strings.TrimSuffix(grab.Name, ".nzb")
	data := grab.Data
	var submitted core.Release
	if grab.URL != "" {
		if s.app.indexers == nil {
			return arrdownload.Prepared{}, errors.New("Configure an Ether indexer for the NZB URL")
		}
		resolved, fetched, err := s.app.indexers.ResolveArrURL(ctx, grab.URL, name, core.ProtocolUsenet)
		if err != nil {
			return arrdownload.Prepared{}, errors.New("Ether could not fetch the NZB through a configured indexer")
		}
		submitted, data = resolved, fetched
	}
	doc, err := nzb.Parse(data)
	if errors.Is(err, nzb.ErrTooManyMissingPieces) {
		return arrdownload.Prepared{}, nzb.ErrTooManyMissingPieces
	}
	if err != nil {
		return arrdownload.Prepared{}, errors.New("The submitted NZB is invalid")
	}
	if name == "" {
		name = doc.MetaValue("name")
		if name == "" && len(doc.Files) > 0 {
			name = strings.TrimSuffix(doc.Files[0].Name, filepath.Ext(doc.Files[0].Name))
		}
	}
	if name == "" {
		return arrdownload.Prepared{}, errors.New("The NZB contains no release name")
	}
	// Keep the payload available while the grab is being checked. Committed
	// stream descriptors establish their own durable vault reference.
	releaseHold := vault.Hold(s.app.vault, string(vault.ContentKey(doc)))
	rel := core.Release{ID: doc.ContentID(), Name: name, Info: releaseparse.Parse(name), Protocol: core.ProtocolUsenet, IndexerID: vault.ArrPendingSource, Indexer: "Servarr", TitleIDs: submitted.TitleIDs, TitleIDsEchoed: submitted.TitleIDsEchoed, Private: submitted.Private}
	key, err := s.app.vault.Put(ctx, vault.PutRequest{Release: rel, NZB: data, Source: vault.ArrPendingSource})
	if err != nil {
		releaseHold()
		return arrdownload.Prepared{}, errors.New("Ether could not store the NZB in its vault")
	}
	entry, err := s.app.vault.Entry(ctx, key)
	if err != nil {
		releaseHold()
		return arrdownload.Prepared{}, errors.New("Ether could not read the NZB vault entry")
	}
	stored := vault.ReleaseFor(entry)
	stored.Name, stored.Info = rel.Name, rel.Info
	stored.TitleIDs, stored.TitleIDsEchoed, stored.Private = rel.TitleIDs, rel.TitleIDsEchoed, entry.Private || rel.Private
	rel = stored
	return arrdownload.Prepared{ID: rel.ID, Name: name, Release: rel, ReleaseHold: releaseHold, SparseUsenetFiles: doc.SparseFiles}, nil
}

func (s arrDownloadSource) prepareTorrent(ctx context.Context, grab arrdownload.Grab) (arrdownload.Prepared, error) {
	var rel core.Release
	switch {
	case strings.HasPrefix(grab.URL, "magnet:"):
		rel.InfoHash = newznab.InfoHashFromMagnet(grab.URL)
		rel.Name = newznab.MagnetValues(grab.URL).Get("dn")
		// A magnet doesn't tell us whether the torrent is private. Treat a
		// tracker-bearing magnet conservatively and keep tracker keys out of storage.
		rel.Private = len(newznab.MagnetValues(grab.URL)["tr"]) > 0
	case grab.URL != "":
		if s.app.indexers == nil {
			return arrdownload.Prepared{}, errors.New("Configure an Ether indexer for the torrent URL")
		}
		resolved, _, err := s.app.indexers.ResolveArrURL(ctx, grab.URL, "", core.ProtocolTorrent)
		if err != nil {
			return arrdownload.Prepared{}, errors.New("Ether could not resolve the torrent through a configured indexer")
		}
		rel = resolved
	default:
		meta, err := newznab.ParseTorrent(grab.Data)
		if err != nil {
			return arrdownload.Prepared{}, errors.New("The submitted torrent file is invalid")
		}
		rel.InfoHash, rel.Name, rel.Private = meta.InfoHash, meta.Name, meta.Private
	}
	hash := newznab.NormalizeInfoHash(rel.InfoHash)
	if hash == "" {
		return arrdownload.Prepared{}, errors.New("The torrent has no valid info hash")
	}
	if rel.Name == "" {
		rel.Name = newznab.MagnetValues(rel.MagnetURL).Get("dn")
	}
	if rel.Name == "" {
		rel.Name = strings.TrimSuffix(grab.Name, ".torrent")
	}
	if rel.Name == "" && len(rel.TorrentFiles) == 1 {
		rel.Name = strings.TrimSuffix(filepath.Base(rel.TorrentFiles[0].Path), filepath.Ext(rel.TorrentFiles[0].Path))
	}
	// Persist only the descriptor required to use the existing debrid cache.
	rel = core.Release{ID: "arr-torrent-" + hash, Protocol: core.ProtocolTorrent, Name: rel.Name,
		Info: releaseparse.Parse(rel.Name), InfoHash: hash, MagnetURL: newznab.BareMagnet(hash), Private: rel.Private,
		TitleIDs: rel.TitleIDs, TitleIDsEchoed: rel.TitleIDsEchoed}
	return arrdownload.Prepared{ID: hash, Name: rel.Name, Release: rel}, nil
}

func (s arrDownloadSource) Resolve(ctx context.Context, _ string, grab arrdownload.Prepared) ([]arrdownload.File, error) {
	if grab.Release.Protocol == core.ProtocolTorrent {
		return s.torrentFiles(ctx, grab.Release)
	}
	return s.usenetFiles(ctx, grab.Release, grab.SparseUsenetFiles)
}

func (s arrDownloadSource) torrentFiles(ctx context.Context, rel core.Release) ([]arrdownload.File, error) {
	if s.app.debrid == nil || !s.app.debrid.Enabled() {
		return nil, errors.New("No Ether debrid provider is configured")
	}
	files, err := s.app.debrid.ListReleaseFiles(ctx, rel)
	if err != nil {
		if errors.Is(err, core.ErrNotCached) {
			return nil, errors.New("The torrent is not cached by Ether's debrid providers")
		}
		return nil, errors.New("Ether's debrid providers could not resolve the torrent")
	}
	var out []arrdownload.File
	for i, f := range files {
		if !arrVideo(f.Path) {
			continue
		}
		if f.Size <= 0 {
			return nil, errors.New("The torrent contains an empty video file")
		}
		// Arr already checked that this exact path names a main video.
		exact := arrTarget(rel, i, &core.ReleaseTarget{ExactFile: f.Path, AllowNonVideo: true})
		out = append(out, arrdownload.File{Name: f.Path, Size: f.Size, Release: exact})
	}
	return out, nil
}

func arrVideo(name string) bool {
	info := nzb.Classify(name)
	return info.Kind == nzb.KindVideo && !arrBonus(name, info.SetName)
}

const arrBonusTag = `(?:samples?|proofs?|trailers?|featurettes?|extras?|behind[ ._-]the[ ._-]scenes|deleted[ ._-]scenes?|bonus(?:[ ._-]features?)?|interviews?|making[ ._-]of)`

var arrBonusDir = regexp.MustCompile(`(?i)^` + arrBonusTag + `$`)
var arrBonusSuffix = regexp.MustCompile(`(?i)(?:^|[ ._-])` + arrBonusTag + `$`)

func arrBonus(name, stem string) bool {
	for dir := path.Dir(strings.ReplaceAll(name, "\\", "/")); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if arrBonusDir.MatchString(path.Base(dir)) {
			return true
		}
	}
	return arrBonusSuffix.MatchString(stem)
}

type arrReadError struct {
	message string
	cause   error
}

func (e arrReadError) Error() string { return e.message }
func (e arrReadError) Unwrap() error { return e.cause }

func arrTarget(rel core.Release, file int, target *core.ReleaseTarget) core.Release {
	target.PackID = rel.ID
	rel.ID += "-file-" + strconv.Itoa(file)
	rel.Target = target
	return rel
}

func (s arrDownloadSource) usenetFiles(ctx context.Context, rel core.Release, sparseFiles []string) ([]arrdownload.File, error) {
	rec, err := s.app.vault.Get(ctx, vault.KeyOf(rel))
	if err != nil || rec == nil {
		return nil, errors.New("Ether could not read the NZB from its vault")
	}
	if s.app.releaseHealth != nil && s.app.releaseHealth.CheckBlocklist(rel, rec.XML) != nil {
		return nil, errors.New("Ether has blocked this NZB")
	}
	files, _, err := s.app.engine.ListFilesWith(ctx, rel.ID, rec.XML, true)
	if err != nil {
		return nil, errors.New("Ether could not read the NZB's file list")
	}
	var archives bool
	var out []arrdownload.File
	for _, f := range files {
		if arrVideo(f.Path) {
			target := &core.ReleaseTarget{FileIndex: &f.Index, AllowNonVideo: true}
			out = append(out, arrdownload.File{Name: f.Path, Size: f.Size, Release: arrTarget(rel, f.Index, target)})
		}
		archives = archives || nzb.Classify(f.Path).Kind.IsArchive()
	}
	if archives {
		sets, err := s.app.engine.ListArchiveSets(ctx, rec.XML)
		if err != nil {
			return nil, arrReadError{"Ether could not read the NZB archives", err}
		}
		for _, f := range files {
			set, ok := sets[f.Index]
			if !ok || arrBonus(set.Path, nzb.Classify(f.Path).SetName) {
				continue
			}
			if set.Err != nil {
				message := "Ether could not read all the files in the NZB archives"
				if errors.Is(set.Err, core.ErrArticleMissing) || errors.Is(set.Err, archive.ErrMissingVolume) {
					message = "The NZB is missing playable Usenet articles"
				}
				return nil, arrReadError{message, set.Err}
			}
			for _, member := range set.Members {
				if !arrVideo(member.Path) {
					continue
				}
				target := &core.ReleaseTarget{FileIndex: &f.Index, Member: member.Path, AllowNonVideo: true}
				exact := arrTarget(rel, f.Index, target)
				exact.ID += "-member-" + strconv.Itoa(member.Index)
				out = append(out, arrdownload.File{Name: member.Path, Size: member.Size, Release: exact})
			}
		}
	}
	if len(out) == 0 {
		for _, name := range sparseFiles {
			info := nzb.Classify(name)
			if arrVideo(name) || (info.Kind.IsArchive() && !arrBonus(name, info.SetName)) || (info.Kind == nzb.KindUnknown && nzb.IsObfuscated(name)) {
				return nil, nzb.ErrTooManyMissingPieces
			}
		}
	}
	if err := checkArrUsenetFiles(ctx, rec.XML, out, s.app.engine.CheckRelease); err != nil {
		return nil, err
	}
	return out, nil
}

func checkArrUsenetFiles(ctx context.Context, data []byte, files []arrdownload.File, check func(context.Context, string, []byte) (bool, error)) error {
	// Each check already probes multiple articles. Bound the number of files
	// in flight so large packs cannot flood the shared article pool.
	checks, checkCtx := errgroup.WithContext(ctx)
	checks.SetLimit(4)
	for _, file := range files {
		if checkCtx.Err() != nil {
			break
		}
		checks.Go(func() error {
			if err := checkCtx.Err(); err != nil {
				return err
			}
			selection, err := debrid.EpisodeNZB(data, file.Release.Target)
			if err != nil {
				return errors.New("Ether could not select a video file from the NZB")
			}
			healthy, err := check(checkCtx, file.Release.ID, selection)
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				return err
			case errors.Is(err, core.ErrArticleMissing), errors.Is(err, archive.ErrMissingVolume):
				return arrReadError{"The NZB is missing playable Usenet articles", err}
			case err != nil || !healthy:
				return arrReadError{"Ether could not check a video file in the download", err}
			default:
				return nil
			}
		})
	}
	err := checks.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (s arrDownloadSource) Pin(ctx context.Context, connection string, files []arrdownload.File) error {
	row, ok := s.app.downloadConnection(connection)
	if !ok || s.app.catalog == nil || s.app.resolver == nil {
		return nil
	}
	if row.Kind == "radarr" {
		// Prefer the main feature when several playable files match the movie.
		files = slices.Clone(files)
		slices.SortStableFunc(files, func(a, b arrdownload.File) int {
			return cmp.Compare(b.Size, a.Size)
		})
	}
	candidates := make([]core.Release, 0, len(files))
	for _, f := range files {
		rel := f.Release
		if row.Kind == "sonarr" {
			info, _ := releaseparse.ParseEpisodeMember(f.Name)
			if len(info.Episodes) > 0 || len(info.AbsoluteEpisodes) > 0 || info.AirDate != "" {
				info.Title, info.Year = rel.Info.Title, rel.Info.Year
				rel.Info = info
			} else if len(files) != 1 || rel.Info.FullSeason {
				continue
			}
			rel.Category = 5000
		}
		candidates = append(candidates, rel)
	}
	matches, err := s.app.catalog.ReleaseMatches(ctx, candidates)
	if err != nil {
		return errors.New("Ether could not match the grabbed release to its catalogue")
	}
	const note = "Grabbed by Radarr or Sonarr"
	pinned := map[core.RatingKey]bool{}
	for i, rel := range candidates {
		for _, title := range matches[i] {
			if pinned[title.Key] {
				continue
			}
			if p, ok := s.app.resolver.PinFor(title.Key); ok {
				if p.Note != note || (p.Fallback && reflect.DeepEqual(p.Release, rel)) {
					pinned[title.Key] = true
					continue
				}
			}
			if _, err := s.app.resolver.PinWithFallback(ctx, title.Key, title.Title, rel, note, true); err != nil {
				return errors.New("Ether could not save the grabbed release as preferred")
			}
			pinned[title.Key] = true
		}
	}
	return nil
}

func (s arrDownloadSource) Open(ctx context.Context, rel core.Release) (core.MediaSource, error) {
	payload, err := s.app.sources.FetchNZB(ctx, rel)
	if err != nil {
		return nil, err
	}
	return s.app.openVaultResolution(ctx, &core.Resolution{Release: rel, NZB: payload})
}
