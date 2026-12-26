package localmedia

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// HandlerDeps wires the owner API. Identifier and Scanner are wave 2's to
// supply; both may be nil (preview/rescan then explain themselves).
// ServiceFunc allows late-bound lookup when Service is nil.
type HandlerDeps struct {
	Service        *Service
	ServiceFunc    func() *Service
	FolderLibrary  func(context.Context, core.LibraryID) error
	FolderManagers func(context.Context, []Root) map[int64]string
	Identifier     Identifier
	Scanner        Scanner
}

// Handler is the owner console API for Local folders. The app mounts it as
// an admin extension, behind the owner API's LAN, token and CSRF checks.
// It returns an *http.ServeMux directly so route identities are preserved.
//
// Routes (relative to the extension mount):
//
//	POST /roots                {libraryId, path}           add a root
//	GET  /roots?libraryId=                                 list roots
//	POST /roots/{id}/edit      {path}                      change the folder
//	POST /roots/{id}/remove?confirm=1                      remove Ether's rows only
//	POST /roots/{id}/rescan                                ask the scanner to run the root
//	POST /preview              {path}                      what's in this folder?
//	GET  /health?libraryId=                                per-root health
//	GET  /needs-look?libraryId=&limit=                     the queue
//	POST /needs-look/{fileId}  {kind, candidate, season, episodes, edition}
//	POST /files/{fileId}/unmatch                           undo a match
//	GET  /personal?libraryId=&limit=&offset=               personal items
//	GET  /folders?path=                                    server folder browser
func Handler(deps HandlerDeps) *http.ServeMux {
	h := &handler{deps: deps}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /roots", h.createRoot)
	mux.HandleFunc("GET /roots", h.listRoots)
	mux.HandleFunc("POST /roots/{id}/edit", h.editRoot)
	mux.HandleFunc("POST /roots/{id}/link-mount", h.setLinkMount)
	mux.HandleFunc("POST /roots/{id}/remove", h.removeRoot)
	mux.HandleFunc("POST /roots/{id}/rescan", h.rescanRoot)
	mux.HandleFunc("POST /preview", h.preview)
	mux.HandleFunc("GET /health", h.health)
	mux.HandleFunc("GET /needs-look", h.needsLook)
	mux.HandleFunc("POST /needs-look/{fileId}", h.resolveNeedsLook)
	mux.HandleFunc("POST /files/{fileId}/unmatch", h.unmatch)
	mux.HandleFunc("GET /personal", h.personal)
	mux.HandleFunc("GET /folders", h.folders)
	return mux
}

type handler struct{ deps HandlerDeps }

func (h *handler) service(w http.ResponseWriter) *Service {
	svc := h.deps.Service
	if svc == nil && h.deps.ServiceFunc != nil {
		svc = h.deps.ServiceFunc()
	}
	if svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Local folders are not available"})
		return nil
	}
	return svc
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	msg := "Something went wrong"
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, core.ErrNotFound):
		status, msg = http.StatusNotFound, "Not found"
	case errors.Is(err, core.ErrNotAvailable):
		status, msg = http.StatusServiceUnavailable, "Local folders are not available"
	case errors.Is(err, errEpisodeMapping):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": errEpisodeMapping.Error(), "code": "invalid_episode_mapping"})
		return
	case errors.Is(err, ErrUnsafeLinkMount):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": ErrUnsafeLinkMount.Error(), "code": "unsafe_link_folder"})
		return
	case errors.Is(err, ErrInvalid):
		status, msg = http.StatusBadRequest, err.Error()
	case errors.Is(err, ErrConfirmNeeded):
		status, msg = http.StatusBadRequest, "Removing a folder needs confirmation"
	case errors.Is(err, ErrRootOffline):
		status, msg = http.StatusConflict, "That folder is offline"
	}
	writeJSON(w, status, map[string]string{"error": msg})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid request body"})
		return false
	}
	return true
}

func pathID(r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	return id, err == nil && id > 0
}

func queryLibrary(r *http.Request) core.LibraryID {
	id, _ := strconv.ParseInt(r.URL.Query().Get("libraryId"), 10, 64)
	return core.LibraryID(id)
}

func queryInt(r *http.Request, name string) int {
	n, _ := strconv.Atoi(r.URL.Query().Get(name))
	return n
}

func (h *handler) createRoot(w http.ResponseWriter, r *http.Request) {
	svc := h.service(w)
	if svc == nil {
		return
	}
	var body struct {
		LibraryID core.LibraryID `json:"libraryId"`
		Path      string         `json:"path"`
	}
	if !decode(w, r, &body) {
		return
	}
	root, err := svc.createRoot(r.Context(), body.LibraryID, body.Path, h.deps.FolderLibrary)
	if err != nil {
		writeErr(w, err)
		return
	}
	// A root scans as soon as it is added, outside the request.
	h.registerAndKick(r, root)
	writeJSON(w, http.StatusOK, map[string]any{"root": root})
}

// scanKicker is the background-scan entry point a wired Scanner may
// offer; without it the handler falls back to a detached ScanRoot.
type scanKicker interface{ Kick(rootID string) }

func (h *handler) kickScan(r *http.Request, id int64) {
	if h.deps.Scanner == nil {
		return
	}
	rootID := strconv.FormatInt(id, 10)
	if k, ok := h.deps.Scanner.(scanKicker); ok {
		k.Kick(rootID)
		return
	}
	go func() { _, _ = h.deps.Scanner.ScanRoot(context.WithoutCancel(r.Context()), rootID) }()
}

func (h *handler) registerAndKick(r *http.Request, root Root) {
	if h.deps.Scanner == nil {
		return
	}
	h.deps.Scanner.AddRoot(RootRef{ID: strconv.FormatInt(root.ID, 10), Path: root.Path})
	h.kickScan(r, root.ID)
}

func (h *handler) listRoots(w http.ResponseWriter, r *http.Request) {
	svc := h.service(w)
	if svc == nil {
		return
	}
	roots, err := svc.ListRoots(r.Context(), queryLibrary(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	type rootStatus struct {
		Root
		Progress      *ScanProgress `json:"progress"`
		FolderManager string        `json:"folderManager,omitempty"`
	}
	statuses := make([]rootStatus, 0, len(roots))
	var managers map[int64]string
	if h.deps.FolderManagers != nil {
		managers = h.deps.FolderManagers(r.Context(), roots)
	}
	scanner, _ := h.deps.Scanner.(interface {
		ScanProgress(int64) *ScanProgress
	})
	for _, root := range roots {
		status := rootStatus{Root: root, FolderManager: managers[root.ID]}
		if scanner != nil {
			status.Progress = scanner.ScanProgress(root.ID)
		}
		statuses = append(statuses, status)
	}
	writeJSON(w, http.StatusOK, map[string]any{"roots": statuses})
}

func (h *handler) editRoot(w http.ResponseWriter, r *http.Request) {
	svc := h.service(w)
	if svc == nil {
		return
	}
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, ErrNotFound)
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if !decode(w, r, &body) {
		return
	}
	if err := svc.UpdateRootPath(r.Context(), id, body.Path); err != nil {
		writeErr(w, err)
		return
	}
	root, err := svc.GetRoot(r.Context(), id)
	if err != nil {
		writeErr(w, err)
		return
	}
	// A moved root scans its new folder straight away.
	h.registerAndKick(r, root)
	writeJSON(w, http.StatusOK, map[string]any{"root": root})
}

func (h *handler) setLinkMount(w http.ResponseWriter, r *http.Request) {
	svc := h.service(w)
	if svc == nil {
		return
	}
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, ErrNotFound)
		return
	}
	var body struct {
		Path *string `json:"path"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.Path == nil {
		writeErr(w, ErrInvalid)
		return
	}
	if err := svc.SetLinkMount(r.Context(), id, *body.Path); err != nil {
		writeErr(w, err)
		return
	}
	h.kickScan(r, id)
	writeJSON(w, http.StatusOK, map[string]bool{"saved": true})
}

func (h *handler) removeRoot(w http.ResponseWriter, r *http.Request) {
	svc := h.service(w)
	if svc == nil {
		return
	}
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, ErrNotFound)
		return
	}
	confirm := r.URL.Query().Get("confirm") == "1"
	if err := svc.RemoveRoot(r.Context(), id, confirm); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"removed": true})
}

func (h *handler) rescanRoot(w http.ResponseWriter, r *http.Request) {
	svc := h.service(w)
	if svc == nil {
		return
	}
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, ErrNotFound)
		return
	}
	if h.deps.Scanner == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Scanning is not available yet"})
		return
	}
	if _, err := svc.GetRoot(r.Context(), id); err != nil {
		writeErr(w, err)
		return
	}
	// The scan runs in the background; the health list shows progress.
	h.kickScan(r, id)
	writeJSON(w, http.StatusOK, map[string]any{"scanning": true})
}

func (h *handler) preview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if !decode(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.Path) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Pick a folder first"})
		return
	}
	clean, err := validateFolderPath(body.Path)
	if err != nil {
		writeErr(w, err)
		return
	}
	if h.deps.Identifier == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Matching is not available yet"})
		return
	}
	counts, err := Preview(r.Context(), h.deps.Identifier, clean, PreviewSampleCap)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"preview": counts})
}

func (h *handler) health(w http.ResponseWriter, r *http.Request) {
	svc := h.service(w)
	if svc == nil {
		return
	}
	rows, err := svc.Health(r.Context(), queryLibrary(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"health": rows})
}

func (h *handler) needsLook(w http.ResponseWriter, r *http.Request) {
	svc := h.service(w)
	if svc == nil {
		return
	}
	items, err := svc.needsLook(r.Context(), queryLibrary(r), int64(queryInt(r, "rootId")), queryInt(r, "limit"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if items == nil {
		items = []NeedsLookItem{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *handler) resolveNeedsLook(w http.ResponseWriter, r *http.Request) {
	svc := h.service(w)
	if svc == nil {
		return
	}
	id, ok := pathID(r, "fileId")
	if !ok {
		writeErr(w, ErrNotFound)
		return
	}
	var body struct {
		Kind      string     `json:"kind"`
		Candidate *Candidate `json:"candidate"`
		Season    *int       `json:"season"`
		Episodes  []int      `json:"episodes"`
		Edition   string     `json:"edition"`
	}
	if !decode(w, r, &body) {
		return
	}
	season := -1
	if body.Season != nil {
		season = *body.Season
	} else if body.Kind == "extra" {
		season = 0
	}
	err := svc.ResolveNeedsLook(r.Context(), id, ManualMatch{
		Candidate: body.Candidate, Kind: body.Kind, Season: season,
		Episodes: body.Episodes, Edition: body.Edition,
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"resolved": true})
}

func (h *handler) unmatch(w http.ResponseWriter, r *http.Request) {
	svc := h.service(w)
	if svc == nil {
		return
	}
	id, ok := pathID(r, "fileId")
	if !ok {
		writeErr(w, ErrNotFound)
		return
	}
	if err := svc.Unmatch(r.Context(), id); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"unmatched": true})
}

func (h *handler) personal(w http.ResponseWriter, r *http.Request) {
	svc := h.service(w)
	if svc == nil {
		return
	}
	items, err := svc.ListPersonal(r.Context(), queryLibrary(r), queryInt(r, "limit"), queryInt(r, "offset"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if items == nil {
		items = []PersonalItem{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

type folderEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

const (
	folderBrowserMaxEntries = 500
	folderBrowserReadChunk  = 512
)

// folders is the server folder browser: directories only, one level. It
// sits behind the owner API, so the owner browses their own server.
func (h *handler) folders(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("path")
	var p string
	if strings.TrimSpace(raw) == "" {
		home, err := os.UserHomeDir()
		if err == nil && home != "" {
			p = home
		} else {
			p = string(filepath.Separator)
		}
	} else {
		clean, err := validateFolderPath(raw)
		if err != nil {
			writeErr(w, err)
			return
		}
		p = clean
	}
	p = filepath.Clean(p)
	dir, err := os.Open(p) //nolint:gosec // owner-authenticated folder browser, validated absolute path
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Ether cannot read that folder"})
		return
	}
	defer func() { _ = dir.Close() }()
	info, err := dir.Stat()
	if err != nil || !info.IsDir() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Ether cannot read that folder"})
		return
	}
	folders := []folderEntry{}
	for len(folders) < folderBrowserMaxEntries {
		batch, readErr := dir.ReadDir(folderBrowserReadChunk)
		for _, e := range batch {
			if len(folders) >= folderBrowserMaxEntries {
				break
			}
			full := filepath.Join(p, e.Name())
			isDir := e.IsDir()
			if !isDir && e.Type()&os.ModeSymlink != 0 {
				if target, serr := os.Stat(full); serr == nil && target.IsDir() {
					isDir = true
				}
			}
			if isDir {
				folders = append(folders, folderEntry{Name: e.Name(), Path: full})
			}
		}
		if errors.Is(readErr, io.EOF) || len(batch) == 0 {
			break
		}
		if readErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Ether cannot read that folder"})
			return
		}
	}
	sort.Slice(folders, func(i, j int) bool { return folders[i].Name < folders[j].Name })
	parent := filepath.Dir(p)
	if parent == p {
		parent = ""
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": p, "parent": parent, "folders": folders})
}
