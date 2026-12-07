package clientlaunch

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
)

const resumePath = "resume"
const maxResumeState = 32 << 20
const maxResumeThumbnail = 256 << 10

var resumeGeneration = regexp.MustCompile("^[a-f0-9]{32}$")

type ResumeSpec struct {
	Format        string `json:"format"`
	Compatibility string `json:"compatibilityKey"`
	MaxStateBytes int64  `json:"maxStateBytes"`
}

func (s ResumeSpec) valid() bool {
	return s.MaxStateBytes > 0 && s.MaxStateBytes <= maxResumeState &&
		s.Format != "" && len(s.Format) <= 128 && plainResumeText(s.Format) &&
		s.Compatibility != "" && len(s.Compatibility) <= 128 && plainResumeText(s.Compatibility)
}

func plainResumeText(value string) bool {
	return strings.IndexFunc(value, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}

type ResumeInfo struct {
	Generation    string    `json:"generation"`
	Format        string    `json:"format"`
	Compatibility string    `json:"compatibilityKey"`
	DeviceName    string    `json:"deviceName,omitempty"`
	SavedAt       time.Time `json:"savedAt"`
}

type resumeBlob struct {
	ResumeInfo
	Offset    int64 `json:"offset"`
	Size      int64 `json:"size"`
	ImageSize int64 `json:"imageSize,omitempty"`
	Width     int   `json:"width,omitempty"`
	Height    int   `json:"height,omitempty"`
}

type resumeRecord struct {
	Item       string      `json:"item"`
	LaunchedAt *time.Time  `json:"launchedAt,omitempty"`
	Library    string      `json:"library"`
	Active     *resumeBlob `json:"active,omitempty"`
	Staged     *resumeBlob `json:"staged,omitempty"`
	Retired    string      `json:"retired,omitempty"`
}

// ResumeStore keeps the commit record outside the media pool. The per-library
// pool accounts for state and image bytes and retains them across eviction.
type ResumeStore struct {
	root     string
	files    *blobcache.Cache
	locks    [64]sync.Mutex
	revision atomic.Uint64
}

func NewResumeStore(root string, files *blobcache.Cache) *ResumeStore {
	if files == nil {
		return nil
	}
	return &ResumeStore{root: root, files: files}
}

type resumeScope struct {
	store *ResumeStore
	dir   string
	key   string
	lock  *sync.Mutex
}

func (s *ResumeStore) scope(viewer int64, item string) resumeScope {
	digest := sha256.Sum256([]byte(item))
	viewerKey := strconv.FormatInt(viewer, 10)
	key := fmt.Sprintf("%x", digest)
	return resumeScope{s, filepath.Join(s.root, viewerKey, key), "resume:" + viewerKey + ":" + key + ":", &s.locks[digest[0]%64]}
}

func readResumeRecord(dir string) (resumeRecord, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "record.json"))
	if err != nil {
		return resumeRecord{}, err
	}
	var record resumeRecord
	err = json.Unmarshal(raw, &record)
	return record, err
}

func (s resumeScope) save(record resumeRecord) error {
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return err
	}
	body, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(s.dir, "record.json"), body, 0600)
}

func (s resumeScope) library(record resumeRecord) *blobcache.Namespace {
	return s.store.files.Namespace(record.Library, blobcache.Quota{})
}

func (s resumeScope) open(record resumeRecord, generation string) (blobcache.ByteSource, error) {
	ns := s.library(record)
	ref, ok := ns.LookupKey(s.key + generation)
	if !ok {
		return nil, blobcache.ErrNotFound
	}
	return ns.Open(ref)
}

func (s resumeScope) remove(ctx context.Context, record resumeRecord, generation string) error {
	if generation == "" {
		return nil
	}
	ns := s.library(record)
	ref, ok := ns.LookupKey(s.key + generation)
	if !ok {
		return nil
	}
	return ns.RemoveRetained(ctx, ref)
}

func resumeETag(generation string) string { return `"` + generation + `"` }

func (s *Service) serveResume(w http.ResponseWriter, r *http.Request, grant ticket, access Access, resource string) {
	spec := grant.plan.Resume
	if s.Resume == nil || spec == nil || access.LibraryKey == "" {
		http.NotFound(w, r)
		return
	}
	scope := s.Resume.scope(grant.viewer, grant.item)
	switch {
	case r.Method == http.MethodGet && resource == resumePath:
		scope.info(w, r, access.LibraryKey)
	case r.Method == http.MethodGet && resource == "resume/state":
		scope.state(w, r, access.LibraryKey, *spec)
	case r.Method == http.MethodPut && strings.HasPrefix(resource, "resume/staging/"):
		scope.stage(w, r, grant.item, access.LibraryKey, *spec, strings.TrimPrefix(resource, "resume/staging/"))
	case r.Method == http.MethodPost && resource == "resume/commit":
		scope.commit(w, r, access.LibraryKey, *spec, s.now())
	default:
		http.NotFound(w, r)
	}
}

func (s resumeScope) info(w http.ResponseWriter, r *http.Request, library string) {
	record, err := readResumeRecord(s.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if record.Active == nil || record.Library != library {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", resumeETag(record.Active.Generation))
	_ = json.NewEncoder(w).Encode(record.Active.ResumeInfo)
}

func (s resumeScope) state(w http.ResponseWriter, r *http.Request, library string, spec ResumeSpec) {
	s.lock.Lock()
	record, err := readResumeRecord(s.dir)
	if record.Active == nil || record.Library != library || err != nil {
		s.lock.Unlock()
		http.NotFound(w, r)
		return
	}
	active := record.Active
	if r.Header.Get("If-Match") != resumeETag(active.Generation) {
		s.lock.Unlock()
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	if active.Format != spec.Format || active.Compatibility != spec.Compatibility || active.Size > spec.MaxStateBytes {
		s.lock.Unlock()
		w.WriteHeader(http.StatusConflict)
		return
	}
	source, err := s.open(record, active.Generation)
	if err != nil {
		s.lock.Unlock()
		http.NotFound(w, r)
		return
	}
	s.lock.Unlock()
	defer source.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(active.Size, 10))
	_, _ = io.Copy(w, io.NewSectionReader(source, active.Offset, active.Size))
}

func (s resumeScope) stage(w http.ResponseWriter, r *http.Request, item, library string, spec ResumeSpec, generation string) {
	if !resumeGeneration.MatchString(generation) {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, spec.MaxStateBytes+maxResumeThumbnail+(8<<10))
	if err := r.ParseMultipartForm(256 << 10); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		} else {
			w.WriteHeader(http.StatusBadRequest)
		}
		return
	}
	defer r.MultipartForm.RemoveAll()
	metadata := r.MultipartForm.Value["metadata"]
	if len(metadata) != 1 || len(metadata[0]) > 1500 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	staged := resumeBlob{}
	if json.Unmarshal([]byte(metadata[0]), &staged.ResumeInfo) != nil || !plainResumeText(staged.DeviceName) || len([]rune(staged.DeviceName)) > 80 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if staged.Format != spec.Format || staged.Compatibility != spec.Compatibility {
		w.WriteHeader(http.StatusConflict)
		return
	}
	staged.Generation = generation
	staged.SavedAt = time.Time{}
	if len(r.MultipartForm.File["state"]) != 1 || len(r.MultipartForm.File["thumbnail"]) > 1 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	state, stateHeader, err := r.FormFile("state")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	defer state.Close()
	staged.Size = stateHeader.Size
	if staged.Size <= 0 || staged.Size > spec.MaxStateBytes {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	parts := []io.Reader{strings.NewReader(s.key + generation), state}
	staged.Offset = int64(len(s.key) + len(generation))
	if imageParts := r.MultipartForm.File["thumbnail"]; len(imageParts) == 1 {
		header := imageParts[0]
		if header.Size <= 0 || header.Size > maxResumeThumbnail {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		image, imageErr := header.Open()
		if imageErr != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer image.Close()
		config, imageErr := jpeg.DecodeConfig(image)
		if imageErr != nil || config.Width < 1 || config.Height < 1 || config.Width > 640 || config.Height > 360 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		staged.ImageSize, staged.Width, staged.Height = header.Size, config.Width, config.Height
		if _, imageErr = image.Seek(0, io.SeekStart); imageErr != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		parts = append(parts, image)
	}
	status := s.storeStage(r.Context(), item, library, &staged, io.MultiReader(parts...))
	w.WriteHeader(status)
}

func (s resumeScope) storeStage(ctx context.Context, item, library string, staged *resumeBlob, body io.Reader) int {
	s.lock.Lock()
	defer s.lock.Unlock()
	record, err := readResumeRecord(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		record = resumeRecord{Item: item, Library: library}
	} else if err != nil {
		return http.StatusInternalServerError
	}
	if record.Library != library || record.Active != nil && record.Active.Generation == staged.Generation {
		return http.StatusConflict
	}
	if err := s.remove(ctx, record, record.Retired); err != nil {
		return http.StatusConflict
	}
	record.Retired = ""
	if record.Staged != nil {
		if record.Staged.Generation == staged.Generation {
			if source, err := s.open(record, staged.Generation); err == nil {
				source.Close()
				return http.StatusNoContent
			}
		}
		if err := s.remove(ctx, record, record.Staged.Generation); err != nil {
			return http.StatusConflict
		}
	}
	active := record.Active
	if staged.ImageSize == 0 && active != nil && active.ImageSize > 0 &&
		active.Format == staged.Format && active.Compatibility == staged.Compatibility {
		source, err := s.open(record, active.Generation)
		if err != nil {
			return http.StatusConflict
		}
		defer source.Close()
		// Copy the previous image into the staged bundle. The ordinary CAS
		// publishes its bytes with the new state or leaves both untouched.
		body = io.MultiReader(body, io.NewSectionReader(source, active.Offset+active.Size, active.ImageSize))
		staged.ImageSize, staged.Width, staged.Height = active.ImageSize, active.Width, active.Height
	}
	record.Staged = staged
	// Record the staged key before admission so interrupted writes can be
	// found and removed on the next transaction without a storage scan.
	if err := s.save(record); err != nil {
		return http.StatusInternalServerError
	}
	ns := s.library(record)
	if _, err := ns.PutRetained(ctx, s.key+staged.Generation, body, staged.Offset+staged.Size+staged.ImageSize); err != nil {
		return http.StatusInsufficientStorage
	}
	return http.StatusNoContent
}

func (s resumeScope) commit(w http.ResponseWriter, r *http.Request, library string, spec ResumeSpec, now time.Time) {
	var command struct {
		Generation string `json:"generation"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 128)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&command); err != nil || !resumeGeneration.MatchString(command.Generation) || decoder.Decode(new(any)) != io.EOF {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	record, err := readResumeRecord(s.dir)
	if err != nil || record.Library != library {
		http.NotFound(w, r)
		return
	}
	tag := resumeETag(command.Generation)
	if record.Active != nil && record.Active.Generation == command.Generation {
		w.Header().Set("ETag", tag)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if record.Active == nil && (r.Header.Get("If-None-Match") != "*" || r.Header.Get("If-Match") != "") ||
		record.Active != nil && (r.Header.Get("If-Match") != resumeETag(record.Active.Generation) || r.Header.Get("If-None-Match") != "") {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	if record.Staged == nil || record.Staged.Generation != command.Generation {
		http.NotFound(w, r)
		return
	}
	if record.Staged.Format != spec.Format || record.Staged.Compatibility != spec.Compatibility {
		w.WriteHeader(http.StatusConflict)
		return
	}
	source, err := s.open(record, command.Generation)
	if err != nil {
		w.WriteHeader(http.StatusConflict)
		return
	}
	source.Close()
	if record.Active != nil {
		record.Retired = record.Active.Generation
	}
	record.Active, record.Staged = record.Staged, nil
	record.Active.SavedAt = now.UTC()
	if err := s.save(record); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	s.store.revision.Add(1)
	w.Header().Set("ETag", tag)
	w.WriteHeader(http.StatusNoContent)
}

// Metadata is for a viewer whose current access to the item has been checked.
func (s *ResumeStore) Metadata(viewer int64, item, library string) (info ResumeInfo, width, height int, ok bool) {
	if s == nil {
		return info, 0, 0, false
	}
	record, err := readResumeRecord(s.scope(viewer, item).dir)
	if err != nil || record.Library != library || record.Active == nil {
		return info, 0, 0, false
	}
	return record.Active.ResumeInfo, record.Active.Width, record.Active.Height, true
}

func (s *ResumeStore) Thumbnail(viewer int64, item, library, generation string) ([]byte, error) {
	if s == nil {
		return nil, os.ErrNotExist
	}
	scope := s.scope(viewer, item)
	scope.lock.Lock()
	defer scope.lock.Unlock()
	record, err := readResumeRecord(scope.dir)
	if err != nil || record.Library != library || record.Active == nil || record.Active.Generation != generation || record.Active.ImageSize <= 0 {
		return nil, os.ErrNotExist
	}
	source, err := scope.open(record, generation)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	active := record.Active
	return io.ReadAll(io.NewSectionReader(source, active.Offset+active.Size, active.ImageSize))
}

// Revision invalidates cached projections after a committed checkpoint.
func (s *ResumeStore) Revision() uint64 {
	if s == nil {
		return 0
	}
	return s.revision.Load()
}

// RecordLaunch records a player document load without changing any save state.
func (s *ResumeStore) RecordLaunch(viewer int64, item, library string, now time.Time) error {
	if s == nil {
		return nil
	}
	scope := s.scope(viewer, item)
	scope.lock.Lock()
	defer scope.lock.Unlock()
	record, err := readResumeRecord(scope.dir)
	if errors.Is(err, os.ErrNotExist) {
		record = resumeRecord{Item: item, Library: library}
	} else if err != nil {
		return err
	}
	if record.Library != library || record.LaunchedAt != nil && !now.After(*record.LaunchedAt) {
		return nil
	}
	record.LaunchedAt = &now
	if err := scope.save(record); err != nil {
		return err
	}
	s.revision.Add(1)
	return nil
}

// Activity lists each launched or checkpointed item with its latest activity.
// Callers still enforce the viewer's current library and title policy.
func (s *ResumeStore) Activity(ctx context.Context, viewer int64, pluginID string) (map[core.ItemRef]time.Time, error) {
	items := make(map[core.ItemRef]time.Time)
	if s == nil {
		return items, nil
	}
	home := filepath.Join(s.root, strconv.FormatInt(viewer, 10))
	dirs, err := os.ReadDir(home)
	if errors.Is(err, os.ErrNotExist) {
		return items, nil
	}
	if err != nil {
		return nil, err
	}
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !dir.IsDir() {
			continue
		}
		record, err := readResumeRecord(filepath.Join(home, dir.Name()))
		if err != nil {
			continue
		}
		ref, err := core.ParseItemRef(record.Item)
		if err != nil || pluginID != "" && ref.Plugin() != pluginID {
			continue
		}
		var at time.Time
		if record.LaunchedAt != nil {
			at = *record.LaunchedAt
		}
		if record.Active != nil && record.Active.SavedAt.After(at) {
			at = record.Active.SavedAt
		}
		if !at.IsZero() {
			items[ref] = at
		}
	}
	return items, nil
}
