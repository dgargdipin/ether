package studio

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/kit"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
	"github.com/braedonsaunders/ether/internal/viewspec"
)

// ErrProjectNotFound is returned when a Studio project ID does not exist.
var ErrProjectNotFound = errors.New("studio: project not found")

var (
	errDraftIDInUse   = errors.New(extend.T("Another draft already uses this plugin ID.").Source)
	errDraftSettings  = errors.New(extend.T("These settings could not be saved.").Source)
	errAmbiguousDraft = errors.New(extend.T("More than one draft uses this plugin ID. Open the draft from the Studio list.").Source)
)

// Deps are the explicit dependencies for the Studio service.
type Deps struct {
	Manager *plugins.Manager
	Engine  *wasm.Engine
	// Publish sends a live SSE event (such as "studio.reload") to the console.
	Publish func(ctx context.Context, typ string, data any) error
	Logger  *slog.Logger
	Now     func() time.Time
	// Installed runs after Studio or its agent installs a plugin, so the
	// app can switch on what it adds (a Live TV source for channels).
	Installed func(ctx context.Context, rec plugins.Record)
}

// Project is one in-progress plugin project in Studio.
type Project struct {
	ID       string            `json:"id"`
	Template string            `json:"template"`
	Name     string            `json:"name"`
	PluginID string            `json:"pluginId"`
	Slot     string            `json:"slot,omitempty"`
	Files    map[string]string `json:"files"`
	// AddonOf is the installed add-on this draft was opened from; its code
	// reaches that add-on through ether.addon.get. The add-on link itself
	// stays sealed in the plugin record and never enters the draft.
	AddonOf string `json:"addonOf,omitempty"`
	// Installed is set once the draft has been installed, so removing the
	// plugin also clears its draft.
	Installed   bool              `json:"installed,omitempty"`
	Shadow      bool              `json:"shadow"`
	Settings    map[string]any    `json:"settings,omitempty"`
	Diagnostics []wasm.Diagnostic `json:"diagnostics"`
	DefaultPage string            `json:"defaultPage,omitempty"`
	DefaultPath string            `json:"defaultRoute,omitempty"`
	CreatedAt   time.Time         `json:"createdAt"`
	UpdatedAt   time.Time         `json:"updatedAt"`
	kv          map[string][]byte
	badges      map[string]map[string][]string
	calls       []plugins.CallRecord
	logs        []string
	journal     []plugins.JournalEntry
	collections map[string]json.RawMessage
	watchState  map[string]bool
	nextCallID  int64
	nextJournID int64
}

// ProjectSummary is one item in the Studio project list.
type ProjectSummary struct {
	ID        string    `json:"id"`
	Template  string    `json:"template"`
	Name      string    `json:"name"`
	PluginID  string    `json:"pluginId"`
	Slot      string    `json:"slot,omitempty"`
	Shadow    bool      `json:"shadow"`
	Errors    int       `json:"errors"`
	UpdatedAt time.Time `json:"updatedAt"`
	AddonOf   string    `json:"addonOf,omitempty"`
	Installed bool      `json:"installed,omitempty"`
}

// CompileResult holds the output and diagnostics from compiling a project.
type CompileResult struct {
	OK            bool              `json:"ok"`
	Diagnostics   []wasm.Diagnostic `json:"diagnostics"`
	JSSize        int               `json:"jsSize,omitempty"`
	SourcemapSize int               `json:"sourcemapSize,omitempty"`
	compiledJS    []byte
	sourcemap     []byte
}

// CheckItem is one conformance check outcome from the kit / Studio check runner.
type CheckItem struct {
	ID       string `json:"id"`
	Category string `json:"category"` // "manifest" | "copy" | "schema" | "compile" | "runtime" | "viewspec"
	Label    string `json:"label"`
	Status   string `json:"status"` // "pass" | "fail" | "warn"
	Message  string `json:"message,omitempty"`
	Fix      string `json:"fix,omitempty"`
}

// CheckReport is the complete result of checking a Studio project.
type CheckReport struct {
	OK          bool              `json:"ok"`
	Checks      []CheckItem       `json:"checks"`
	Diagnostics []wasm.Diagnostic `json:"diagnostics"`
}

// RunRequest asks Studio to invoke a route or hot-path function on a project's
// sandboxed dev instance.
type RunRequest struct {
	Method    string                  `json:"method,omitempty"`
	Path      string                  `json:"path,omitempty"`
	Query     map[string]string       `json:"query,omitempty"`
	Headers   map[string]string       `json:"headers,omitempty"`
	Body      json.RawMessage         `json:"body,omitempty"`
	Locale    string                  `json:"locale,omitempty"`
	HotPath   string                  `json:"hotPath,omitempty"` // "" | "rank" | "cond"
	Candidate *plugins.CandidateFacts `json:"candidate,omitempty"`
	Config    json.RawMessage         `json:"config,omitempty"`
	Operator  string                  `json:"operator,omitempty"`
	Value     json.RawMessage         `json:"value,omitempty"`
}

// RunResponse is the result of invoking a project's sandboxed dev instance.
type RunResponse struct {
	Status  int                    `json:"status"`
	Headers map[string]string      `json:"headers,omitempty"`
	Body    json.RawMessage        `json:"body,omitempty"`
	MS      int64                  `json:"ms"`
	Units   int64                  `json:"units"`
	Logs    []string               `json:"logs"`
	Call    plugins.CallRecord     `json:"call"`
	Hints   []ValidationHint       `json:"hints"`
	Journal []plugins.JournalEntry `json:"journal"`
}

// PreviewResponse is the result of previewing a project's UI page/slot or capability route.
type PreviewResponse struct {
	Kind   string           `json:"kind"` // "view" | "route"
	Route  string           `json:"route"`
	Page   string           `json:"page,omitempty"`
	Title  string           `json:"title,omitempty"`
	Spec   json.RawMessage  `json:"spec,omitempty"`
	Data   json.RawMessage  `json:"data,omitempty"`
	Body   json.RawMessage  `json:"body,omitempty"`
	Valid  bool             `json:"valid"`
	Errors []string         `json:"errors,omitempty"`
	Hints  []ValidationHint `json:"hints,omitempty"`
	MS     int64            `json:"ms"`
}

// Studio manages in-console plugin development projects and dev instances.
type Studio struct {
	db        *sql.DB
	mgr       *plugins.Manager
	eng       *wasm.Engine
	ownEngine bool
	publish   func(ctx context.Context, typ string, data any) error
	log       *slog.Logger
	now       func() time.Time
	installed func(ctx context.Context, rec plugins.Record)

	mu         sync.Mutex
	projects   map[string]*Project
	projectIDs map[string][]string // plugin ID to sorted project IDs
	seq        int
}

// New creates a new Studio service.
func New(deps Deps) *Studio {
	log := deps.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	now := deps.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	eng := deps.Engine
	ownEngine := false
	if eng == nil {
		eng = wasm.NewEngine(log)
		ownEngine = true
	}
	return &Studio{
		mgr:        deps.Manager,
		eng:        eng,
		ownEngine:  ownEngine,
		publish:    deps.Publish,
		installed:  deps.Installed,
		log:        log,
		now:        now,
		projects:   map[string]*Project{},
		projectIDs: map[string][]string{},
	}
}

// Close releases the WASM engine if Studio created its own.
func (s *Studio) Close() error {
	if s.ownEngine && s.eng != nil {
		return s.eng.Close()
	}
	return nil
}

var slugUnsafe = regexp.MustCompile(`[^a-z0-9]+`)

// freshPluginID derives "community.<name>" from the draft's name, numbered
// when a draft or installed plugin already uses it.
func (s *Studio) freshPluginID(ctx context.Context, name string, tpl Template) string {
	slug := strings.Trim(slugUnsafe.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-"), "-")
	if len(slug) > 48 {
		slug = strings.Trim(slug[:48], "-")
	}
	if slug == "" || slug[0] < 'a' || slug[0] > 'z' {
		slug = strings.TrimPrefix(tpl.DefaultPluginID, "community.")
		slug = strings.ReplaceAll(slug, ".", "-")
	}
	base := "community." + slug
	taken := func(id string) bool {
		s.mu.Lock()
		used := s.projects[id] != nil || len(s.projectIDs[id]) != 0
		s.mu.Unlock()
		if used {
			return true
		}
		if s.mgr != nil {
			if _, err := s.mgr.Get(ctx, id); err == nil {
				return true
			}
		}
		return false
	}
	id := base
	for n := 2; taken(id); n++ {
		id = fmt.Sprintf("%s-%d", base, n)
	}
	return id
}

// CreateProject scaffolds a new Studio project from a starter template.
func (s *Studio) CreateProject(ctx context.Context, opts CreateProjectOptions) (*Project, error) {
	tplID := strings.TrimSpace(opts.Template)
	if tplID == "" {
		tplID = "list"
	}
	tpl, ok := LookupTemplate(tplID)
	if !ok {
		return nil, fmt.Errorf("studio: unknown template %q", tplID)
	}
	autoID := strings.TrimSpace(opts.PluginID) == ""
	for {
		if autoID {
			opts.PluginID = s.freshPluginID(ctx, opts.Name, tpl)
		}
		pluginID, name, files := applyProjectOptions(tpl, opts)
		comp := s.CompileFiles(files, "")
		draft, err := s.createDraft(ctx, &Project{
			Template: tpl.ID, Name: name, PluginID: pluginID,
			Slot: strings.TrimSpace(opts.Slot), Files: files, Diagnostics: comp.Diagnostics,
			DefaultPage: tpl.DefaultPage, DefaultPath: tpl.DefaultRoute,
		})
		if !autoID || !errors.Is(err, errDraftIDInUse) {
			return draft, err
		}
	}
}

// createDraft allocates and publishes a compiled draft under the same lock.
// An import may reuse the draft created by a concurrent import.
func (s *Studio) createDraft(ctx context.Context, p *Project) (*Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.Installed {
		existing, err := s.draftForPluginLocked(p.PluginID)
		if existing != nil || err != nil {
			if err != nil {
				return nil, err
			}
			return cloneProject(existing), nil
		}
	}
	p.ID = p.PluginID
	for s.projects[p.ID] != nil || (p.ID != p.PluginID && len(s.projectIDs[p.ID]) != 0) {
		s.seq++
		p.ID = fmt.Sprintf("%s-%d", p.PluginID, s.seq)
	}
	p.Shadow = true
	p.Settings = map[string]any{}
	p.kv = map[string][]byte{}
	p.collections = map[string]json.RawMessage{}
	p.watchState = map[string]bool{}
	p.calls = []plugins.CallRecord{}
	p.logs = []string{}
	p.journal = []plugins.JournalEntry{}
	if man, err := plugins.ParseManifest([]byte(p.Files["manifest.json"])); err == nil {
		p.updatePageDefaults(man)
	}
	if err := s.commitDraftLocked(ctx, p); err != nil {
		return nil, err
	}
	return cloneProject(p), nil
}

// ListProjects returns summaries of all Studio projects, newest first.
func (s *Studio) ListProjects(_ context.Context) []ProjectSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ProjectSummary, 0, len(s.projects))
	for _, p := range s.projects {
		errs := 0
		for _, d := range p.Diagnostics {
			if d.Severity == "error" {
				errs++
			}
		}
		out = append(out, ProjectSummary{
			ID:        p.ID,
			Template:  p.Template,
			Name:      p.Name,
			PluginID:  p.PluginID,
			Slot:      p.Slot,
			Shadow:    p.Shadow,
			Errors:    errs,
			UpdatedAt: p.UpdatedAt,
			AddonOf:   p.AddonOf,
			Installed: p.Installed,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out
}

func (s *Studio) lookupLocked(id string) (*Project, bool) {
	p, err := s.resolveProjectLocked(id)
	return p, err == nil
}

func (s *Studio) resolveProjectLocked(id string) (*Project, error) {
	id = strings.TrimPrefix(id, "studio:")
	if p := s.projects[id]; p != nil {
		return p, nil
	}
	p, err := s.draftForPluginLocked(id)
	if p == nil && err == nil {
		return nil, ErrProjectNotFound
	}
	return p, err
}

func (s *Studio) draftForPluginLocked(pluginID string) (*Project, error) {
	ids := s.projectIDs[pluginID]
	switch len(ids) {
	case 0:
		return nil, nil
	case 1:
		return s.projects[ids[0]], nil
	default:
		return nil, errAmbiguousDraft
	}
}

func (s *Studio) commitDraftLocked(ctx context.Context, p *Project) error {
	previous := s.projects[p.ID]
	if previous == nil || previous.PluginID != p.PluginID {
		if len(s.projectIDs[p.PluginID]) != 0 {
			return errDraftIDInUse
		}
	}
	p.UpdatedAt = s.now()
	if previous == nil {
		p.CreatedAt = p.UpdatedAt
	} else if !p.UpdatedAt.After(previous.UpdatedAt) {
		p.UpdatedAt = previous.UpdatedAt.Add(time.Nanosecond)
	}
	if err := s.persistLocked(ctx, p); err != nil {
		return err
	}
	s.setProjectLocked(p)
	return nil
}

// updatePageDefaults pairs the default page with its current route. A starter
// may also have a separate Run route, such as the list starter's catalog.
func (p *Project) updatePageDefaults(man plugins.Manifest) {
	keepStarterRoute := false
	if p.DefaultPath != "" && !strings.HasPrefix(p.DefaultPath, "/ether/view/") {
		tpl, ok := LookupTemplate(p.Template)
		keepStarterRoute = ok && tpl.DefaultRoute == p.DefaultPath
	}
	p.DefaultPage = ""
	if !keepStarterRoute {
		p.DefaultPath = ""
	}
	if man.Ether != nil && len(man.Ether.Contributes.Pages) > 0 {
		page := man.Ether.Contributes.Pages[0]
		p.DefaultPage = page.Key
		if !keepStarterRoute {
			p.DefaultPath = page.Route
		}
	}
}

func (s *Studio) setProjectLocked(p *Project) {
	previous := s.projects[p.ID]
	if previous == nil || previous.PluginID != p.PluginID {
		if previous != nil {
			s.removeProjectIDLocked(previous)
		}
		ids := s.projectIDs[p.PluginID]
		i, _ := slices.BinarySearch(ids, p.ID)
		s.projectIDs[p.PluginID] = slices.Insert(ids, i, p.ID)
	}
	s.projects[p.ID] = p
}

func (s *Studio) removeProjectIDLocked(p *Project) {
	ids := s.projectIDs[p.PluginID]
	i, found := slices.BinarySearch(ids, p.ID)
	if found {
		ids = slices.Delete(ids, i, i+1)
	}
	if len(ids) == 0 {
		delete(s.projectIDs, p.PluginID)
		return
	}
	s.projectIDs[p.PluginID] = ids
}

// GetProject returns a copy of a Studio project by project ID or plugin ID.
func (s *Studio) GetProject(_ context.Context, id string) (*Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.resolveProjectLocked(id)
	if err != nil {
		return nil, err
	}
	return cloneProject(p), nil
}

// SaveFiles updates a project's files, recompiles it, and broadcasts a
// studio.reload event over the console stream (SPEC WS11a).
func (s *Studio) SaveFiles(
	ctx context.Context,
	id string,
	files map[string]string,
	shadow *bool,
	settings map[string]any,
) (*Project, CompileResult, error) {
	return s.saveFiles(ctx, id, files, shadow, settings, "")
}
func (s *Studio) saveFilesVersion(ctx context.Context, id string, files map[string]string, version string) (*Project, CompileResult, error) {
	return s.saveFiles(ctx, id, files, nil, nil, version)
}
func (s *Studio) saveFiles(ctx context.Context, id string, files map[string]string, shadow *bool, settings map[string]any, version string) (*Project, CompileResult, error) {
	s.mu.Lock()
	p, err := s.resolveProjectLocked(id)
	if err != nil {
		s.mu.Unlock()
		return nil, CompileResult{}, err
	}
	if version != "" && p.UpdatedAt.Format(time.RFC3339Nano) != version {
		s.mu.Unlock()
		return nil, CompileResult{}, fmt.Errorf("draft changed; read it again before saving")
	}
	p = cloneProject(p)
	merged := make(map[string]string, len(p.Files)+len(files))
	for k, v := range p.Files {
		merged[k] = v
	}
	for k, v := range files {
		if v == "" && len(files) == 1 {
			merged[k] = ""
		} else {
			merged[k] = v
		}
	}
	p.Files = merged
	if manRaw, hasMan := merged["manifest.json"]; hasMan {
		if man, err := plugins.ParseManifest([]byte(manRaw)); err == nil {
			p.updatePageDefaults(man)
			if man.ID != "" && man.ID != p.PluginID {
				p.Installed = false
				p.PluginID = man.ID
			}
			if man.Name != "" {
				p.Name = man.Name
			}
		}
	}
	if shadow != nil {
		p.Shadow = *shadow
	}
	if settings != nil {
		// Put caller-owned maps, slices and custom JSON values into the
		// same JSON representation that saved drafts use.
		raw, err := json.Marshal(settings)
		if err == nil {
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.UseNumber()
			p.Settings = nil
			err = decoder.Decode(&p.Settings)
		}
		if err != nil {
			s.mu.Unlock()
			return nil, CompileResult{}, errDraftSettings
		}
	}
	comp := s.CompileFiles(p.Files, "")
	p.Diagnostics = comp.Diagnostics
	if err := s.commitDraftLocked(ctx, p); err != nil {
		s.mu.Unlock()
		return nil, CompileResult{}, err
	}
	cloned := cloneProject(p)
	s.mu.Unlock()

	if s.publish != nil {
		_ = s.publish(ctx, "studio.reload", map[string]any{
			"projectId": cloned.ID,
			"pluginId":  cloned.PluginID,
			"ok":        comp.OK,
			"at":        cloned.UpdatedAt.Unix(),
		})
	}
	return cloned, comp, nil
}

// DeleteProject removes a project from Studio.
func (s *Studio) DeleteProject(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.resolveProjectLocked(id)
	if err != nil {
		return err
	}
	return s.deleteDraftLocked(ctx, p)
}

func (s *Studio) deleteDraftLocked(ctx context.Context, p *Project) error {
	if s.db != nil {
		if _, err := s.db.ExecContext(ctx, "DELETE FROM plugin_studio_projects WHERE id=?", p.ID); err != nil {
			return err
		}
	}
	delete(s.projects, p.ID)
	s.removeProjectIDLocked(p)
	return nil
}

// CompileFiles validates JSON files (manifest, settings schema, i18n strings)
// and compiles the TypeScript/JavaScript entry with wasm.Compile.
func (s *Studio) CompileFiles(files map[string]string, entryOverride string) CompileResult {
	diags := []wasm.Diagnostic{}
	manContent, hasMan := files["manifest.json"]
	var man plugins.Manifest
	if !hasMan {
		diags = append(diags, wasm.Diagnostic{
			File:     "manifest.json",
			Line:     1,
			Column:   1,
			Text:     "manifest.json is missing from the project",
			Severity: "error",
		})
		return CompileResult{OK: false, Diagnostics: diags}
	}

	var rawCheck any
	if err := json.Unmarshal([]byte(manContent), &rawCheck); err != nil {
		diags = append(diags, jsonSyntaxDiagnostic("manifest.json", manContent, err))
		return CompileResult{OK: false, Diagnostics: diags}
	}
	var err error
	man, err = plugins.ParseManifest([]byte(manContent))
	if err != nil {
		diags = append(diags, jsonSyntaxDiagnostic("manifest.json", manContent, err))
		return CompileResult{OK: false, Diagnostics: diags}
	}
	if verr := man.Validate(); verr != nil {
		var ve *plugins.ValidationError
		if errors.As(verr, &ve) {
			for _, fe := range ve.Fields {
				line, col := locateJSONField(manContent, fe.Field)
				diags = append(diags, wasm.Diagnostic{
					File:     "manifest.json",
					Line:     line,
					Column:   col,
					Text:     fe.Field + ": " + fe.Message,
					Severity: "error",
				})
			}
		} else {
			diags = append(diags, wasm.Diagnostic{
				File:     "manifest.json",
				Line:     1,
				Column:   1,
				Text:     verr.Error(),
				Severity: "error",
			})
		}
	}

	// Validate settings schema file if referenced.
	if man.Ether != nil && len(man.Ether.Settings) > 0 {
		ref := settingsRefOf(man.Ether.Settings)
		if ref != "" {
			schemaText, ok := files[ref]
			if !ok {
				line, col := locateJSONField(manContent, "ether.settings")
				diags = append(diags, wasm.Diagnostic{
					File:     "manifest.json",
					Line:     line,
					Column:   col,
					Text:     fmt.Sprintf("settings file %q is missing", ref),
					Severity: "error",
				})
			} else {
				var sdoc any
				if jerr := json.Unmarshal([]byte(schemaText), &sdoc); jerr != nil {
					diags = append(diags, jsonSyntaxDiagnostic(ref, schemaText, jerr))
				} else if serr := plugins.LintSettingsSchema([]byte(schemaText)); serr != nil {
					var ve *plugins.ValidationError
					if errors.As(serr, &ve) {
						for _, fe := range ve.Fields {
							line, col := locateJSONField(schemaText, fe.Field)
							diags = append(diags, wasm.Diagnostic{
								File:     ref,
								Line:     line,
								Column:   col,
								Text:     fe.Field + ": " + fe.Message,
								Severity: "error",
							})
						}
					}
				}
			}
		}
	}

	// Validate i18n strings files and $t: references.
	enStrings := map[string]string{}
	if man.Ether != nil {
		for loc, raw := range man.Ether.Strings {
			var strPath string
			if json.Unmarshal(raw, &strPath) == nil && strPath != "" {
				strContent, ok := files[strPath]
				if !ok {
					line, col := locateJSONField(manContent, "ether.strings."+loc)
					diags = append(diags, wasm.Diagnostic{
						File:     "manifest.json",
						Line:     line,
						Column:   col,
						Text:     fmt.Sprintf("strings file %q is missing", strPath),
						Severity: "error",
					})
					continue
				}
				var table map[string]string
				if jerr := json.Unmarshal([]byte(strContent), &table); jerr != nil {
					diags = append(diags, jsonSyntaxDiagnostic(strPath, strContent, jerr))
					continue
				}
				if loc == "en" {
					enStrings = table
				}
				for k, val := range table {
					if msg := plugins.LintCopy(val, 120); msg != "" {
						line, col := locateJSONField(strContent, k)
						diags = append(diags, wasm.Diagnostic{
							File:     strPath,
							Line:     line,
							Column:   col,
							Text:     fmt.Sprintf("%s: %s", k, msg),
							Severity: "warning",
						})
					}
				}
			}
		}
	}
	_ = enStrings

	entry := strings.TrimSpace(entryOverride)
	if entry == "" && man.Ether != nil {
		entry = man.Ether.Runtime.Entry
	}
	var js, sm []byte
	if entry != "" {
		var tsDiags []wasm.Diagnostic
		js, sm, tsDiags = wasm.Compile(files, entry)
		for _, td := range tsDiags {
			td.File = strings.TrimPrefix(td.File, "ether-vfs:")
			diags = append(diags, td)
		}
	}

	hasErr := false
	for _, d := range diags {
		if d.Severity == "error" {
			hasErr = true
			break
		}
	}
	return CompileResult{
		OK:            !hasErr,
		Diagnostics:   diags,
		JSSize:        len(js),
		SourcemapSize: len(sm),
		compiledJS:    js,
		sourcemap:     sm,
	}
}

// CheckProject runs the conformance and copy kit against the Studio project.
func (s *Studio) CheckProject(ctx context.Context, id string) (CheckReport, error) {
	p, err := s.GetProject(ctx, id)
	if err != nil {
		return CheckReport{}, err
	}
	return s.CheckFiles(ctx, p.ID, p.Files), nil
}

// CheckFiles runs the conformance and copy checks on a file set.
func (s *Studio) CheckFiles(ctx context.Context, projectID string, files map[string]string) CheckReport {
	_ = projectID
	data := make(map[string][]byte, len(files))
	for name, contents := range files {
		data[name] = []byte(contents)
	}
	pkg := &kit.Package{ManifestRaw: data["manifest.json"], Files: data}
	rep := kit.Check(ctx, pkg)
	checks := make([]CheckItem, 0, len(rep.Errors)+len(rep.Warnings)+1)
	for _, issue := range rep.Errors {
		checks = append(checks, CheckItem{ID: issue.Rule, Category: issue.Rule, Label: issue.Field, Status: "fail", Message: issue.Message})
	}
	for _, issue := range rep.Warnings {
		checks = append(checks, CheckItem{ID: issue.Rule, Category: issue.Rule, Label: issue.Field, Status: "warn", Message: issue.Message})
	}
	if rep.OK {
		checks = append(checks, CheckItem{ID: "conformance", Category: "conformance", Label: "Conformance", Status: "pass", Message: "Plugin passed conformance checks."})
	}
	return CheckReport{OK: rep.OK, Checks: checks, Diagnostics: []wasm.Diagnostic{}}
}

// RunProject executes a request or hot-path call against a project's sandboxed dev instance.
func (s *Studio) RunProject(ctx context.Context, id string, req RunRequest) (RunResponse, error) {
	s.mu.Lock()
	p, ok := s.lookupLocked(id)
	if !ok {
		s.mu.Unlock()
		return RunResponse{}, ErrProjectNotFound
	}
	files := cloneMap(p.Files)
	pluginID := p.PluginID
	projID := p.ID
	defaultPath := p.DefaultPath
	s.mu.Unlock()

	comp := s.CompileFiles(files, "")
	if !comp.OK || len(comp.compiledJS) == 0 {
		msg := "project has compile errors"
		for _, d := range comp.Diagnostics {
			if d.Severity == "error" {
				msg = d.Text
				break
			}
		}
		return RunResponse{}, fmt.Errorf("studio: %s", msg)
	}

	offline, _ := ctx.Value(offlinePreviewKey{}).(bool)
	host := &devHost{s: s, projectID: projID, offline: offline}
	plug, err := s.eng.LoadJS(pluginID, "0.1.0-dev", string(comp.compiledJS), host, wasm.Limits{})
	if err != nil {
		return RunResponse{}, err
	}
	defer plug.Close()

	start := s.now()
	if req.HotPath == "rank" || (req.HotPath == "" && !plug.HasHandle() && plug.HasRankKey()) {
		cand := plugins.CandidateFacts{
			ReleaseID:  "cand-1",
			Name:       "Movie.2024.2160p.UHD.BluRay.MULTI.FR.EN",
			Resolution: "2160p",
			Languages:  []string{"fr", "en"},
			Cached:     true,
			Verified:   true,
		}
		if req.Candidate != nil {
			cand = *req.Candidate
		}
		facts, _ := json.Marshal(cand)
		cfg := req.Config
		if len(cfg) == 0 {
			cfg = json.RawMessage(`{"language":"fr"}`)
		}
		keys, out, rerr := plug.RankBatch(ctx, []wasm.Candidate{{ReleaseID: cand.ReleaseID, Facts: facts}}, cfg)
		ms := s.now().Sub(start).Milliseconds()
		var bodyBytes json.RawMessage
		status := http.StatusOK
		errStr := ""
		if rerr != nil {
			status = http.StatusInternalServerError
			errStr = rerr.Error()
			bodyBytes, _ = json.Marshal(map[string]any{"error": errStr})
		} else {
			score := int64(0)
			if len(keys) > 0 {
				score = keys[0]
			}
			bodyBytes, _ = json.Marshal(map[string]any{
				"releaseId": cand.ReleaseID,
				"candidate": cand.Name,
				"score":     score,
				"slow":      out.SlowCandidates,
			})
		}
		return s.recordDevCall(projID, "POST", "hot:rank_key", status, ms, out.Units, facts, bodyBytes, nil, errStr), nil
	}

	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	routePath := strings.TrimSpace(req.Path)
	if routePath == "" {
		routePath = defaultPath
	}
	if routePath == "" {
		routePath = "/ether/health"
	}
	q := make(map[string][]string, len(req.Query))
	for k, v := range req.Query {
		q[k] = []string{v}
	}
	headers := map[string]string{
		"X-Ether-Deadline": start.Add(plugins.DeadlineFor(routePath)).UTC().Format(time.RFC3339),
	}
	for k, v := range req.Headers {
		headers[k] = v
	}
	if req.Locale != "" {
		headers["X-Ether-Locale"] = req.Locale
	}

	resp, outcome, callErr := plug.CallDetailed(ctx, wasm.Request{
		Method:  method,
		Path:    routePath,
		Query:   q,
		Headers: headers,
		Body:    req.Body,
	})
	ms := s.now().Sub(start).Milliseconds()
	body := unwrapResponseBody(resp.Body)
	if len(bytes.TrimSpace(body)) == 0 {
		body = json.RawMessage("{}")
	}
	status := resp.Status
	errStr := ""
	if callErr != nil {
		errStr = callErr.Error()
		if status == 0 {
			status = http.StatusInternalServerError
		}
	} else if status == 0 {
		status = http.StatusOK
	}
	return s.recordDevCall(projID, method, routePath, status, ms, outcome.Units, req.Body, body, resp.Headers, errStr), nil
}

func (s *Studio) recordDevCall(
	projID, method, route string,
	status int,
	ms, units int64,
	reqBody, respBody json.RawMessage,
	headers map[string]string,
	errStr string,
) RunResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.lookupLocked(projID)
	if !ok {
		return RunResponse{Status: status, Headers: headers, Body: respBody, MS: ms, Units: units}
	}
	p.nextCallID++
	call := plugins.CallRecord{
		ID:       p.nextCallID,
		Plugin:   p.PluginID,
		Route:    route,
		Method:   method,
		Status:   status,
		MS:       ms,
		Error:    errStr,
		Request:  RedactJSON(reqBody),
		Response: RedactJSON(respBody),
		Created:  s.now(),
	}
	p.calls = append([]plugins.CallRecord{call}, p.calls...)
	if len(p.calls) > plugins.CallsCap {
		p.calls = p.calls[:plugins.CallsCap]
	}
	hints := InspectCall(call)
	logs := append([]string(nil), p.logs...)
	journal := append([]plugins.JournalEntry(nil), p.journal...)
	return RunResponse{
		Status:  status,
		Headers: headers,
		Body:    respBody,
		MS:      ms,
		Units:   units,
		Logs:    logs,
		Call:    call,
		Hints:   hints,
		Journal: journal,
	}
}

// PreviewProject fetches and validates a page/slot ViewSpec document or capability
// route output from the project's sandboxed dev instance.
func (s *Studio) PreviewProject(
	ctx context.Context,
	id, pageKey, routeOverride string,
	params map[string]string,
) (PreviewResponse, error) {
	p, err := s.GetProject(ctx, id)
	if err != nil {
		return PreviewResponse{}, err
	}
	man, _ := plugins.ParseManifest([]byte(p.Files["manifest.json"]))
	route := strings.TrimSpace(routeOverride)
	page := strings.TrimSpace(pageKey)

	if route == "" && man.Ether != nil {
		if page != "" {
			for _, pg := range man.Ether.Contributes.Pages {
				if pg.Key == page {
					route = pg.Route
					break
				}
			}
			if route == "" {
				for _, sl := range man.Ether.Contributes.Slots {
					if sl.Slot == "title.detail" {
						continue
					}
					if sl.Key == page || sl.Slot == page || strings.ReplaceAll(sl.Slot, ".", "-") == page {
						route = sl.Route
						break
					}
				}
			}
		}
		if route == "" && len(man.Ether.Contributes.Pages) > 0 {
			page = man.Ether.Contributes.Pages[0].Key
			route = man.Ether.Contributes.Pages[0].Route
		}
		if route == "" {
			for _, sl := range man.Ether.Contributes.Slots {
				if sl.Slot == "title.detail" || sl.Route == "" {
					continue
				}
				page = sl.Key
				route = sl.Route
				break
			}
		}
	}
	if route == "" {
		route = p.DefaultPath
	}
	if route == "" {
		route = "/ether/health"
	}

	runResp, err := s.RunProject(ctx, p.ID, RunRequest{
		Method: http.MethodGet,
		Path:   route,
		Query:  params,
		Locale: params["locale"],
	})
	if err != nil {
		return PreviewResponse{}, err
	}

	var viewDoc struct {
		Title string          `json:"title,omitempty"`
		Spec  json.RawMessage `json:"spec"`
		Data  json.RawMessage `json:"data"`
	}
	if json.Unmarshal(runResp.Body, &viewDoc) == nil && len(viewDoc.Spec) > 0 {
		resolvedSpec := resolveStringsInJSON(viewDoc.Spec, p.Files, params["locale"])
		vres := viewspec.ValidatePlugin(resolvedSpec)
		data := viewDoc.Data
		if len(data) == 0 {
			data = json.RawMessage("{}")
		}
		return PreviewResponse{
			Kind:   "view",
			Route:  route,
			Page:   page,
			Title:  viewDoc.Title,
			Spec:   resolvedSpec,
			Data:   data,
			Body:   runResp.Body,
			Valid:  vres.OK,
			Errors: vres.Errors,
			Hints:  runResp.Hints,
			MS:     runResp.MS,
		}, nil
	}

	return PreviewResponse{
		Kind:  "route",
		Route: route,
		Body:  runResp.Body,
		Valid: runResp.Status >= 200 && runResp.Status < 300,
		Hints: runResp.Hints,
		MS:    runResp.MS,
	}, nil
}

// PreviewInstallProject prepares a Studio project for installation through the
// plugin host's permission sheet.
func (s *Studio) PreviewInstallProject(ctx context.Context, id string) (*plugins.Preview, error) {
	if s.mgr == nil {
		return nil, fmt.Errorf("studio: plugin manager is not configured")
	}
	src, err := s.buildInstallSource(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.mgr.PreviewInstall(ctx, src)
}

// InstallProject installs a Studio project into the live plugin host after the
// owner confirms the permission sheet.
func (s *Studio) InstallProject(ctx context.Context, id string, opts plugins.InstallOptions) (plugins.Record, error) {
	if s.mgr == nil {
		return plugins.Record{}, fmt.Errorf("studio: plugin manager is not configured")
	}
	s.mu.Lock()
	original, err := s.resolveProjectLocked(id)
	if err == nil {
		_, err = s.draftForPluginLocked(original.PluginID)
	}
	if err != nil {
		s.mu.Unlock()
		return plugins.Record{}, err
	}
	p := cloneProject(original)
	s.mu.Unlock()
	src, err := s.installSourceFor(ctx, p)
	if err != nil {
		return plugins.Record{}, err
	}
	preview, err := s.mgr.PreviewInstall(ctx, src)
	if err != nil {
		return plugins.Record{}, err
	}
	rec, err := s.mgr.Install(ctx, preview, opts)
	if err == nil {
		s.markInstalled(ctx, original, rec.ID)
		s.NotifyInstalled(ctx, rec)
	}
	return rec, err
}

// InstallProjectCopy installs the draft as a new plugin beside the one it
// came from ("Save as copy"): a fresh id, the same code and add-on link.
func (s *Studio) InstallProjectCopy(ctx context.Context, id string, opts plugins.InstallOptions) (plugins.Record, error) {
	p, err := s.GetProject(ctx, id)
	if err != nil {
		return plugins.Record{}, err
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(p.Files["manifest.json"]), &doc); err != nil {
		return plugins.Record{}, err
	}
	if name, _ := doc["name"].(string); name != "" {
		doc["name"] = name + " (copy)"
	}
	for {
		copyID := s.freshPluginID(ctx, p.Name+" copy", Template{DefaultPluginID: p.PluginID})
		doc["id"] = copyID
		files := map[string]string{"manifest.json": prettyJSON(doc)}
		created, err := s.createFromFiles(ctx, p.Name+" (copy)", copyID, p.Template, p.AddonOf, p.Files, files, false)
		if errors.Is(err, errDraftIDInUse) {
			continue
		}
		if err != nil {
			return plugins.Record{}, err
		}
		return s.InstallProject(ctx, created.ID, opts)
	}
}

func (s *Studio) markInstalled(ctx context.Context, original *Project, pluginID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The install used a specific snapshot. A replacement or edit made
	// while it ran must not be marked as the installed source.
	p := s.projects[original.ID]
	if p != original || p.PluginID != pluginID || p.Installed {
		return
	}
	candidate := *p
	candidate.Installed = true
	if err := s.commitDraftLocked(ctx, &candidate); err != nil {
		s.log.Warn("could not save installed draft", "project", p.ID, "err", err)
	}
}

// ForgetPlugin removes the installed plugin's draft when ownership is clear.
func (s *Studio) ForgetPlugin(ctx context.Context, pluginID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.draftForPluginLocked(pluginID)
	if err == nil && p != nil && p.Installed {
		if err := s.deleteDraftLocked(ctx, p); err != nil {
			s.log.Warn("could not remove installed draft", "project", p.ID, "err", err)
		}
	}
}

// NotifyInstalled tells the app a plugin was installed from Studio.
func (s *Studio) NotifyInstalled(ctx context.Context, rec plugins.Record) {
	if s != nil && s.installed != nil {
		s.installed(ctx, rec)
	}
}

// installBundlePath is where an installed Studio plugin's compiled bundle lives.
const installBundlePath = "dist/plugin.js"

// studioSourceEntry is package metadata on ether.runtime. The host uses entry
// to run the bundle, and Studio uses this field to reopen the original source.
const studioSourceEntry = "studioSourceEntry"

func (s *Studio) buildInstallSource(ctx context.Context, id string) (plugins.Source, error) {
	p, err := s.GetProject(ctx, id)
	if err != nil {
		return plugins.Source{}, err
	}
	return s.installSourceFor(ctx, p)
}

func (s *Studio) installSourceFor(ctx context.Context, p *Project) (plugins.Source, error) {
	comp := s.CompileFiles(p.Files, "")
	if !comp.OK {
		return plugins.Source{}, fmt.Errorf("studio: fix compile and manifest errors before installing")
	}
	byteFiles := make(map[string][]byte, len(p.Files)+2)
	for k, v := range p.Files {
		byteFiles[k] = []byte(v)
	}
	man, err := plugins.ParseManifest([]byte(p.Files["manifest.json"]))
	if err != nil {
		return plugins.Source{}, err
	}
	manifest := json.RawMessage(p.Files["manifest.json"])
	if man.Ether != nil && man.Ether.Runtime.Entry != "" && len(comp.compiledJS) > 0 {
		// Install the bundle Studio already built, under a .js entry. Left at
		// the .ts path, the host would bundle the bundle again and its
		// exports would vanish inside the second wrapper.
		sourceEntry := man.Ether.Runtime.Entry
		entry := installBundlePath
		for suffix := 2; ; suffix++ {
			existing, hasEntry := byteFiles[entry]
			_, hasMap := byteFiles[entry+".map"]
			if !hasMap && (!hasEntry || (entry == sourceEntry && bytes.Equal(existing, comp.compiledJS))) {
				break
			}
			entry = fmt.Sprintf("dist/plugin-%d.js", suffix)
		}
		byteFiles[entry] = comp.compiledJS
		if len(comp.sourcemap) > 0 {
			byteFiles[entry+".map"] = comp.sourcemap
		}
		var doc map[string]any
		dec := json.NewDecoder(bytes.NewReader(manifest))
		dec.UseNumber()
		if err := dec.Decode(&doc); err != nil {
			return plugins.Source{}, err
		}
		ether, _ := doc["ether"].(map[string]any)
		runtime, _ := ether["runtime"].(map[string]any)
		if runtime == nil {
			return plugins.Source{}, fmt.Errorf("studio: manifest runtime is missing")
		}
		runtime["entry"] = entry
		runtime[studioSourceEntry] = sourceEntry
		if manifest, err = json.Marshal(doc); err != nil {
			return plugins.Source{}, err
		}
		byteFiles["manifest.json"] = manifest
	}
	src := plugins.Source{
		Kind:     "studio",
		Manifest: manifest,
		Files:    byteFiles,
	}
	if p.AddonOf != "" && s.mgr != nil {
		// The edited add-on keeps answering through the same add-on link,
		// carried sealed from record to record.
		link, err := s.mgr.AddonLink(ctx, p.AddonOf)
		if err != nil {
			return plugins.Source{}, fmt.Errorf("studio: the add-on this draft came from is not installed: %w", err)
		}
		src.URL = link
	}
	return src, nil
}

// SetShadow toggles shadow mode on a Studio project's dev instance.
func (s *Studio) SetShadow(ctx context.Context, id string, shadow bool) (*Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.resolveProjectLocked(id)
	if err != nil {
		return nil, err
	}
	candidate := *p
	candidate.Shadow = shadow
	if err := s.commitDraftLocked(ctx, &candidate); err != nil {
		return nil, err
	}
	return cloneProject(&candidate), nil
}

// Journal returns the dev instance's recorded writes (shadow and live).
func (s *Studio) Journal(_ context.Context, id string, shadowOnly bool) ([]plugins.JournalEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.lookupLocked(id)
	if !ok {
		return nil, ErrProjectNotFound
	}
	out := make([]plugins.JournalEntry, 0, len(p.journal))
	for _, e := range p.journal {
		if shadowOnly && !e.Shadow {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

type collectionUpsertInverse struct {
	ID       string          `json:"id"`
	Existed  bool            `json:"existed"`
	Previous json.RawMessage `json:"previous"`
	Doc      json.RawMessage `json:"doc"`
}

// Undo reverts all non-undone entries in the dev instance's journal, newest first.
func (s *Studio) Undo(_ context.Context, id string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.lookupLocked(id)
	if !ok {
		return 0, ErrProjectNotFound
	}
	undone := 0
	for i := range p.journal {
		if p.journal[i].Undone {
			continue
		}
		e := &p.journal[i]
		if !e.Shadow {
			switch e.Op {
			case "collections.upsert":
				var inv collectionUpsertInverse
				if json.Unmarshal(e.Inverse, &inv) == nil && inv.ID != "" {
					if inv.Existed {
						p.collections[inv.ID] = inv.Previous
					} else {
						delete(p.collections, inv.ID)
					}
				}
			case "viewers.setWatchState":
				var inv struct {
					Key     string `json:"key"`
					Watched bool   `json:"watched"`
				}
				if json.Unmarshal(e.Inverse, &inv) == nil && inv.Key != "" {
					p.watchState[inv.Key] = inv.Watched
				}
			}
		}
		e.Undone = true
		undone++
	}
	return undone, nil
}

// Calls returns the dev instance's recorded calls and plain-language validation hints.
func (s *Studio) Calls(_ context.Context, id string) ([]plugins.CallRecord, []ValidationHint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.lookupLocked(id)
	if !ok {
		return nil, nil, ErrProjectNotFound
	}
	calls := append([]plugins.CallRecord(nil), p.calls...)
	return calls, InspectCalls(calls), nil
}

// devHost implements wasm.Host for a Studio sandboxed dev instance.
type offlinePreviewKey struct{}

type devHost struct {
	offline   bool
	s         *Studio
	projectID string
}

func (h *devHost) CallHost(ctx context.Context, name string, raw json.RawMessage) (json.RawMessage, error) {
	if h.offline {
		switch name {
		case "http.fetch", "http.fetchMany", "addon.get", "ai.complete":
			return nil, wasm.Forbidden(extend.T("Network access is off in this preview.").Source)
		}
	}
	var args []json.RawMessage
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: "host arguments must be an array"}
		}
	}
	str := func(i int) string {
		var v string
		if i < len(args) {
			_ = json.Unmarshal(args[i], &v)
		}
		return v
	}
	num := func(i int) int64 {
		var n float64
		if i < len(args) {
			_ = json.Unmarshal(args[i], &n)
		}
		return int64(n)
	}

	h.s.mu.Lock()
	p, ok := h.s.lookupLocked(h.projectID)
	if !ok {
		h.s.mu.Unlock()
		return nil, wasm.Forbidden("studio project not found")
	}

	// Real catalogue reads must obey the same declaration as installed plugins.
	// Preview is an owner surface, but silently granting access hides defects.
	if name == "catalog.search" || name == "catalog.get" || name == "secret.get" || name == "secret.set" || name == "secret.delete" {
		man, err := plugins.ParseManifest([]byte(p.Files["manifest.json"]))
		if err != nil || man.Ether == nil {
			h.s.mu.Unlock()
			return nil, wasm.Forbidden("a valid permission declaration is required")
		}
		if name == "secret.get" || name == "secret.set" || name == "secret.delete" {
			declared := false
			for _, key := range man.Ether.Permissions.Secrets {
				if key == str(0) {
					declared = true
				}
			}
			h.s.mu.Unlock()
			if !declared {
				return nil, wasm.Forbidden("secret access is not declared")
			}
			return nil, &wasm.Fault{Code: "unavailable", Message: "secrets are not available in Studio preview"}
		}
		if man.Ether.Permissions.Catalog != "read" {
			h.s.mu.Unlock()
			return nil, wasm.Forbidden("catalogue read access is not declared")
		}
	}

	recordJournal := func(op, detail string, inverse any) {
		p.nextJournID++
		invBytes, _ := json.Marshal(inverse)
		entry := plugins.JournalEntry{
			ID:      p.nextJournID,
			Plugin:  p.PluginID,
			Op:      op,
			Detail:  detail,
			Inverse: invBytes,
			Shadow:  p.Shadow,
			Created: h.s.now(),
		}
		p.journal = append([]plugins.JournalEntry{entry}, p.journal...)
	}

	switch name {
	case "log":
		level, msg := str(0), str(1)
		if len(args) == 1 {
			level, msg = "info", str(0)
		}
		line := level + ": " + msg
		if len(args) > 2 {
			line += " " + RedactJSON(args[2])
		}
		p.logs = append(p.logs, line)
		if len(p.logs) > plugins.LogsCap {
			p.logs = p.logs[len(p.logs)-plugins.LogsCap:]
		}
		h.s.mu.Unlock()
		return json.RawMessage("null"), nil

	case "settings.get":
		man, err := plugins.ParseManifest([]byte(p.Files["manifest.json"]))
		if err != nil || man.Ether == nil {
			h.s.mu.Unlock()
			return nil, wasm.Forbidden("a valid settings declaration is required")
		}
		schema := man.Ether.Settings
		if ref := settingsRefOf(schema); ref != "" {
			schema = json.RawMessage(p.Files[ref])
		}
		settings := plugins.NonSecretSettings(p.Settings, schema, man.Ether.Permissions.Secrets)
		h.s.mu.Unlock()
		return json.Marshal(settings)

	case "kv.get":
		v, exists := p.kv[str(0)]
		h.s.mu.Unlock()
		if !exists {
			return json.RawMessage("null"), nil
		}
		out, _ := json.Marshal(string(v))
		return out, nil

	case "kv.put":
		key := str(0)
		var val string
		if len(args) > 1 {
			val = plugins.DecodeKVValue(args[1])
		}
		p.kv[key] = []byte(val)
		h.s.mu.Unlock()
		return json.RawMessage("null"), nil

	case "kv.delete":
		delete(p.kv, str(0))
		h.s.mu.Unlock()
		return json.RawMessage("null"), nil

	case "kv.list":
		prefix := str(0)
		keys := []string{}
		for k := range p.kv {
			if strings.HasPrefix(k, prefix) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		h.s.mu.Unlock()
		out, _ := json.Marshal(keys)
		return out, nil

	case "kv.usage":
		var used int64
		for _, v := range p.kv {
			used += int64(len(v))
		}
		keys := int64(len(p.kv))
		h.s.mu.Unlock()
		out, _ := json.Marshal(plugins.KVUsage{
			Bytes:      used + keys*plugins.KVKeyChargeBytes,
			Keys:       keys,
			QuotaBytes: plugins.KVQuotaBytes,
			QuotaKeys:  plugins.KVQuotaKeys,
		})
		return out, nil

	case "badges.set":
		man, err := plugins.ParseManifest([]byte(p.Files["manifest.json"]))
		if err != nil {
			h.s.mu.Unlock()
			return nil, wasm.Forbidden("a valid manifest is required")
		}
		var entries []plugins.BadgeEntry
		if len(args) > 1 && len(args[1]) > 0 && string(args[1]) != "null" {
			if err := json.Unmarshal(args[1], &entries); err != nil {
				h.s.mu.Unlock()
				return nil, &wasm.Fault{Code: "bad_arguments", Message: "badges.set takes (setKey, entries[])"}
			}
		}
		norm, verr := plugins.ValidateBadgeSetCall(man, str(0), entries)
		if verr != nil {
			h.s.mu.Unlock()
			if errors.Is(verr, plugins.ErrPermissionDenied) {
				return nil, wasm.Forbidden(verr.Error())
			}
			return nil, &wasm.Fault{Code: string(wasm.StatusInvalidInput), Message: verr.Error()}
		}
		if !p.Shadow {
			if p.badges == nil {
				p.badges = map[string]map[string][]string{}
			}
			if p.badges[str(0)] == nil {
				p.badges[str(0)] = map[string][]string{}
			}
			for _, e := range norm {
				tmdbK, imdbK := plugins.ExternalBadgeKeys(e.Title)
				k := tmdbK
				if k == "" {
					k = imdbK
				}
				if len(e.Labels) == 0 {
					delete(p.badges[str(0)], k)
				} else {
					p.badges[str(0)][k] = e.Labels
				}
			}
		}
		recordJournal("badges.set", str(0), map[string]any{"op": "badges.set", "setKey": str(0), "entries": len(norm)})
		h.s.mu.Unlock()
		return json.RawMessage("null"), nil

	case "badges.clear":
		man, err := plugins.ParseManifest([]byte(p.Files["manifest.json"]))
		if err != nil {
			h.s.mu.Unlock()
			return nil, wasm.Forbidden("a valid manifest is required")
		}
		if verr := plugins.ValidateBadgeClearCall(man, str(0)); verr != nil {
			h.s.mu.Unlock()
			if errors.Is(verr, plugins.ErrPermissionDenied) {
				return nil, wasm.Forbidden(verr.Error())
			}
			return nil, &wasm.Fault{Code: string(wasm.StatusInvalidInput), Message: verr.Error()}
		}
		if !p.Shadow {
			delete(p.badges, str(0))
		}
		recordJournal("badges.clear", str(0), map[string]any{"op": "badges.clear", "setKey": str(0)})
		h.s.mu.Unlock()
		return json.RawMessage("null"), nil

	case "badges.usage":
		man, err := plugins.ParseManifest([]byte(p.Files["manifest.json"]))
		if err != nil || !man.HasCapability(plugins.CapPosterBadges) {
			h.s.mu.Unlock()
			return nil, wasm.Forbidden("poster_badges capability is required")
		}
		distinct := map[string]bool{}
		for _, setMap := range p.badges {
			for k := range setMap {
				distinct[k] = true
			}
		}
		h.s.mu.Unlock()
		out, _ := json.Marshal(plugins.BadgeUsage{Titles: int64(len(distinct)), QuotaTitles: plugins.PosterBadgeQuotaTitles})
		return out, nil

	case "events.publish":
		man, err := plugins.ParseManifest([]byte(p.Files["manifest.json"]))
		if err != nil {
			h.s.mu.Unlock()
			return nil, wasm.Forbidden("a valid manifest is required")
		}
		payload := json.RawMessage(`{}`)
		if len(args) > 1 && len(bytes.TrimSpace(args[1])) > 0 && string(bytes.TrimSpace(args[1])) != "null" {
			payload = args[1]
		}
		if _, _, verr := plugins.ValidatePublishEventCall(man, str(0), payload); verr != nil {
			h.s.mu.Unlock()
			if errors.Is(verr, plugins.ErrPermissionDenied) {
				return nil, wasm.Forbidden(verr.Error())
			}
			return nil, &wasm.Fault{Code: string(wasm.StatusInvalidInput), Message: verr.Error()}
		}
		recordJournal("events.publish", str(0), map[string]any{"op": "events.publish", "key": str(0), "payload": payload})
		h.s.mu.Unlock()
		return json.RawMessage("null"), nil

	case "collections.upsert":
		var colDoc map[string]any
		var rawDoc json.RawMessage
		if len(args) > 0 {
			rawDoc = args[0]
			_ = json.Unmarshal(args[0], &colDoc)
		}
		colID, _ := colDoc["id"].(string)
		colName, _ := colDoc["name"].(string)
		if colName == "" {
			colName = colID
		}
		prev, existed := p.collections[colID]
		if !p.Shadow && colID != "" {
			p.collections[colID] = rawDoc
		}
		recordJournal("collections.upsert", colName, collectionUpsertInverse{
			ID:       colID,
			Existed:  existed,
			Previous: prev,
			Doc:      rawDoc,
		})
		h.s.mu.Unlock()
		return json.RawMessage("null"), nil

	case "viewers.setWatchState":
		viewerID := num(0)
		titleID := str(1)
		var watched bool
		if len(args) > 2 {
			_ = json.Unmarshal(args[2], &watched)
		}
		key := fmt.Sprintf("%d:%s", viewerID, titleID)
		prev := p.watchState[key]
		if !p.Shadow {
			p.watchState[key] = watched
		}
		recordJournal("viewers.setWatchState", titleID, map[string]any{
			"key":      key,
			"viewerId": viewerID,
			"titleId":  titleID,
			"watched":  prev,
		})
		h.s.mu.Unlock()
		return json.RawMessage("null"), nil

	case "calendar.active":
		h.s.mu.Unlock()
		ok, err := plugins.CalendarActive(raw, time.Now())
		if err != nil {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: err.Error()}
		}
		return json.Marshal(ok)

	case "notify.owner":
		text := str(0)
		recordJournal("notify.owner", text, map[string]any{"text": text})
		p.logs = append(p.logs, "notice: "+text)
		h.s.mu.Unlock()
		return json.RawMessage("null"), nil

	case "ai.complete":
		man, _ := plugins.ParseManifest([]byte(p.Files["manifest.json"]))
		projectKey := p.ID
		h.s.mu.Unlock()
		if man.Ether == nil || !plugins.AIPermissionAllowsComplete(man.Ether.Permissions.AI) {
			return nil, wasm.Forbidden("ai: complete permission is not declared in manifest")
		}
		callPath := wasm.CallPath(ctx)
		if callPath != "" && !plugins.AICompleteAllowedPath(man, callPath, wasm.IsBackgroundCall(ctx)) {
			return nil, wasm.Forbidden("ai.complete cannot run on viewer or client request path " + callPath)
		}
		var req plugins.AICompleteRequest
		if len(args) > 0 && len(bytes.TrimSpace(args[0])) > 0 && string(bytes.TrimSpace(args[0])) != "null" {
			if err := json.Unmarshal(args[0], &req); err != nil {
				return nil, &wasm.Fault{Code: "bad_arguments", Message: "ai.complete argument must be a request object"}
			}
		}
		if callPath != "" && plugins.AICompleteSearchPath(man, callPath) {
			if req.TimeoutMS == 0 || time.Duration(req.TimeoutMS)*time.Millisecond > plugins.MaxAISearchTimeout {
				req.TimeoutMS = plugins.MaxAISearchTimeout.Milliseconds()
			}
		}
		if h.s.mgr == nil {
			if _, err := plugins.ValidateAICompleteRequest(req); err != nil {
				return nil, &wasm.Fault{Code: string(wasm.StatusInvalidInput), Message: err.Error()}
			}
			return nil, &wasm.Fault{Code: "not_configured", Message: "language model is not configured"}
		}
		resp, err := h.s.mgr.PreviewAIComplete(ctx, projectKey, req)
		if err != nil {
			var valid *plugins.ValidationError
			switch {
			case errors.As(err, &valid):
				return nil, &wasm.Fault{Code: string(wasm.StatusInvalidInput), Message: valid.Error()}
			case errors.Is(err, plugins.ErrNotConfigured):
				return nil, &wasm.Fault{Code: "not_configured", Message: "language model is not configured"}
			case errors.Is(err, plugins.ErrInvalidOutput):
				return nil, &wasm.Fault{Code: "invalid_output", Message: strings.TrimPrefix(err.Error(), "plugins: invalid language model output: ")}
			case errors.Is(err, plugins.ErrRateLimited):
				return nil, &wasm.Fault{Code: "rate_limited", Message: err.Error()}
			case errors.Is(err, context.DeadlineExceeded):
				return nil, &wasm.Fault{Code: string(wasm.StatusTimeout), Message: "host call timed out"}
			default:
				return nil, &wasm.Fault{Code: "unavailable", Message: err.Error()}
			}
		}
		return json.Marshal(resp)

	case "media.probe":
		man, _ := plugins.ParseManifest([]byte(p.Files["manifest.json"]))
		h.s.mu.Unlock()
		if man.Ether == nil || !plugins.MediaPermissionAllowsProbe(man.Ether.Permissions.Media) {
			return nil, wasm.Forbidden("media: probe permission is not declared in manifest")
		}
		if callPath := wasm.CallPath(ctx); callPath != "" && !plugins.MediaProbeAllowedPath(man, callPath, wasm.IsBackgroundCall(ctx)) {
			return nil, wasm.Forbidden("media.probe cannot run on viewer or client request path " + callPath)
		}
		var src core.PlayableSource
		if len(args) > 0 && len(bytes.TrimSpace(args[0])) > 0 && string(bytes.TrimSpace(args[0])) != "null" {
			if err := json.Unmarshal(args[0], &src); err != nil {
				return nil, &wasm.Fault{Code: "bad_arguments", Message: "media.probe argument must be a playable source object"}
			}
		}
		if err := plugins.ValidateMediaProbeSource(src); err != nil {
			return nil, &wasm.Fault{Code: string(wasm.StatusInvalidInput), Message: err.Error()}
		}
		return nil, &wasm.Fault{Code: "unavailable", Message: "media.probe is not available in Studio preview"}

	case "http.fetch":
		// Previews use real data: the draft's declared network permissions
		// gate the same guarded client an installed plugin gets.
		man, _ := plugins.ParseManifest([]byte(p.Files["manifest.json"]))
		h.s.mu.Unlock()
		if h.s.mgr == nil || man.Ether == nil {
			return json.RawMessage("null"), nil
		}
		var req struct {
			Method                string            `json:"method"`
			URL                   string            `json:"url"`
			Headers               map[string]string `json:"headers"`
			Body                  string            `json:"body"`
			BodyBase64            string            `json:"bodyBase64"`
			TimeoutMS             int64             `json:"timeoutMs"`
			KeepHeadersOnRedirect []string          `json:"keepHeadersOnRedirect"`
		}
		if len(args) > 0 {
			_ = json.Unmarshal(args[0], &req)
		}
		body := []byte(req.Body)
		if req.BodyBase64 != "" {
			if b, err := base64.StdEncoding.DecodeString(req.BodyBase64); err == nil {
				body = b
			}
		}
		resp, err := h.s.mgr.PreviewFetch(ctx, man.Ether.Permissions.Network, plugins.FetchRequest{
			Method:                req.Method,
			URL:                   req.URL,
			Headers:               req.Headers,
			Body:                  body,
			TimeoutMS:             req.TimeoutMS,
			KeepHeadersOnRedirect: req.KeepHeadersOnRedirect,
		})
		if err != nil {
			return nil, wasm.Forbidden(err.Error())
		}
		return json.Marshal(plugins.FetchResult(resp))

	case "http.fetchMany":
		man, _ := plugins.ParseManifest([]byte(p.Files["manifest.json"]))
		h.s.mu.Unlock()
		if h.s.mgr == nil || man.Ether == nil {
			return json.RawMessage("[]"), nil
		}
		reqs, opts, fault := plugins.ParseFetchManyArgs(args)
		if fault != nil {
			return nil, fault
		}
		results, err := h.s.mgr.PreviewFetchMany(ctx, man.Ether.Permissions.Network, reqs, opts)
		if err != nil {
			var f *wasm.Fault
			if errors.As(err, &f) {
				return nil, f
			}
			var ve *plugins.ValidationError
			if errors.As(err, &ve) {
				return nil, &wasm.Fault{Code: string(wasm.StatusInvalidInput), Message: ve.Error()}
			}
			return nil, &wasm.Fault{Code: "host_error", Message: err.Error()}
		}
		return json.Marshal(plugins.FetchManyResultWire(results))

	case "addon.get":
		addonOf := p.AddonOf
		h.s.mu.Unlock()
		if h.s.mgr == nil || addonOf == "" {
			return nil, wasm.Forbidden("this draft is not bound to an add-on")
		}
		resp, err := h.s.mgr.AddonFetch(ctx, addonOf, str(0))
		if err != nil {
			return nil, &wasm.Fault{Code: "upstream", Message: err.Error()}
		}
		return plugins.AddonResult(resp)

	case "catalog.search":
		// Agent previews use the sample catalogue, since live lookups can
		// refresh data through metadata providers.
		h.s.mu.Unlock()
		if !h.offline && h.s.mgr != nil {
			if out, ok, err := h.s.mgr.PreviewCatalogSearch(ctx, str(0), int(num(1)), int(num(2))); ok {
				if err != nil {
					return nil, &wasm.Fault{Code: "unavailable", Message: err.Error()}
				}
				return out, nil
			}
		}
		return json.RawMessage(`{"titles":[{"id":1,"title":"The Matrix","type":"movie","year":1999}]}`), nil

	case "catalog.get":
		h.s.mu.Unlock()
		if !h.offline && h.s.mgr != nil {
			if out, ok, err := h.s.mgr.PreviewCatalogGet(ctx, str(0)); ok {
				if err != nil {
					return nil, &wasm.Fault{Code: "unavailable", Message: err.Error()}
				}
				return out, nil
			}
		}
		return json.RawMessage(`{"id":1,"title":"The Matrix","type":"movie","year":1999}`), nil

	case "folders.roots":
		h.s.mu.Unlock()
		return json.RawMessage(`[]`), nil
	case "folders.list":
		h.s.mu.Unlock()
		return json.RawMessage(`{"entries":[{"name":"Movie (2024)","path":"movies/Movie (2024)","dir":true}],"nextCursor":"","truncated":false}`), nil

	case "folders.stat":
		p := str(1)
		h.s.mu.Unlock()
		out, _ := json.Marshal(plugins.FolderEntry{Name: path.Base(p), Path: p, Dir: false, Size: 1024})
		return out, nil

	default:
		h.s.mu.Unlock()
		return json.RawMessage("null"), nil
	}
}

func resolveStringsInJSON(raw json.RawMessage, files map[string]string, locale string) json.RawMessage {
	table := map[string]string{}
	if enRaw, ok := files["i18n/en.json"]; ok {
		_ = json.Unmarshal([]byte(enRaw), &table)
	}
	if locale != "" && locale != "en" {
		if locRaw, ok := files["i18n/"+locale+".json"]; ok {
			var locTable map[string]string
			if json.Unmarshal([]byte(locRaw), &locTable) == nil {
				for k, v := range locTable {
					table[k] = v
				}
			}
		}
	}
	if len(table) == 0 {
		return raw
	}
	var node any
	if json.Unmarshal(raw, &node) != nil {
		return raw
	}
	var walk func(any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case string:
			if strings.HasPrefix(t, "$t:") {
				key := strings.TrimPrefix(t, "$t:")
				if resolved, ok := table[key]; ok {
					return resolved
				}
			}
			return t
		case map[string]any:
			for k, child := range t {
				t[k] = walk(child)
			}
			return t
		case []any:
			for i, child := range t {
				t[i] = walk(child)
			}
			return t
		default:
			return v
		}
	}
	out, err := json.Marshal(walk(node))
	if err != nil {
		return raw
	}
	return out
}

func settingsRefOf(raw json.RawMessage) string {
	var doc map[string]any
	if json.Unmarshal(raw, &doc) == nil {
		if ref, ok := doc["$ref"].(string); ok {
			return ref
		}
	}
	return ""
}

func cloneMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneProject(p *Project) *Project {
	cp := *p
	cp.Files = cloneMap(p.Files)
	if p.Settings != nil {
		cp.Settings = cloneSetting(p.Settings).(map[string]any)
	}
	cp.Diagnostics = append([]wasm.Diagnostic(nil), p.Diagnostics...)
	cp.calls = append([]plugins.CallRecord(nil), p.calls...)
	cp.logs = append([]string(nil), p.logs...)
	cp.journal = append([]plugins.JournalEntry(nil), p.journal...)
	return &cp
}

// cloneSetting copies the JSON containers used by saved drafts.
func cloneSetting(value any) any {
	switch value := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(value))
		for k, v := range value {
			out[k] = cloneSetting(v)
		}
		return out
	case []any:
		out := make([]any, len(value))
		for i, v := range value {
			out[i] = cloneSetting(v)
		}
		return out
	default:
		return value
	}
}
