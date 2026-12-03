package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

const maxOverrideTorrent = 4 << 20

type overrideInput struct {
	Key      string             `json:"key"`
	Mode     sourceOverrideMode `json:"mode"`
	Magnet   string             `json:"magnet,omitempty"`
	Torrent  []byte             `json:"torrent,omitempty"`
	Mappings map[string]string  `json:"mappings,omitempty"`
}

type overrideMapping struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Path   string `json:"path,omitempty"`
	Status string `json:"status"`
}

type overridePreview struct {
	Name     string             `json:"name"`
	InfoHash string             `json:"infoHash"`
	Files    []core.ReleaseFile `json:"files"`
	Mappings []overrideMapping  `json:"mappings"`
	CanSave  bool               `json:"canSave"`
	Notice   string             `json:"notice,omitempty"`
}

type overrideSummary struct {
	Key       string             `json:"key"`
	Title     string             `json:"title"`
	Mode      sourceOverrideMode `json:"mode"`
	Name      string             `json:"name"`
	InfoHash  string             `json:"infoHash"`
	Mapped    int                `json:"mapped"`
	UpdatedAt time.Time          `json:"updatedAt"`
}

func summarizeOverride(o sourceOverride) overrideSummary {
	return overrideSummary{Key: o.Key.String(), Title: o.Title, Mode: o.Mode, Name: o.Release.Name, InfoHash: o.Release.InfoHash, Mapped: len(o.Files), UpdatedAt: o.UpdatedAt}
}

func (h *consoleAPI) listOverrides(w http.ResponseWriter, _ *http.Request) {
	entries := h.s.listSourceOverrides()
	out := make([]overrideSummary, 0, len(entries))
	for _, entry := range entries {
		out = append(out, summarizeOverride(entry))
	}
	consoleJSON(w, http.StatusOK, map[string]any{"overrides": out})
}

func overrideKey(w http.ResponseWriter, raw string) (core.RatingKey, bool) {
	key, err := core.ParseRatingKey(strings.TrimSpace(raw))
	if err == nil && (pinnableKey(key) || key.Kind() == core.KindSeason || key.Kind() == core.KindShow) {
		return key, true
	}
	consoleError(w, http.StatusBadRequest, "invalid", "select a movie, an episode, a season or a show")
	return 0, false
}

func (h *consoleAPI) removeOverride(w http.ResponseWriter, r *http.Request) {
	key, ok := overrideKey(w, r.PathValue("key"))
	if !ok {
		return
	}
	if err := h.s.deleteSourceOverride(r.Context(), key); err != nil {
		h.fail(w, err)
		return
	}
	h.s.sourceOverridesChanged(key)
	h.invalidate(key)
	w.WriteHeader(http.StatusNoContent)
}

func (h *consoleAPI) previewOverride(w http.ResponseWriter, r *http.Request) {
	h.handleOverride(w, r, false)
}
func (h *consoleAPI) putOverride(w http.ResponseWriter, r *http.Request) {
	h.handleOverride(w, r, true)
}

func (h *consoleAPI) handleOverride(w http.ResponseWriter, r *http.Request, save bool) {
	var input overrideInput
	body := json.NewDecoder(http.MaxBytesReader(w, r.Body, 6<<20))
	body.DisallowUnknownFields()
	if body.Decode(&input) != nil || body.Decode(new(any)) != io.EOF {
		consoleError(w, http.StatusBadRequest, "invalid", "invalid source override request")
		return
	}
	key, ok := overrideKey(w, input.Key)
	if !ok {
		return
	}
	if input.Mode == "" {
		input.Mode = preferSource
	}
	if input.Mode != preferSource && input.Mode != onlySource {
		consoleError(w, http.StatusBadRequest, "invalid", "mode must be prefer or only")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	title, ok := h.title(w, ctx, key)
	if !ok {
		return
	}
	entry, preview, err := h.prepareSourceOverride(ctx, title, input)
	if err != nil {
		if errors.Is(err, errInvalidSourceOverride) {
			consoleError(w, http.StatusBadRequest, "invalid", err.Error())
		} else {
			h.fail(w, err)
		}
		return
	}
	if !save {
		consoleJSON(w, http.StatusOK, preview)
		return
	}
	if !preview.CanSave {
		consoleError(w, http.StatusUnprocessableEntity, "unmapped", "select at least one valid file before saving the override")
		return
	}
	if err := h.s.saveSourceOverride(ctx, entry); err != nil {
		h.fail(w, err)
		return
	}
	h.s.sourceOverridesChanged(key)
	h.invalidate(key)
	consoleJSON(w, http.StatusOK, summarizeOverride(entry))
}

func importOverrideSource(input overrideInput) (core.Release, []core.ReleaseFile, error) {
	magnet := strings.TrimSpace(input.Magnet)
	if (magnet == "") == (len(input.Torrent) == 0) {
		return core.Release{}, nil, fmt.Errorf("supply one magnet or one .torrent file: %w", errInvalidSourceOverride)
	}
	var hash, name string
	var files []core.ReleaseFile
	private := false
	if len(input.Torrent) > 0 {
		if len(input.Torrent) > maxOverrideTorrent {
			return core.Release{}, nil, fmt.Errorf(".torrent file exceeds 4 MiB: %w", errInvalidSourceOverride)
		}
		meta, err := newznab.ParseTorrent(input.Torrent)
		if err != nil {
			return core.Release{}, nil, fmt.Errorf("invalid BitTorrent v1 metadata: %w", errInvalidSourceOverride)
		}
		hash, name, files, private = meta.InfoHash, meta.Name, meta.Files, meta.Private
		magnet = newznab.MagnetFor(hash, name, meta.Trackers)
		if private {
			magnet = newznab.BareMagnet(hash)
		}
	} else {
		if len(magnet) > 16384 {
			return core.Release{}, nil, fmt.Errorf("magnet link is too long: %w", errInvalidSourceOverride)
		}
		hash = newznab.InfoHashFromMagnet(magnet)
		if hash == "" {
			return core.Release{}, nil, fmt.Errorf("magnet must contain a BitTorrent v1 info hash: %w", errInvalidSourceOverride)
		}
		values := newznab.MagnetValues(magnet)
		name = values.Get("dn")
		// Store the normalized hash, name, and tracker URLs supported by the existing torrent pipeline.
		magnet = newznab.MagnetFor(hash, name, values["tr"])
	}
	if name = strings.TrimSpace(name); name == "" {
		name = "Torrent " + hash[:12]
	}
	rel := core.Release{ID: "override:" + hash, InfoHash: hash, MagnetURL: magnet, Name: name, Info: releaseparse.Parse(name), Indexer: "Source override", Protocol: core.ProtocolTorrent, Private: private, FileCount: len(files)}
	return rel, files, nil
}

func (h *consoleAPI) overrideTargets(ctx context.Context, title *core.Title) ([]core.Title, error) {
	if pinnableKey(title.Key) {
		return []core.Title{*title}, nil
	}
	children, err := h.deps.Catalog.Children(ctx, title.Key)
	if err != nil {
		return nil, err
	}
	if title.Key.Kind() == core.KindSeason {
		return children, nil
	}
	var episodes []core.Title
	for _, child := range children {
		if child.Key.Kind() == core.KindEpisode {
			episodes = append(episodes, child)
		}
		if child.Key.Kind() != core.KindSeason {
			continue
		}
		leaves, err := h.deps.Catalog.Children(ctx, child.Key)
		if err != nil {
			return nil, err
		}
		episodes = append(episodes, leaves...)
	}
	return episodes, nil
}

func (h *consoleAPI) prepareSourceOverride(ctx context.Context, title *core.Title, input overrideInput) (sourceOverride, overridePreview, error) {
	rel, files, err := importOverrideSource(input)
	if err != nil {
		return sourceOverride{}, overridePreview{}, err
	}
	entry := sourceOverride{Key: title.Key, Title: consoleTitleName(title), Mode: input.Mode, Release: rel, Files: map[string]core.ReleaseFile{}, UpdatedAt: h.s.now()}
	preview := overridePreview{Name: rel.Name, InfoHash: rel.InfoHash, Files: []core.ReleaseFile{}, Mappings: []overrideMapping{}}
	if len(files) == 0 && h.deps.TorrentFiles != nil {
		files, err = h.deps.TorrentFiles(ctx, rel)
		if ctx.Err() != nil {
			return entry, preview, ctx.Err()
		}
		if err != nil && !errors.Is(err, core.ErrNotCached) && !errors.Is(err, debrid.ErrNoProvider) {
			return entry, preview, errors.New("could not read torrent files from the configured debrid providers")
		}
	}
	leaf := pinnableKey(title.Key)
	if len(files) == 0 {
		if len(input.Mappings) != 0 {
			return entry, preview, fmt.Errorf("files are not available for mapping: %w", errInvalidSourceOverride)
		}
		preview.CanSave = leaf
		preview.Notice = "Torrent files are unavailable. Upload the .torrent file to preview the mapping."
		if leaf {
			preview.Notice = "Torrent files are unavailable. Ether will verify the file when it plays."
		}
		return entry, preview, nil
	}
	filesByPath := make(map[string]core.ReleaseFile, len(files))
	videos := make([]debrid.File, 0, len(files))
	for _, file := range files {
		if ctx.Err() != nil {
			return entry, preview, ctx.Err()
		}
		video := debrid.File{Path: file.Path, Size: file.Size}
		if _, err := debrid.ChooseFile([]debrid.File{video}, nil); err != nil {
			continue
		}
		if _, ok := filesByPath[file.Path]; ok {
			continue
		}
		filesByPath[file.Path] = file
		videos = append(videos, video.WithParsedPath())
		preview.Files = append(preview.Files, file)
	}
	entry.Release.FileCount = len(files)
	targets, err := h.overrideTargets(ctx, title)
	if err != nil {
		return entry, preview, err
	}
	used := map[string]int{}
	manualPaths := map[string]string{}
	seen := map[string]bool{}
	for i := range targets {
		if ctx.Err() != nil {
			return entry, preview, ctx.Err()
		}
		target := &targets[i]
		key := target.Key.String()
		if !pinnableKey(target.Key) || seen[key] {
			continue
		}
		seen[key] = true
		row := overrideMapping{Key: key, Title: consoleTitleName(target), Status: "missing"}
		if selected, manual := input.Mappings[key]; manual {
			if selected != "" {
				if _, ok := filesByPath[selected]; !ok {
					return entry, preview, fmt.Errorf("selected path is not a playable file: %w", errInvalidSourceOverride)
				}
				if manualPaths[selected] != "" {
					return entry, preview, fmt.Errorf("a file was assigned to more than one episode: %w", errInvalidSourceOverride)
				}
				manualPaths[selected] = key
				row.Path, row.Status = selected, "mapped"
			}
		} else {
			search := h.s.numberedRequest(ctx, h.s.searchRequest(ctx, target), true)
			candidate, _ := entry.releaseFor(target, search)
			// Require a unique match for a pack. Removing the winner and
			// trying again detects duplicate encodes and ambiguous numbering.
			if file, err := debrid.ChooseFile(videos, candidate.Target); err == nil {
				if !leaf && len(videos) == 1 && len(releaseparse.Parse(file.Path).Episodes) == 0 && len(releaseparse.Parse(file.Path).AbsoluteEpisodes) == 0 {
					row.Status = "ambiguous"
				} else {
					remaining := make([]debrid.File, 0, len(videos)-1)
					for _, f := range videos {
						if f.Path != file.Path {
							remaining = append(remaining, f)
						}
					}
					if _, err := debrid.ChooseFile(remaining, candidate.Target); err == nil {
						row.Status = "ambiguous"
					} else {
						row.Path, row.Status = file.Path, "mapped"
					}
				}
			}
		}
		if row.Path != "" {
			used[row.Path]++
		}
		preview.Mappings = append(preview.Mappings, row)
	}
	for key := range input.Mappings {
		if !seen[key] {
			return entry, preview, fmt.Errorf("mapping is outside the selected title: %w", errInvalidSourceOverride)
		}
	}
	for i := range preview.Mappings {
		row := &preview.Mappings[i]
		if used[row.Path] > 1 && manualPaths[row.Path] != row.Key {
			row.Path, row.Status = "", "ambiguous"
		}
		if row.Path != "" {
			entry.Files[row.Key] = filesByPath[row.Path]
		}
	}
	preview.CanSave = len(entry.Files) > 0
	return entry, preview, nil
}
