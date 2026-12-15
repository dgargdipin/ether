package studio

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/braedonsaunders/ether/internal/httpjson"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// Handler returns the HTTP handler for /api/plugins/studio/*.
func (s *Studio) Handler() http.Handler {
	sw := route.NewSwitch(func(r *http.Request) []string { return studioSegments(r.URL.Path) }, http.HandlerFunc(serveRouteNotFound))
	s.studioRoutes(sw)
	return sw
}

// WrapPluginHandler wraps the plugin manager's /api/plugins/* handler so
// /api/plugins/studio/* routes to Studio and dev-instance view/action/call
// requests (e.g. /api/plugins/studio:{id}/views/{page}) are served directly
// by the Studio sandboxed dev instance.
func (s *Studio) WrapPluginHandler(next http.Handler) http.Handler {
	if next == nil {
		next = http.HandlerFunc(serveRouteNotFound)
	}
	sw := route.NewSwitch(pluginSegments, next)
	s.studioRoutes(sw)
	sw.HandleWhen(http.MethodPost, "/{draft}/views/{page...}", s.draft("page"), http.HandlerFunc(s.serveDraftView))
	sw.HandleWhen(http.MethodPost, "/{draft}/actions/{action...}", s.draft("action"), http.HandlerFunc(s.serveDraftAction))
	sw.HandleWhen(http.MethodGet, "/{draft}/calls", s.draft(""), http.HandlerFunc(s.serveDraftCalls))
	sw.HandleWhen(http.MethodGet, "/{draft}/calls/", s.draft(""), http.HandlerFunc(s.serveDraftCalls))
	return sw
}

// pluginSegments gives Studio's own paths (studio or studio/... after an
// optional /api/plugins) as studioSegments, and other paths split as they are.
func pluginSegments(r *http.Request) []string {
	rel := strings.TrimPrefix(r.URL.Path, "/api/plugins")
	rel = strings.TrimPrefix(rel, "/")
	if rel == "studio" || strings.HasPrefix(rel, "studio/") {
		return studioSegments(r.URL.Path)
	}
	return strings.Split(rel, "/")
}

// studioSegments is "studio" followed by the path below the first of the
// Studio prefixes it starts with; "/studio" and "/studio/" both end in one
// empty segment.
func studioSegments(path string) []string {
	for _, prefix := range []string{"/api/plugins/studio", "/plugins/studio", "/studio"} {
		if strings.HasPrefix(path, prefix) {
			path = strings.TrimPrefix(path, prefix)
			break
		}
	}
	return append([]string{"studio"}, strings.Split(strings.TrimPrefix(path, "/"), "/")...)
}

func (s *Studio) studioRoutes(sw *route.Switch) {
	sw.HandleFunc(http.MethodGet, "/studio/templates", s.serveTemplates)
	sw.HandleFunc(http.MethodGet, "/studio/projects", s.serveListProjects)
	sw.HandleFunc(http.MethodPost, "/studio/projects", s.serveCreateProject)
	sw.HandleFunc(http.MethodPost, "/studio/import", s.serveImport)
	sw.HandleFunc(http.MethodPost, "/studio/compile", s.serveCompile)
	sw.HandleFunc(http.MethodPost, "/studio/check", s.serveCheck)
	// An empty project id: projects/ and projects//...
	sw.HandleFunc("*", "/studio/projects/", serveProjectIDRequired)
	sw.HandleFunc("*", "/studio/projects//{rest...}", serveProjectIDRequired)
	// A trailing slash after the id is the same as none.
	for _, p := range []string{"/studio/projects/{id}", "/studio/projects/{id}/"} {
		sw.HandleFunc(http.MethodGet, p, s.serveGetProject)
		sw.HandleFunc(http.MethodDelete, p, s.serveDeleteProject)
		sw.HandleFunc(http.MethodPut, p, s.serveSaveProject)
	}
	sw.HandleFunc(http.MethodPut, "/studio/projects/{id}/files", s.serveSaveProject)
	sw.HandleFunc(http.MethodPost, "/studio/projects/{id}/compile", s.serveCompileProject)
	sw.HandleFunc(http.MethodPost, "/studio/projects/{id}/check", s.serveCheckProject)
	sw.HandleFunc(http.MethodPost, "/studio/projects/{id}/run", s.serveRunProject)
	sw.HandleFunc(http.MethodPost, "/studio/projects/{id}/preview", s.servePreviewProject)
	sw.HandleFunc(http.MethodPost, "/studio/projects/{id}/install/preview", s.servePreviewInstallProject)
	sw.HandleFunc(http.MethodPost, "/studio/projects/{id}/install", s.serveInstallProject)
	sw.HandleFunc(http.MethodGet, "/studio/projects/{id}/shadow", s.serveProjectShadow)
	sw.HandleFunc(http.MethodPost, "/studio/projects/{id}/shadow", s.serveSetProjectShadow)
	sw.HandleFunc(http.MethodGet, "/studio/projects/{id}/journal", s.serveProjectJournal)
	sw.HandleFunc(http.MethodPost, "/studio/projects/{id}/undo", s.serveUndoProject)
	sw.HandleFunc(http.MethodGet, "/studio/projects/{id}/calls", s.serveProjectCalls)
	// Inspect answers other methods with its own 405.
	sw.HandleFunc(http.MethodGet, "/studio/inspect/{plugin...}", s.serveInspect)
	sw.HandleFunc("*", "/studio/inspect/{plugin...}", s.serveInspect)
	sw.HandleFunc("*", "/studio/{rest...}", serveRouteNotFound)
}

type draftKey struct{}

// draft is the guard for a Studio draft's dev-instance routes: {draft} is
// a project (optionally prefixed "studio:"), and an unprefixed id that is
// also installed belongs to the installed plugin. nonEmpty, when set, names
// a path value that must not be empty. The project found is passed to the
// handler in the request context.
func (s *Studio) draft(nonEmpty string) func(*http.Request) (*http.Request, bool) {
	return func(r *http.Request) (*http.Request, bool) {
		head := r.PathValue("draft")
		if head == "" || (nonEmpty != "" && r.PathValue(nonEmpty) == "") {
			return r, false
		}
		s.mu.Lock()
		proj, exists := s.lookupLocked(strings.TrimPrefix(head, "studio:"))
		s.mu.Unlock()
		if !exists {
			return r, false
		}
		if !strings.HasPrefix(head, "studio:") && s.mgr != nil {
			if _, err := s.mgr.Get(r.Context(), head); err == nil {
				return r, false
			}
		}
		return r.WithContext(context.WithValue(r.Context(), draftKey{}, proj)), true
	}
}

func (s *Studio) serveDraftView(w http.ResponseWriter, r *http.Request) {
	proj := r.Context().Value(draftKey{}).(*Project)
	subTail := r.PathValue("page")
	params := map[string]string{}
	for k, vals := range r.URL.Query() {
		if len(vals) > 0 {
			params[k] = vals[0]
		}
	}
	prev, err := s.PreviewProject(r.Context(), proj.ID, subTail, "", params)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if len(prev.Spec) == 0 {
		writeError(w, http.StatusBadRequest, "bad_viewspec", "route did not return a ViewSpec document")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"plugin": proj.PluginID,
		"page":   subTail,
		"title":  prev.Title,
		"spec":   prev.Spec,
		"data":   prev.Data,
	})
}

func (s *Studio) serveDraftAction(w http.ResponseWriter, r *http.Request) {
	proj := r.Context().Value(draftKey{}).(*Project)
	subTail := r.PathValue("action")
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	target := "/ether/action/" + subTail
	man, err := plugins.ParseManifest([]byte(proj.Files["manifest.json"]))
	if err == nil && man.Ether != nil {
		for _, cmd := range man.Ether.Contributes.Commands {
			if cmd.Key == subTail && cmd.Action != "" {
				if strings.HasPrefix(cmd.Action, "/") {
					target = cmd.Action
				} else {
					target = "/ether/action/" + cmd.Action
				}
				break
			}
		}
	}
	runResp, err := s.RunProject(r.Context(), proj.ID, RunRequest{
		Method: http.MethodPost,
		Path:   target,
		Body:   body,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if len(runResp.Body) == 0 {
		_, _ = w.Write([]byte("{}"))
	} else {
		_, _ = w.Write(runResp.Body)
	}
}

func (s *Studio) serveDraftCalls(w http.ResponseWriter, r *http.Request) {
	proj := r.Context().Value(draftKey{}).(*Project)
	calls, hints, err := s.Calls(r.Context(), proj.ID)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"calls": calls, "hints": hints})
}

func (s *Studio) serveTemplates(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"templates": Templates()})
}

func (s *Studio) serveListProjects(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"projects": s.ListProjects(r.Context())})
}

func (s *Studio) serveCreateProject(w http.ResponseWriter, r *http.Request) {
	var opts CreateProjectOptions
	if !decodeJSONBody(w, r, &opts) {
		return
	}
	proj, err := s.CreateProject(r.Context(), opts)
	if err != nil {
		writeStudioError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"project": proj})
}

func (s *Studio) serveImport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PluginID string `json:"pluginId"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	proj, err := s.ImportPlugin(r.Context(), strings.TrimSpace(body.PluginID))
	if errors.Is(err, ErrNotEditable) {
		writeError(w, http.StatusUnprocessableEntity, "not_editable", "This plugin runs on another device, so its code is not on this server.")
		return
	}
	if err != nil {
		writeStudioError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project": proj})
}

func (s *Studio) serveCompile(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Files map[string]string `json:"files"`
		Entry string            `json:"entry"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	res := s.CompileFiles(body.Files, body.Entry)
	writeJSON(w, http.StatusOK, res)
}

func (s *Studio) serveCheck(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ProjectID string            `json:"projectId"`
		Files     map[string]string `json:"files"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	res := s.CheckFiles(r.Context(), body.ProjectID, body.Files)
	writeJSON(w, http.StatusOK, res)
}

func serveProjectIDRequired(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotFound, "not_found", "project id required")
}

func serveRouteNotFound(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotFound, "not_found", "route not found")
}

func (s *Studio) serveInspect(w http.ResponseWriter, r *http.Request) {
	pluginID := r.PathValue("plugin")
	if pluginID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "plugin id required")
		return
	}
	s.serveInspectPlugin(w, r, pluginID)
}

func (s *Studio) serveGetProject(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	p, err := s.GetProject(ctx, id)
	if err != nil {
		writeStudioError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project": p})
}

func (s *Studio) serveDeleteProject(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	if err := s.DeleteProject(ctx, id); err != nil {
		writeStudioError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Studio) serveSaveProject(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	var body struct {
		Files    map[string]string `json:"files"`
		Shadow   *bool             `json:"shadow"`
		Settings map[string]any    `json:"settings"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	if len(body.Files) > 0 || body.Shadow != nil || body.Settings != nil {
		proj, comp, err := s.SaveFiles(ctx, id, body.Files, body.Shadow, body.Settings)
		if err != nil {
			writeStudioError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"project": proj,
			"compile": comp,
		})
		return
	}
	proj, err := s.GetProject(ctx, id)
	if err != nil {
		writeStudioError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project": proj})
}

func (s *Studio) serveCompileProject(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	var body struct {
		Files map[string]string `json:"files"`
		Entry string            `json:"entry"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&body)
	if len(body.Files) > 0 {
		proj, comp, err := s.SaveFiles(ctx, id, body.Files, nil, nil)
		if err != nil {
			writeStudioError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"project":       proj,
			"ok":            comp.OK,
			"diagnostics":   comp.Diagnostics,
			"jsSize":        comp.JSSize,
			"sourcemapSize": comp.SourcemapSize,
		})
		return
	}
	p, err := s.GetProject(ctx, id)
	if err != nil {
		writeStudioError(w, r, err)
		return
	}
	comp := s.CompileFiles(p.Files, body.Entry)
	writeJSON(w, http.StatusOK, comp)
}

func (s *Studio) serveCheckProject(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	var body struct {
		Files map[string]string `json:"files"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&body)
	if len(body.Files) > 0 {
		if _, _, err := s.SaveFiles(ctx, id, body.Files, nil, nil); err != nil {
			writeStudioError(w, r, err)
			return
		}
	}
	rep, err := s.CheckProject(ctx, id)
	if err != nil {
		writeStudioError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (s *Studio) serveRunProject(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	var req RunRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	res, err := s.RunProject(ctx, id, req)
	if err != nil {
		writeStudioError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Studio) servePreviewProject(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	pageKey := r.URL.Query().Get("page")
	routeOverride := r.URL.Query().Get("route")
	params := map[string]string{}
	for k, vals := range r.URL.Query() {
		if len(vals) > 0 {
			params[k] = vals[0]
		}
	}
	var body struct {
		Page   string            `json:"page"`
		Route  string            `json:"route"`
		Params map[string]string `json:"params"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
	if body.Page != "" {
		pageKey = body.Page
	}
	if body.Route != "" {
		routeOverride = body.Route
	}
	for k, v := range body.Params {
		params[k] = v
	}
	prev, err := s.PreviewProject(ctx, id, pageKey, routeOverride, params)
	if err != nil {
		writeStudioError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, prev)
}

func (s *Studio) servePreviewInstallProject(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	prev, err := s.PreviewInstallProject(ctx, id)
	if err != nil {
		writeStudioError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"preview": prev})
}

func (s *Studio) serveInstallProject(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	var body struct {
		Grants                 plugins.Grants `json:"grants"`
		Settings               map[string]any `json:"settings,omitempty"`
		AutoUpdate             bool           `json:"autoUpdate"`
		Shadow                 bool           `json:"shadow"`
		AcceptAddedPermissions bool           `json:"acceptAddedPermissions"`
		// AsCopy installs beside the plugin the draft came from.
		AsCopy bool `json:"asCopy"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
	install := s.InstallProject
	if body.AsCopy {
		install = s.InstallProjectCopy
	}
	rec, err := install(ctx, id, plugins.InstallOptions{
		Grants:                 body.Grants,
		Settings:               body.Settings,
		AutoUpdate:             body.AutoUpdate,
		Shadow:                 body.Shadow,
		AcceptAddedPermissions: body.AcceptAddedPermissions,
	})
	if err != nil {
		writeStudioError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"plugin": rec})
}

func (s *Studio) serveProjectShadow(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	entries, err := s.Journal(ctx, id, true)
	if err != nil {
		writeStudioError(w, r, err)
		return
	}
	p, _ := s.GetProject(ctx, id)
	shadowOn := false
	if p != nil {
		shadowOn = p.Shadow
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"shadow":  shadowOn,
		"entries": entries,
	})
}

func (s *Studio) serveSetProjectShadow(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	var body struct {
		Shadow bool `json:"shadow"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	p, err := s.SetShadow(ctx, id, body.Shadow)
	if err != nil {
		writeStudioError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project": p, "shadow": p.Shadow})
}

func (s *Studio) serveProjectJournal(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	entries, err := s.Journal(ctx, id, r.URL.Query().Get("shadow") == "1")
	if err != nil {
		writeStudioError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (s *Studio) serveUndoProject(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	n, err := s.Undo(ctx, id)
	if err != nil {
		writeStudioError(w, r, err)
		return
	}
	entries, _ := s.Journal(ctx, id, false)
	writeJSON(w, http.StatusOK, map[string]any{"undone": n, "entries": entries})
}

func (s *Studio) serveProjectCalls(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	calls, hints, err := s.Calls(ctx, id)
	if err != nil {
		writeStudioError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"calls": calls, "hints": hints})
}

func (s *Studio) serveInspectPlugin(w http.ResponseWriter, r *http.Request, pluginID string) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
		return
	}
	if calls, hints, err := s.Calls(r.Context(), pluginID); err == nil {
		writeJSON(w, http.StatusOK, map[string]any{"calls": calls, "hints": hints})
		return
	}
	if s.mgr == nil {
		writeError(w, http.StatusNotFound, "not_found", "plugin not found")
		return
	}
	subReq := httptest.NewRequest(http.MethodGet, "/"+pluginID+"/calls", nil).WithContext(r.Context())
	subRec := httptest.NewRecorder()
	s.mgr.Handler().ServeHTTP(subRec, subReq)
	if subRec.Code != http.StatusOK {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(subRec.Code)
		_, _ = w.Write(subRec.Body.Bytes())
		return
	}
	var payload struct {
		Calls []plugins.CallRecord `json:"calls"`
	}
	_ = json.Unmarshal(subRec.Body.Bytes(), &payload)
	redacted := make([]plugins.CallRecord, len(payload.Calls))
	for i, c := range payload.Calls {
		c.Request = RedactJSON([]byte(c.Request))
		c.Response = RedactJSON([]byte(c.Response))
		redacted[i] = c
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"calls": redacted,
		"hints": InspectCalls(redacted),
	})
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return false
	}
	return true
}

func writeStudioError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errDraftIDInUse), errors.Is(err, errAmbiguousDraft), errors.Is(err, errDraftSettings):
		message := err.Error()
		locale := rowtext.Locale(r.Header.Get("Accept-Language"))
		writeError(w, http.StatusBadRequest, "bad_request", rowtext.Template(message).Render(locale, message))
	case errors.Is(err, ErrProjectNotFound), errors.Is(err, plugins.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	default:
		var ve *plugins.ValidationError
		if errors.As(err, &ve) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"error": map[string]any{
					"code":    "validation_failed",
					"message": ve.Error(),
					"fields":  ve.Fields,
				},
			})
			return
		}
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	httpjson.Write(w, status, v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": msg,
		},
	})
}
