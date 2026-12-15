package clientlaunch

import (
	"bytes"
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
const maxResumeCleanup = 4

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

func (s ResumeSpec) acceptsSize(size int64) bool {
	return size > 0 && size <= s.MaxStateBytes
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
	Location  resumeLocation `json:"location"`
	Offset    int64          `json:"offset"`
	Size      int64          `json:"size"`
	ImageSize int64          `json:"imageSize,omitempty"`
	Width     int            `json:"width,omitempty"`
	Height    int            `json:"height,omitempty"`
}

func (b *resumeBlob) compatibleWith(spec ResumeSpec) bool {
	return b.Format == spec.Format && b.Compatibility == spec.Compatibility && spec.acceptsSize(b.Size)
}

type resumeLocation struct {
	Library string `json:"library"`
	Key     string `json:"key"`
}

type resumeRecord struct {
	Item       string           `json:"item"`
	LaunchedAt *time.Time       `json:"launchedAt,omitempty"`
	Library    string           `json:"library"`
	Active     *resumeBlob      `json:"active,omitempty"`
	Staged     *resumeBlob      `json:"staged,omitempty"`
	Pending    *resumeLocation  `json:"pending,omitempty"`
	Cleanup    []resumeLocation `json:"cleanup,omitempty"`
	Tag        string           `json:"tag,omitempty"`
	BaseTag    string           `json:"baseTag,omitempty"`
	Retired    string           `json:"retired,omitempty"`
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

// loadResumeRecord returns found=false and no error for an absent record.
func loadResumeRecord(dir string) (record resumeRecord, found bool, err error) {
	raw, err := os.ReadFile(filepath.Join(dir, "record.json"))
	if errors.Is(err, os.ErrNotExist) {
		return resumeRecord{}, false, nil
	}
	if err != nil {
		return resumeRecord{}, false, err
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		return resumeRecord{}, false, err
	}
	// Earlier versions used the record's library and the upload generation
	// as the physical location. Materialize those before a library move.
	for _, blob := range []*resumeBlob{record.Active, record.Staged} {
		if blob != nil && blob.Location.Key == "" {
			blob.Location = resumeLocation{record.Library, blob.Generation}
		}
	}
	if record.Retired != "" {
		record.Cleanup = append(record.Cleanup, resumeLocation{record.Library, record.Retired})
		record.Retired = ""
	}
	return record, true, nil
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

func (s resumeScope) open(ctx context.Context, location resumeLocation) (blobcache.ByteSource, error) {
	ns, err := s.store.files.RetainedNamespace(location.Library)
	if err != nil {
		return nil, err
	}
	return ns.OpenRetainedByKey(ctx, s.key+location.Key)
}

func (s resumeScope) remove(ctx context.Context, location resumeLocation) error {
	ns, err := s.store.files.RetainedNamespace(location.Library)
	if err != nil {
		return err
	}
	return ns.RemoveRetainedByKey(ctx, s.key+location.Key)
}

func resumeETag(generation string) string { return `"` + generation + `"` }

func (r resumeRecord) activeTag() string {
	if r.Active == nil {
		return ""
	}
	if r.Tag == "" {
		return resumeETag(r.Active.Generation)
	}
	return r.Tag
}

func checkpointPrecondition(r *http.Request, tag string) bool {
	match, exclude := strings.Join(r.Header.Values("If-Match"), ","), strings.Join(r.Header.Values("If-None-Match"), ",")
	if tag == "" {
		return match == "" && exclude == "*" && slotPrecondition(r, tag, false) == 0
	}
	return match == tag && exclude == "" && slotPrecondition(r, tag, true) == 0
}

func checkpointOpenStatus(err error) int {
	if errors.Is(err, blobcache.ErrNotFound) {
		return http.StatusNotFound
	}
	return http.StatusServiceUnavailable
}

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
	record, found, err := loadResumeRecord(s.dir)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if !found || record.Active == nil || record.Library != library {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", record.activeTag())
	_ = json.NewEncoder(w).Encode(record.Active.ResumeInfo)
}

func (s resumeScope) state(w http.ResponseWriter, r *http.Request, library string, spec ResumeSpec) {
	s.lock.Lock()
	record, found, err := loadResumeRecord(s.dir)
	if err != nil {
		s.lock.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if !found || record.Active == nil || record.Library != library {
		s.lock.Unlock()
		http.NotFound(w, r)
		return
	}
	active := record.Active
	if match := strings.Join(r.Header.Values("If-Match"), ","); match != record.activeTag() || !slotTagMatches(match, record.activeTag(), true, false) {
		s.lock.Unlock()
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	if !active.compatibleWith(spec) {
		s.lock.Unlock()
		w.WriteHeader(http.StatusConflict)
		return
	}
	source, err := s.open(r.Context(), active.Location)
	if err != nil {
		s.lock.Unlock()
		w.WriteHeader(checkpointOpenStatus(err))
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
	if !spec.acceptsSize(staged.Size) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	parts := []io.Reader{state}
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
	record, found, err := loadResumeRecord(s.dir)
	if err != nil {
		return http.StatusInternalServerError
	}
	if !found {
		record = resumeRecord{Item: item, Library: library}
	}
	if record.Active != nil && record.Active.Generation == staged.Generation {
		return http.StatusConflict
	}
	active := record.Active
	if staged.ImageSize == 0 && active != nil && active.ImageSize > 0 &&
		active.Format == staged.Format && active.Compatibility == staged.Compatibility {
		source, err := s.open(ctx, active.Location)
		if err != nil {
			return checkpointOpenStatus(err)
		}
		defer source.Close()
		body = io.MultiReader(body, io.NewSectionReader(source, active.Offset+active.Size, active.ImageSize))
		staged.ImageSize, staged.Width, staged.Height = active.ImageSize, active.Width, active.Height
	}
	if previous := record.Staged; previous != nil && previous.Generation == staged.Generation {
		source, err := s.open(ctx, previous.Location)
		if err == nil {
			defer source.Close()
			status := compareStage(previous, staged, source, body)
			if status == http.StatusNoContent && record.Library != library {
				record.Library = library
				if err := s.save(record); err != nil {
					return http.StatusInternalServerError
				}
				s.store.revision.Add(1)
			}
			return status
		}
		if !errors.Is(err, blobcache.ErrNotFound) {
			return http.StatusServiceUnavailable
		}
	}

	// Retry only the keys recorded for this title. Bound the number of
	// retained files even when a cleanup is repeatedly unavailable.
	if record.Pending != nil {
		if err := s.remove(ctx, *record.Pending); err != nil {
			return http.StatusServiceUnavailable
		}
	}
	remaining := record.Cleanup[:0]
	for _, location := range record.Cleanup {
		if err := s.remove(ctx, location); err != nil {
			remaining = append(remaining, location)
		}
	}
	record.Cleanup = remaining
	if len(record.Cleanup) > maxResumeCleanup-2 {
		return http.StatusServiceUnavailable
	}
	ns, err := s.store.files.RetainedNamespace(library)
	if err != nil {
		return http.StatusServiceUnavailable
	}
	staged.Location = resumeLocation{library, fmt.Sprintf("%x", randomBytes())}
	prefix := s.key + staged.Location.Key
	staged.Offset = int64(len(prefix))
	moved := record.Library != library
	record.Library = library
	record.Pending = &staged.Location
	// Journal admission first. The current stage stays committable through
	// a failed write or a restart before the publication of the new stage.
	if err := s.save(record); err != nil {
		return http.StatusInternalServerError
	}
	if moved {
		s.store.revision.Add(1)
	}
	size := staged.Offset + staged.Size + staged.ImageSize
	if _, err := ns.PutRetained(ctx, prefix, io.MultiReader(strings.NewReader(prefix), body), size); err != nil {
		return http.StatusInsufficientStorage
	}
	if record.Staged != nil {
		record.Cleanup = append(record.Cleanup, record.Staged.Location)
	}
	record.Staged, record.Pending = staged, nil
	if err := s.save(record); err != nil {
		return http.StatusInternalServerError
	}
	return http.StatusNoContent
}

func compareStage(previous, incoming *resumeBlob, source blobcache.ByteSource, body io.Reader) int {
	if previous.Format != incoming.Format || previous.Compatibility != incoming.Compatibility ||
		previous.DeviceName != incoming.DeviceName || previous.Size != incoming.Size ||
		previous.ImageSize != incoming.ImageSize || previous.Width != incoming.Width || previous.Height != incoming.Height {
		return http.StatusConflict
	}
	size := previous.Size + previous.ImageSize
	want, got := sha256.New(), sha256.New()
	if _, err := io.CopyN(want, io.NewSectionReader(source, previous.Offset, size), size); err != nil {
		return http.StatusServiceUnavailable
	}
	if n, err := io.Copy(got, body); err != nil || n != size {
		return http.StatusServiceUnavailable
	}
	if !bytes.Equal(want.Sum(nil), got.Sum(nil)) {
		return http.StatusConflict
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
	record, found, err := loadResumeRecord(s.dir)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if !found || record.Library != library {
		http.NotFound(w, r)
		return
	}
	tag := record.activeTag()
	if record.Active != nil && record.Active.Generation == command.Generation {
		if record.Tag != "" && !checkpointPrecondition(r, record.BaseTag) && !checkpointPrecondition(r, tag) {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		if !record.Active.compatibleWith(spec) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		source, err := s.open(r.Context(), record.Active.Location)
		if err != nil {
			w.WriteHeader(checkpointOpenStatus(err))
			return
		}
		source.Close()
		w.Header().Set("ETag", tag)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !checkpointPrecondition(r, tag) {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	if record.Staged == nil || record.Staged.Generation != command.Generation {
		http.NotFound(w, r)
		return
	}
	if !record.Staged.compatibleWith(spec) {
		w.WriteHeader(http.StatusConflict)
		return
	}
	source, err := s.open(r.Context(), record.Staged.Location)
	if err != nil {
		w.WriteHeader(checkpointOpenStatus(err))
		return
	}
	source.Close()
	if record.Active != nil {
		record.Cleanup = append(record.Cleanup, record.Active.Location)
	}
	record.Active, record.Staged = record.Staged, nil
	record.BaseTag, record.Tag = tag, fmt.Sprintf(`"%x"`, randomBytes())
	record.Active.SavedAt = now.UTC()
	if err := s.save(record); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	s.store.revision.Add(1)
	w.Header().Set("ETag", record.Tag)
	w.WriteHeader(http.StatusNoContent)
}

// Metadata is for a viewer whose current access to the item has been checked.
func (s *ResumeStore) Metadata(viewer int64, item, library string) (info ResumeInfo, width, height int, ok bool) {
	if s == nil {
		return info, 0, 0, false
	}
	record, found, err := loadResumeRecord(s.scope(viewer, item).dir)
	if err != nil || !found || record.Library != library || record.Active == nil {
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
	record, found, err := loadResumeRecord(scope.dir)
	if err != nil {
		return nil, err
	}
	if !found || record.Library != library || record.Active == nil || record.Active.Generation != generation || record.Active.ImageSize <= 0 {
		return nil, os.ErrNotExist
	}
	source, err := scope.open(context.Background(), record.Active.Location)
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
	record, found, err := loadResumeRecord(scope.dir)
	if err != nil {
		return err
	}
	if !found {
		record = resumeRecord{Item: item, Library: library}
	}
	if record.LaunchedAt == nil || now.After(*record.LaunchedAt) {
		record.LaunchedAt = &now
	} else if record.Library == library {
		return nil
	}
	record.Library = library
	if err := scope.save(record); err != nil {
		return err
	}
	s.revision.Add(1)
	return nil
}

// PartialResumeActivityError reports unreadable records alongside healthy rows.
type PartialResumeActivityError struct {
	count int
	first error
}

func (e *PartialResumeActivityError) Error() string {
	return fmt.Sprintf("could not read %d resume activity records: %v", e.count, e.first)
}

func (e *PartialResumeActivityError) Unwrap() error { return e.first }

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
	var partial PartialResumeActivityError
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !dir.IsDir() {
			continue
		}
		record, found, err := loadResumeRecord(filepath.Join(home, dir.Name()))
		if !found && err == nil {
			continue
		}
		var ref core.ItemRef
		if err == nil {
			ref, err = core.ParseItemRef(record.Item)
		}
		if err != nil {
			partial.count++
			if partial.first == nil {
				partial.first = fmt.Errorf("record %s: %w", dir.Name(), err)
			}
			continue
		}
		if pluginID != "" && ref.Plugin() != pluginID {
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
	if partial.count != 0 {
		return items, &partial
	}
	return items, nil
}
