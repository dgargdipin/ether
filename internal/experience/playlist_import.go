package experience

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/playlistimport"
)

// PluginImporter is a plugin catalogue that imports playlists: it reads
// playlist links and finds its own items for described tracks.
type PluginImporter interface {
	ImportSupport(ctx context.Context, lib core.Library) (links []string, identify bool)
	ImportLink(ctx context.Context, lib core.Library, url string) (core.KindImportResponse, error)
	IdentifyTracks(ctx context.Context, lib core.Library, tracks []core.ImportTrack) ([]core.ImportMatch, error)
}

const (
	importBatch      = 25
	importKeep       = 24 * time.Hour
	importMaxAsks    = 3
	importRunTimeout = 10 * time.Minute
	maxImportJobs    = 200
)

type importJob struct {
	mu         sync.Mutex
	id         string
	viewer     int64
	library    core.Library
	created    time.Time
	state      string
	name       string
	desc       string
	tracks     []core.ImportTrack
	done       int
	matches    map[int]core.ImportMatch
	unresolved map[int]string
	errorCode  string
	truncated  bool
	total      int
}

type importJobs struct {
	mu   sync.Mutex
	jobs map[string]*importJob
}

var importsMu sync.Mutex

func (s *Service) importRegistry() *importJobs {
	importsMu.Lock()
	defer importsMu.Unlock()
	if s.imports == nil {
		s.imports = &importJobs{jobs: map[string]*importJob{}}
	}
	return s.imports
}

// terminal is read under the job lock.
func (j *importJob) terminal() bool {
	return j.state == "done" || j.state == "failed"
}

func (r *importJobs) put(j *importJob) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	var oldest string
	var at time.Time
	for id, old := range r.jobs {
		old.mu.Lock()
		terminal := old.terminal()
		old.mu.Unlock()
		if !terminal {
			continue
		}
		if now.Sub(old.created) > importKeep {
			delete(r.jobs, id)
		} else if oldest == "" || old.created.Before(at) {
			oldest, at = id, old.created
		}
	}
	if len(r.jobs) >= maxImportJobs {
		if oldest == "" {
			return false
		}
		delete(r.jobs, oldest)
	}
	r.jobs[j.id] = j
	return true
}

func (r *importJobs) get(id string) (*importJob, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.getLocked(id)
}

func (r *importJobs) getLocked(id string) (*importJob, bool) {
	j, ok := r.jobs[id]
	if ok {
		j.mu.Lock()
		expired := j.terminal() && time.Since(j.created) > importKeep
		j.mu.Unlock()
		if expired {
			delete(r.jobs, id)
			return nil, false
		}
	}
	return j, ok
}

func (s *Service) importer() (PluginImporter, bool) {
	imp, ok := s.d.PluginLibraries.(PluginImporter)
	return imp, ok && s.d.PluginLibraries != nil
}

// PlaylistImportSupport answers the playlist link sites any library reads
// and whether files can be imported at all.
func (s *Service) PlaylistImportSupport(ctx context.Context) ([]string, bool) {
	imp, ok := s.importer()
	if !ok {
		return nil, false
	}
	libs, err := s.d.PluginLibraries.Libraries(ctx)
	if err != nil {
		return nil, false
	}
	var links []string
	files := false
	for _, lib := range libs {
		l, identify := imp.ImportSupport(ctx, lib)
		if !identify {
			continue
		}
		files = true
		for _, site := range l {
			if !slices.Contains(links, site) {
				links = append(links, site)
			}
		}
	}
	sort.Strings(links)
	return links, files
}

// StartPlaylistImport starts importing a link or file into a library the
// viewer can see; it reads and matches in the background.
func (s *Service) StartPlaylistImport(ctx context.Context, viewer *core.Viewer, req frontend.PlaylistImportRequest) (string, error) {
	imp, ok := s.importer()
	if !ok {
		return "", core.ErrNotAvailable
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return "", err
	}
	lib, err := s.d.PluginLibraries.Library(ctx, req.Library)
	if err != nil || !v.AllowsLibrary(lib.ID) {
		return "", core.ErrNotFound
	}
	links, identify := imp.ImportSupport(ctx, lib)
	if !identify {
		return "", core.ErrUnsupportedImport
	}
	j := &importJob{id: newImportID(), viewer: v.ID, library: lib, created: time.Now(), matches: map[int]core.ImportMatch{}, unresolved: map[int]string{}}
	switch {
	case strings.TrimSpace(req.URL) != "":
		if !linkFromSites(req.URL, links) {
			return "", core.ErrUnsupportedImport
		}
		j.state = "reading"
	default:
		source, err := playlistimport.ParseSource(req.FileFormat, req.FileText)
		if err != nil {
			return "", core.ErrUnsupportedImport
		}
		j.setSource(source)
		if j.name == "" {
			j.name = strings.TrimSuffix(req.FileName, fileExt(req.FileName))
		}
	}
	if !s.importRegistry().put(j) {
		return "", frontend.ErrPlaylistImportCapacity
	}
	s.launchImport(ctx, imp, j, strings.TrimSpace(req.URL))
	return j.id, nil
}

func (j *importJob) setSource(source playlistimport.Source) {
	j.state, j.name, j.tracks = "matching", source.Name, source.Tracks
	j.truncated, j.total = source.Truncated, source.Total
}

// RetryPlaylistImport resumes identification for tracks still without answers.
func (s *Service) RetryPlaylistImport(ctx context.Context, viewer *core.Viewer, id string) error {
	imp, ok := s.importer()
	if !ok {
		return core.ErrNotAvailable
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return err
	}
	r := s.importRegistry()
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.getLocked(id)
	if !ok || j.viewer != v.ID || !v.AllowsLibrary(j.library.ID) {
		return core.ErrNotFound
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.terminal() || len(j.unresolved) == 0 {
		return core.ErrNotAvailable
	}
	j.state, j.errorCode = "matching", ""
	j.created = time.Now()
	j.done = len(j.matches)
	clear(j.unresolved)
	s.launchImport(ctx, imp, j, "")
	return nil
}

func (s *Service) launchImport(ctx context.Context, imp PluginImporter, j *importJob, url string) {
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), importRunTimeout)
	go func() {
		defer cancel()
		s.runImport(runCtx, imp, j, url)
	}()
}

func fileExt(name string) string {
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		return name[i:]
	}
	return ""
}

func newImportID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *Service) runImport(ctx context.Context, imp PluginImporter, j *importJob, url string) {
	fail := func(code string) {
		j.mu.Lock()
		j.state, j.errorCode = "failed", code
		j.mu.Unlock()
	}
	if url != "" {
		page, err := imp.ImportLink(ctx, j.library, url)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				fail("unsupported_link")
			} else {
				fail("unavailable")
			}
			return
		}
		source := playlistimport.FromLink(page)
		if len(source.Tracks) == 0 {
			fail("empty")
			return
		}
		j.mu.Lock()
		j.setSource(source)
		j.desc = page.Description
		j.mu.Unlock()
	}
	asks := make([]int, len(j.tracks))
	var pending []int
	j.mu.Lock()
	for i := range j.tracks {
		if _, ok := j.matches[i]; !ok {
			pending = append(pending, i)
		}
	}
	j.mu.Unlock()
	transportFailed := false
	for len(pending) > 0 && ctx.Err() == nil {
		batch := pending[:min(importBatch, len(pending))]
		tracks := make([]core.ImportTrack, len(batch))
		for n, idx := range batch {
			tracks[n] = j.tracks[idx]
			asks[idx]++
		}
		matches, err := imp.IdentifyTracks(ctx, j.library, tracks)
		answered := map[int]core.ImportMatch{}
		if err == nil {
			for _, m := range matches {
				if m.Index >= 0 && m.Index < len(batch) {
					m.Index = batch[m.Index]
					answered[m.Index] = m
				}
			}
		}
		var next []int
		j.mu.Lock()
		for _, idx := range batch {
			if m, ok := answered[idx]; ok {
				j.matches[idx] = m
				j.done++
			} else if asks[idx] >= importMaxAsks {
				reason := "unresolved"
				if err != nil {
					reason = "unavailable"
					transportFailed = true
				}
				j.unresolved[idx] = reason
				j.done++
			} else {
				next = append(next, idx)
			}
		}
		j.mu.Unlock()
		pending = append(next, pending[len(batch):]...)
	}
	j.mu.Lock()
	switch {
	case ctx.Err() != nil && (len(pending) > 0 || transportFailed):
		j.state, j.errorCode = "failed", "timeout"
		for _, idx := range pending {
			j.unresolved[idx] = "timeout"
		}
	case transportFailed:
		j.state, j.errorCode = "failed", "unavailable"
	default:
		j.state = "done"
	}
	j.mu.Unlock()
}

// PlaylistImport answers an import's progress and, as it goes, which tracks
// matched (as titles the viewer can see) and which did not, and why.
func (s *Service) PlaylistImport(ctx context.Context, viewer *core.Viewer, id string) (frontend.PlaylistImport, error) {
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.PlaylistImport{}, err
	}
	j, ok := s.importRegistry().get(id)
	if !ok || j.viewer != v.ID {
		return frontend.PlaylistImport{}, core.ErrNotFound
	}
	j.mu.Lock()
	out := frontend.PlaylistImport{ID: j.id, State: j.state, Name: j.name, Description: j.desc, Total: len(j.tracks), Done: j.done, Error: j.errorCode, Truncated: j.truncated, SourceTotal: j.total}
	tracks := append([]core.ImportTrack(nil), j.tracks...)
	matches := make(map[int]core.ImportMatch, len(j.matches))
	for k, m := range j.matches {
		matches[k] = m
	}
	for idx, track := range tracks {
		if reason, ok := j.unresolved[idx]; ok {
			out.Unresolved = append(out.Unresolved, frontend.ImportUnresolved{Index: idx, Source: track, Reason: reason})
		}
	}
	out.CanRetry = j.terminal() && len(out.Unresolved) > 0
	out.Retryable = out.CanRetry
	j.mu.Unlock()

	var keys []core.RatingKey
	for _, m := range matches {
		if m.Key != 0 {
			keys = append(keys, m.Key)
		}
		keys = append(keys, m.Candidates...)
	}
	visible := map[core.RatingKey]core.Title{}
	if len(keys) > 0 {
		views, err := s.d.PluginLibraries.ItemsMany(ctx, keys)
		if err != nil {
			return out, err
		}
		titles := make([]core.Title, 0, len(views))
		for _, piv := range views {
			titles = append(titles, piv.Title)
		}
		shown, err := s.filterPluginTitles(ctx, v, titles, frontend.ItemQuery{})
		if err != nil {
			return out, err
		}
		for _, t := range shown {
			visible[t.Key] = t
		}
	}
	for idx := range tracks {
		m, ok := matches[idx]
		if !ok {
			continue
		}
		if t, ok := visible[m.Key]; ok && m.Key != 0 {
			out.Matched = append(out.Matched, frontend.ImportMatched{Index: idx, Source: tracks[idx], Title: t, By: m.By})
			continue
		}
		u := frontend.ImportUnmatched{Index: idx, Source: tracks[idx], Reason: "not_found"}
		for _, k := range m.Candidates {
			if t, ok := visible[k]; ok {
				u.Candidates = append(u.Candidates, t)
			}
		}
		if len(u.Candidates) > 0 {
			u.Reason = "ambiguous"
		}
		out.Unmatched = append(out.Unmatched, u)
	}
	return out, nil
}

// SavePlaylistImport saves a finished import as the viewer's playlist, in
// source order: matched tracks not excluded, and ambiguous tracks the viewer
// chose a release for.
func (s *Service) SavePlaylistImport(ctx context.Context, viewer *core.Viewer, id, name string, exclude []int, choose map[int]core.RatingKey) (*core.Playlist, error) {
	result, err := s.PlaylistImport(ctx, viewer, id)
	if err != nil {
		return nil, err
	}
	if result.State != "done" {
		return nil, core.ErrNotAvailable
	}
	picked := map[int]core.RatingKey{}
	for _, m := range result.Matched {
		picked[m.Index] = m.Title.Key
	}
	for _, u := range result.Unmatched {
		k, ok := choose[u.Index]
		if !ok {
			continue
		}
		if !slices.ContainsFunc(u.Candidates, func(t core.Title) bool { return t.Key == k }) {
			return nil, core.ErrInvalidImportChoice
		}
		picked[u.Index] = k
	}
	for idx := range choose {
		if _, ok := picked[idx]; !ok {
			return nil, core.ErrInvalidImportChoice
		}
	}
	for _, idx := range exclude {
		delete(picked, idx)
	}
	order := make([]int, 0, len(picked))
	for idx := range picked {
		order = append(order, idx)
	}
	sort.Ints(order)
	keys := make([]core.RatingKey, 0, len(order))
	for _, idx := range order {
		keys = append(keys, picked[idx])
	}
	if strings.TrimSpace(name) == "" {
		name = result.Name
	}
	if strings.TrimSpace(name) == "" {
		name = "Imported playlist"
	}
	return s.CreateViewerPlaylist(ctx, viewer, name, keys)
}

// linkFromSites reports whether a link's host names one of the sites the
// library reads (deezer.com for "deezer"), so other links fail at once.
func linkFromSites(raw string, sites []string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, site := range sites {
		if site != "" && (host == site+".com" || strings.HasSuffix(host, "."+site+".com") || strings.Contains(host, site)) {
			return true
		}
	}
	return false
}
