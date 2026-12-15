package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// Quality profile import sources.
const (
	ImportSourceTrash       = "trash"
	ImportSourceDictionarry = "dictionarry"
	ImportSourceProfilarr   = "profilarr"
)

// importRequest names a TRaSH or Profilarr (Dictionarry) profile (app +
// optional source + profile id) or carries pasted profile JSON; name is the
// owner's choice for the saved profile.
type importRequest struct {
	App      string `json:"app"`
	Source   string `json:"source"`
	Database string `json:"database,omitempty"`
	Sync     *bool  `json:"sync,omitempty"`
	Profile  string `json:"profile"`
	JSON     string `json:"json"`
	Name     string `json:"name"`
}

// maxImportBody bounds a pasted profile; TRaSH's largest is ~10 KiB.
const maxImportBody = 1 << 20

func (h *consoleAPI) trashProfiles(w http.ResponseWriter, r *http.Request) {
	app := r.PathValue("app")
	if !validApp(app) {
		consoleError(w, http.StatusBadRequest, "invalid", "app must be radarr or sonarr")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	items, err := h.deps.Guides.Profiles(ctx, app)
	if err != nil && len(items) == 0 {
		h.importFail(w, err)
		return
	}
	if items == nil {
		items = []TrashProfile{}
	}
	out := struct {
		Items   []TrashProfile `json:"items"`
		Warning string         `json:"warning,omitempty"`
	}{Items: items}
	if err != nil {
		h.deps.Logger.Warn("TRaSH Guides profile list is partial", "err", err)
		out.Warning = "Some quality profiles couldn't be read (" + trashReason(err) + "); the list is partial."
	}
	consoleJSON(w, http.StatusOK, out)
}

func (h *consoleAPI) presets(w http.ResponseWriter, _ *http.Request) {
	items := config.DefaultQuality().Profiles
	for i := range items {
		items[i].Import = nil
	}
	consoleJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *consoleAPI) dictionarryForDatabase(database string) (*Dictionarry, error) {
	database = strings.TrimSpace(database)
	if database == "" {
		return h.deps.Dictionarry, nil
	}
	for _, db := range h.s.qualityCfg().Databases {
		if db.ID == database {
			norm, err := config.NormalizeProfileDatabase(db.Repo, db.Branch)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", ErrDictionarryUnavailable, err)
			}
			return h.deps.Dictionarry.ForDatabase(db.ID, norm.ArchiveURL), nil
		}
	}
	return nil, ErrDictionarryNotFound
}

func (h *consoleAPI) dictionarryProfiles(w http.ResponseWriter, r *http.Request) {
	app := r.PathValue("app")
	if !validApp(app) {
		consoleError(w, http.StatusBadRequest, "invalid", "app must be radarr or sonarr")
		return
	}
	database := strings.TrimSpace(r.URL.Query().Get("database"))
	client, err := h.dictionarryForDatabase(database)
	if err != nil {
		if errors.Is(err, ErrDictionarryNotFound) {
			consoleError(w, http.StatusNotFound, "not_found", "no such profile database")
			return
		}
		h.dictionarryFail(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	items, err := client.Profiles(ctx, app)
	if err != nil {
		h.dictionarryFail(w, err)
		return
	}
	if items == nil {
		items = []TrashProfile{}
	}
	consoleJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *consoleAPI) checkQualityDatabase(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Repo   string `json:"repo"`
		Branch string `json:"branch"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	if err := d.Decode(&in); err != nil {
		consoleJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "invalid request body"})
		return
	}
	norm, err := config.NormalizeProfileDatabase(in.Repo, in.Branch)
	if err != nil {
		consoleJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	client := h.deps.Dictionarry.ForDatabase(norm.ID, norm.ArchiveURL)
	seen := map[string]bool{}
	for _, app := range []string{"radarr", "sonarr"} {
		items, ferr := client.Profiles(ctx, app)
		if ferr != nil {
			consoleJSON(w, http.StatusOK, map[string]any{"ok": false, "error": trashReason(ferr)})
			return
		}
		for _, item := range items {
			seen[item.ID] = true
		}
	}
	if len(seen) == 0 {
		consoleJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "This database does not contain any quality profiles."})
		return
	}
	consoleJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"id":       norm.ID,
		"name":     norm.Name,
		"repo":     norm.Repo,
		"branch":   norm.Branch,
		"profiles": len(seen),
	})
}

func (h *consoleAPI) previewImport(w http.ResponseWriter, r *http.Request) {
	var in importRequest
	if !decodeImport(w, r, &in) {
		return
	}
	plan, ok := h.plan(w, r, in)
	if !ok {
		return
	}
	if plan.Unusable != "" {
		plan.Unusable = localizeImportMessage(r, plan.Unusable, plan.Unusable)
	}
	consoleJSON(w, http.StatusOK, plan)
}

func (h *consoleAPI) applyImport(w http.ResponseWriter, r *http.Request) {
	var in importRequest
	if !decodeImport(w, r, &in) {
		return
	}
	if h.deps.SaveConfig == nil {
		consoleError(w, http.StatusNotImplemented, "not_implemented", "profile imports are not available")
		return
	}
	plan, ok := h.plan(w, r, in)
	if !ok {
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = plan.Profile.Name
	}
	if err := h.deps.SaveConfig(func(c *config.Config) error { return plan.Apply(c, name) }); err != nil {
		switch {
		case errors.Is(err, ErrProfileExists):
			consoleError(w, http.StatusConflict, "exists", fmt.Sprintf("A profile named %q already exists; choose another name.", name))
		case errors.Is(err, ErrImportUnusable):
			consoleError(w, http.StatusBadRequest, "unusable", localizeImportMessage(r, err.Error(), plan.Unusable))
		case errors.Is(err, ErrImportRejected):
			consoleError(w, http.StatusBadRequest, "validation", err.Error())
		default:
			h.deps.Logger.Error("quality profile import: save failed", "err", err)
			consoleError(w, http.StatusInternalServerError, "save_failed", "could not save the configuration")
		}
		return
	}
	h.deps.Logger.Info("quality profile imported", "name", name, "app", plan.App, "formatsAdded", plan.Added())
	consoleJSON(w, http.StatusOK, map[string]any{"name": name, "formatsAdded": plan.Added()})
}

// syncQuality runs one imported-profile sync now and reports what changed.
func (h *consoleAPI) syncQuality(w http.ResponseWriter, r *http.Request) {
	if h.deps.SyncQuality == nil {
		consoleError(w, http.StatusNotImplemented, "not_implemented", "quality profile sync is not available")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	report, err := h.deps.SyncQuality(ctx)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			consoleError(w, http.StatusBadRequest, "canceled", "the request was canceled")
		case errors.Is(err, context.DeadlineExceeded):
			consoleError(w, http.StatusGatewayTimeout, "timeout", "the guide sync did not finish in time")
		case errors.Is(err, ErrImportRejected):
			consoleError(w, http.StatusBadRequest, "validation", err.Error())
		default:
			h.deps.Logger.Warn("quality profile sync failed", "err", err)
			consoleError(w, http.StatusInternalServerError, "save_failed", "could not save the configuration")
		}
		return
	}
	consoleJSON(w, http.StatusOK, report)
}

// plan builds the import preview for in, answering the request itself on
// failure.
func (h *consoleAPI) plan(w http.ResponseWriter, r *http.Request, in importRequest) (QualityImportPlan, bool) {
	app := strings.ToLower(strings.TrimSpace(in.App))
	if !validApp(app) {
		consoleError(w, http.StatusBadRequest, "invalid", "app must be radarr or sonarr")
		return QualityImportPlan{}, false
	}
	source := strings.ToLower(strings.TrimSpace(in.Source))
	if source != "" && source != ImportSourceTrash && source != ImportSourceDictionarry && source != ImportSourceProfilarr {
		consoleError(w, http.StatusBadRequest, "invalid", "source must be trash or dictionarry")
		return QualityImportPlan{}, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if source == ImportSourceDictionarry || source == ImportSourceProfilarr {
		if strings.TrimSpace(in.JSON) != "" || strings.TrimSpace(in.Profile) == "" {
			consoleError(w, http.StatusBadRequest, "invalid", "choose a Profilarr (Dictionarry) profile")
			return QualityImportPlan{}, false
		}
		dbID := strings.TrimSpace(in.Database)
		client, derr := h.dictionarryForDatabase(dbID)
		if derr != nil {
			if errors.Is(derr, ErrDictionarryNotFound) {
				consoleError(w, http.StatusNotFound, "not_found", "no such profile database")
				return QualityImportPlan{}, false
			}
			h.dictionarryFail(w, derr)
			return QualityImportPlan{}, false
		}
		imp, found, err := client.Import(ctx, app, in.Profile)
		if err != nil {
			h.dictionarryFail(w, err)
			return QualityImportPlan{}, false
		}
		cfg := config.Config{Resolver: h.s.resolverCfg(), Quality: h.s.qualityCfg()}
		plan := PlanQualityImport(imp, app, found, cfg)
		plan.Database = dbID
		if in.Sync != nil && !*in.Sync {
			plan.NoSync = true
		}
		return plan, true
	}
	profileID := strings.TrimSpace(in.Profile)
	pasted := strings.TrimSpace(in.JSON) != ""
	switch {
	case pasted && profileID != "":
		consoleError(w, http.StatusBadRequest, "invalid", "send a TRaSH profile or pasted JSON, not both")
		return QualityImportPlan{}, false
	case !pasted && profileID == "":
		consoleError(w, http.StatusBadRequest, "invalid", "choose a TRaSH profile or paste its JSON")
		return QualityImportPlan{}, false
	}
	loaded, err := h.deps.Guides.loadTrashImport(ctx, app, profileID, "", []byte(in.JSON))
	if err != nil {
		h.importFail(w, err)
		return QualityImportPlan{}, false
	}
	if loaded.parseErr != nil {
		var entry qualityEntryError
		if errors.As(loaded.parseErr, &entry) {
			source, args := entry.message()
			consoleError(w, http.StatusBadRequest, "invalid", localizeImportMessage(r, entry.Error(), source, args...))
			return QualityImportPlan{}, false
		}
		msg := strings.TrimPrefix(loaded.parseErr.Error(), "quality profile: ")
		consoleError(w, http.StatusBadRequest, "invalid", strings.ToUpper(msg[:1])+msg[1:]+".")
		return QualityImportPlan{}, false
	}
	imp := loaded.profile
	if gerr := loaded.groupErr; gerr != nil {
		imp.Warnings = append(imp.Warnings, fmt.Sprintf("Couldn't read every TRaSH default format group (%s); only the profile's own formats and the groups that loaded are in this import.", trashReason(gerr)))
	}
	cfg := config.Config{Resolver: h.s.resolverCfg(), Quality: h.s.qualityCfg()}
	plan := PlanQualityImport(imp, loaded.app, loaded.formats, cfg)
	if ferr := loaded.formatErr; ferr != nil {
		missing := 0
		for _, f := range plan.Formats {
			if f.Status == FormatMissing {
				missing++
			}
		}
		if missing > 0 {
			h.deps.Logger.Warn("quality profile import: custom formats unavailable", "err", ferr)
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("Couldn't look up every custom format (%s). Paste the missing ones under a quality profile's More options, then import again.", trashReason(ferr)))
			for i := range plan.Formats {
				if plan.Formats[i].Status == FormatMissing {
					plan.Formats[i].Reason = "Couldn't reach TRaSH Guides"
				}
			}
		}
	}
	if in.Sync != nil && !*in.Sync {
		plan.NoSync = true
	}
	return plan, true
}

func localizeImportMessage(r *http.Request, fallback, source string, args ...string) string {
	return rowtext.Template(source, args...).Render(rowtext.Locale(r.Header.Get("Accept-Language")), fallback)
}

func decodeImport(w http.ResponseWriter, r *http.Request, in *importRequest) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxImportBody))
	d.DisallowUnknownFields()
	if err := d.Decode(in); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			consoleError(w, http.StatusRequestEntityTooLarge, "too_large", "the profile JSON is larger than 1 MiB")
		} else {
			consoleError(w, http.StatusBadRequest, "invalid", "invalid request body")
		}
		return false
	}
	return true
}

// trashReason is err as the owner should read it.
func trashReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "GitHub did not answer in time"
	case errors.Is(err, ErrTrashUnavailable):
		return strings.TrimPrefix(err.Error(), ErrTrashUnavailable.Error()+": ")
	case errors.Is(err, ErrDictionarryUnavailable):
		return strings.TrimPrefix(err.Error(), ErrDictionarryUnavailable.Error()+": ")
	default:
		return err.Error()
	}
}

func (h *consoleAPI) importFail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrTrashNotFound):
		consoleError(w, http.StatusNotFound, "not_found", "TRaSH Guides has no such profile")
	case errors.Is(err, context.Canceled):
		consoleError(w, http.StatusBadRequest, "canceled", "the request was canceled")
	default:
		h.deps.Logger.Warn("TRaSH Guides request failed", "err", err)
		consoleError(w, http.StatusBadGateway, "upstream", "Couldn't load TRaSH Guides: "+trashReason(err)+".")
	}
}

func (h *consoleAPI) dictionarryFail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrDictionarryAmbiguous):
		consoleError(w, http.StatusBadRequest, "ambiguous_profile", err.Error())
	case errors.Is(err, ErrDictionarryNotFound):
		consoleError(w, http.StatusNotFound, "not_found", "Profilarr (Dictionarry) has no such profile")
	case errors.Is(err, context.Canceled):
		consoleError(w, http.StatusBadRequest, "canceled", "the request was canceled")
	default:
		h.deps.Logger.Warn("Profilarr (Dictionarry) request failed", "err", err)
		consoleError(w, http.StatusBadGateway, "upstream", "Couldn't load Profilarr (Dictionarry): "+trashReason(err)+".")
	}
}
