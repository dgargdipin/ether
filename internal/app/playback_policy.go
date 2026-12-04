package app

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/retryafter"
)

func (a *App) playbackPolicyHandler() http.Handler {
	m := &route.Mux{}
	m.HandleFunc("GET /policy", func(w http.ResponseWriter, r *http.Request) {
		catalog, err := a.compatibilityCatalog(r.Context())
		if err != nil {
			http.Error(w, "device policy unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(catalog)
	})
	m.HandleFunc("GET /prowlarr", a.handleProwlarrStatus)
	m.HandleFunc("POST /prowlarr/tags", a.handleProwlarrTags)
	m.HandleFunc("POST /prowlarr", a.handleProwlarrSync)
	m.HandleFunc("GET /disc-menus", a.handleDiscMenusStatus)
	m.HandleFunc("POST /disc-menus", a.handleDiscMenusUpdate)
	m.HandleFunc("GET /disc-menus/java", a.handleBDJStatus)
	m.HandleFunc("POST /disc-menus/java", a.handleBDJEnable)
	m.HandleFunc("POST /disc-menus/java/retry", a.handleBDJRetry)
	m.HandleFunc("DELETE /disc-menus/java", a.handleBDJRemove)
	return m
}

type discMenusStatus struct {
	Enabled    bool   `json:"enabled"`
	Locked     bool   `json:"locked"`
	LockReason string `json:"lockReason,omitempty"`
}

func (a *App) currentDiscMenusStatus() discMenusStatus {
	allowed := a.cfg.OperatorPolicy().Allows(operatorpolicy.DiscMenus)
	status := discMenusStatus{Enabled: a.cfg.Read().DiscMenus.On() && allowed, Locked: !allowed}
	if !allowed {
		status.LockReason = "operator-policy"
	}
	return status
}

func (a *App) handleDiscMenusStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(a.currentDiscMenusStatus())
}

func (a *App) handleDiscMenusUpdate(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.OperatorPolicy().Allows(operatorpolicy.DiscMenus) {
		http.Error(w, operatorpolicy.ErrDisabled.Error(), http.StatusForbidden)
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil || body.Enabled == nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if err := a.cfg.Update(func(c *config.Config) error {
		enabled := *body.Enabled
		c.DiscMenus.Enabled = &enabled
		return nil
	}); err != nil {
		http.Error(w, "failed to save disc menu setting", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(a.currentDiscMenusStatus())
}

func (a *App) handleBDJStatus(w http.ResponseWriter, _ *http.Request) {
	if a.bdjRuntime == nil {
		http.Error(w, "BD-J runtime unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(a.bdjRuntime.Status())
}

func (a *App) handleBDJEnable(w http.ResponseWriter, r *http.Request) {
	if a.bdjRuntime == nil {
		http.Error(w, "BD-J runtime unavailable", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if err := a.bdjRuntime.SetEnabled(body.Enabled); err != nil {
		a.bdjError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(a.bdjRuntime.Status())
}

func (a *App) handleBDJRetry(w http.ResponseWriter, _ *http.Request) {
	if a.bdjRuntime == nil {
		http.Error(w, "BD-J runtime unavailable", http.StatusServiceUnavailable)
		return
	}
	if err := a.bdjRuntime.Retry(); err != nil {
		a.bdjError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(a.bdjRuntime.Status())
}

func (a *App) handleBDJRemove(w http.ResponseWriter, _ *http.Request) {
	if a.bdjRuntime == nil {
		http.Error(w, "BD-J runtime unavailable", http.StatusServiceUnavailable)
		return
	}
	if err := a.bdjRuntime.Remove(); err != nil {
		a.bdjError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(a.bdjRuntime.Status())
}

func (a *App) bdjError(w http.ResponseWriter, err error) {
	status := http.StatusConflict
	if a.bdjRuntime != nil && a.bdjRuntime.Status().LockReason == "operator-policy" {
		status = http.StatusForbidden
	}
	http.Error(w, err.Error(), status)
}

// prowlarrRetryAfterHeader validates a Retry-After value before it is
// propagated to the caller: retryafter.Parse rejects empty, malformed and
// past values, and the delay is capped at newznab.MaxRateLimitPause (the
// Newznab client's shared bound) so a bogus upstream value is never
// forwarded verbatim. Returns "" when there is nothing valid to send.
func prowlarrRetryAfterHeader(v string) string {
	d, ok := retryafter.Parse(v, time.Now(), newznab.MaxRateLimitPause)
	if !ok {
		return ""
	}
	return strconv.FormatInt(int64(d/time.Second), 10)
}
func playbackConfigProblems(c config.Config, sections []string) []admin.FieldError {
	if sections == nil {
		return validatePlaybackConfig(c)
	}
	if !slices.Contains(sections, "plex") && !slices.Contains(sections, "resolver") {
		return nil
	}
	var errs []admin.FieldError
	for _, problem := range validatePlaybackConfig(c) {
		section, _, _ := strings.Cut(problem.Field, ".")
		if slices.Contains(sections, section) {
			errs = append(errs, problem)
		}
	}
	return errs
}

func validatePlaybackConfig(c config.Config) []admin.FieldError {
	var errs []admin.FieldError
	if c.Plex.FileCheckTimeout < 0 {
		errs = append(errs, admin.FieldError{Field: "plex.fileCheckTimeout", Message: "must be zero or positive"})
	}
	switch c.Resolver.PreferDirectVersions {
	case "", "off", "prefer", "strong", "only":
	default:
		errs = append(errs, admin.FieldError{Field: "resolver.preferDirectVersions", Message: "must be off, prefer, strong or only"})
	}
	switch c.Resolver.HardSubtitles {
	case "", "exclude", "allow":
	default:
		errs = append(errs, admin.FieldError{Field: "resolver.hardSubtitles", Message: "must be empty, exclude or allow"})
	}
	if sv := c.Resolver.SourceVersions; sv != nil {
		if path := sv.Invalid(); path != "" {
			errs = append(errs, admin.FieldError{Field: "resolver.sourceVersions." + path, Message: "must be offer, required or off"})
		}
	}
	if _, err := resolver.NewFormatScorer(c.Resolver.CustomFormats); err != nil {
		errs = append(errs, admin.FieldError{Field: "resolver.customFormats", Message: err.Error()})
	}
	if c.Resolver.HealthRace < 0 || c.Resolver.HealthRace > 4 {
		errs = append(errs, admin.FieldError{Field: "resolver.healthRace", Message: "must be 0 through 4"})
	}
	if c.Plex.CompatibilityVersion != "" && !plextv.ValidPMSVersion(c.Plex.CompatibilityVersion) {
		errs = append(errs, admin.FieldError{Field: "plex.compatibilityVersion", Message: "must be a valid public PMS version"})
	}
	return errs
}
