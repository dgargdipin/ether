package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/httpjson"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/viewspec"
)

// Handler serves the owner API. It is mounted at /api/plugins by the app,
// behind owner auth; paths here are relative to that mount.
func (m *Manager) Handler() http.Handler {
	mux := new(route.Mux)
	mux.HandleFunc("GET /", m.handleList)
	mux.HandleFunc("GET /catalogue", m.handleCatalogue)
	mux.HandleFunc("POST /catalogue/refresh", m.handleCatalogue)
	mux.HandleFunc("GET /catalogue/entries/{entry}", m.handleCatalogue)
	mux.HandleFunc("GET /marketplaces", m.handleMarketplaceSettings)
	mux.HandleFunc("POST /marketplaces", m.handleMarketplaceSettings)
	mux.HandleFunc("DELETE /marketplaces/{marketplace}", m.handleMarketplaceSettings)
	mux.HandleFunc("PUT /marketplaces/adult-content", m.handleMarketplaceSettings)

	mux.HandleFunc("POST /install/preview", m.handlePreview)
	mux.HandleFunc("POST /install", m.handleInstall)
	mux.HandleFunc("GET /{id}", m.handleGet)
	mux.HandleFunc("GET /{id}/icon", m.handleIcon)
	mux.HandleFunc("GET /runtime-limits", m.handleRuntimeLimits)
	mux.HandleFunc("PUT /runtime-limits", m.handleRuntimeLimits)
	mux.HandleFunc("GET /{id}/jobs", m.handleActionJobs)
	mux.HandleFunc("POST /{id}/jobs/cancel", m.handleCancelActionJob)
	mux.HandleFunc("POST /{id}/resources/{resource}", m.handleStremioResource)
	mux.HandleFunc("POST /{id}/directories/{key}", m.handleDirectory)
	mux.HandleFunc("GET /{id}/settings", m.handleGetSettings)
	mux.HandleFunc("PUT /{id}/settings", m.handlePutSettings)
	mux.HandleFunc("PUT /{id}/content-integrations/{integration}", m.handleContentIntegration)
	mux.HandleFunc("POST /{id}/content-integrations/{integration}/test", m.handleContentIntegration)
	mux.HandleFunc("DELETE /{id}/content-integrations/{integration}", m.handleContentIntegration)
	mux.HandleFunc("POST /{id}/options/{field}", m.handleOptions)
	mux.HandleFunc("POST /{id}/test", m.handleTest)
	mux.HandleFunc("POST /{id}/enable", m.handleEnable)
	mux.HandleFunc("POST /{id}/disable", m.handleDisable)
	mux.HandleFunc("PUT /{id}/grants", m.handleGrants)
	mux.HandleFunc("GET /{id}/auto-update", m.handleGetAutoUpdate)
	mux.HandleFunc("PUT /{id}/auto-update", m.handlePutAutoUpdate)
	mux.HandleFunc("PUT /{id}/roles", m.handlePutRoles)
	mux.HandleFunc("PUT /{id}/source-scope", m.handlePutSourceScope)
	mux.HandleFunc("POST /addons/preview", m.handleAddonPreview)
	mux.HandleFunc("POST /addons/configure-page", m.handleAddonLinkConfigPage)
	mux.HandleFunc("GET /{id}/addon-config", m.handleGetAddonConfig)
	mux.HandleFunc("POST /{id}/addon-config/test", m.handleTestAddonConfig)
	mux.HandleFunc("PUT /{id}/addon-config", m.handleSaveAddonConfig)
	mux.HandleFunc("POST /{id}/addon-config/page", m.handleAddonConfigPage)
	mux.HandleFunc("POST /addons", m.handleAddonInstall)
	mux.HandleFunc("POST /{id}/shadow", m.handleShadow)
	mux.HandleFunc("GET /{id}/shadow", m.handleShadowReport)
	mux.HandleFunc("GET /{id}/journal", m.handleJournal)
	mux.HandleFunc("POST /{id}/undo", m.handleUndo)
	mux.HandleFunc("GET /{id}/logs", m.handleLogs)
	mux.HandleFunc("GET /{id}/calls", m.handleCalls)
	mux.HandleFunc("POST /{id}/update/check", m.handleUpdateCheck)
	mux.HandleFunc("POST /{id}/update", m.handleUpdate)
	mux.HandleFunc("POST /{id}/rollback", m.handleRollback)
	mux.HandleFunc("DELETE /{id}", m.handleRemove)
	mux.HandleFunc("POST /{id}/views/{page}", m.handleView)
	mux.HandleFunc("POST /{id}/actions/{action}", m.handleAction)
	mux.HandleFunc("POST /{id}/proposals/{pid}", m.handleProposalDecision)
	return mux
}

func (m *Manager) handleCatalogue(w http.ResponseWriter, r *http.Request) {
	if !m.deps.OperatorPolicy.AdmitHTTP(w, operatorpolicy.Marketplace) {
		return
	}
	cat := m.getCatalogue()
	if cat == nil {
		writeJSON(w, http.StatusOK, map[string]any{"entries": []any{}, "configured": false})
		return
	}
	cat.ServeHTTP(w, r)
}

func (m *Manager) handleMarketplaceSettings(w http.ResponseWriter, r *http.Request) {
	if !m.deps.OperatorPolicy.AdmitHTTP(w, operatorpolicy.Marketplace) {
		return
	}
	if cat, ok := m.getCatalogue().(interface {
		SettingsHTTP(http.ResponseWriter, *http.Request)
	}); ok {
		cat.SettingsHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

// Summary is one row of the installed list.
type Summary struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Version       string `json:"version"`
	Kind          string `json:"kind,omitempty"`
	Summary       string `json:"summary,omitempty"`
	Icon          string `json:"icon,omitempty"`
	Enabled       bool   `json:"enabled"`
	Verified      bool   `json:"verified"`
	Shadow        bool   `json:"shadow"`
	AutoUpdate    bool   `json:"autoUpdate"`
	UpdateVersion string `json:"updateVersion,omitempty"`
	PrevVersion   string `json:"prevVersion,omitempty"`
	Health        string `json:"health"`
	// HealthReason is the plain-language reason behind a non-ok health,
	// such as "Recent calls were slow."
	HealthReason string `json:"healthReason,omitempty"`
	// HealthSidecar is "waiting" while the plugin's sidecar is not connected.
	HealthSidecar string   `json:"healthSidecar,omitempty"`
	Capabilities  []string `json:"capabilities,omitempty"`
	SourceKind    string   `json:"sourceKind,omitempty"`
	StremioOnly   bool     `json:"stremioOnly,omitempty"`
	InstalledAt   int64    `json:"installedAt"`
	// Roles and Host describe a Stremio add-on: what it can do, which of
	// that is switched on, and the host it is reached at (never the link,
	// which carries the owner's configuration).
	PluginRoleSettings
	Host string `json:"host,omitempty"`
}

func (m *Manager) summary(ctx context.Context, r Record, h Health) Summary {
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	s := Summary{ID: r.ID, Name: r.Name, Version: r.Version, Kind: r.Kind, Enabled: r.Enabled,
		Verified: r.Verified, Shadow: r.Shadow, AutoUpdate: r.AutoUpdate, UpdateVersion: r.UpdateVersion,
		PrevVersion: r.PrevVersion, Health: h.Status, HealthReason: h.Reason, HealthSidecar: h.Sidecar, SourceKind: r.SourceKind,
		StremioOnly: r.Manifest.IsStremioOnly(), InstalledAt: r.InstalledAt.Unix()}
	s.PluginRoleSettings = r.RoleSettings()
	if r.Manifest.SpeaksStremio() {
		if u, err := url.Parse(r.SourceURL); err == nil {
			s.Host = displayHost(u.Hostname())
		}
	}
	if r.Manifest.IsStremioOnly() {
		s.Summary = r.Manifest.Description
		for _, c := range r.Manifest.EffectiveEther().Capabilities {
			s.Capabilities = append(s.Capabilities, string(c))
		}
	}
	if r.Manifest.Ether != nil {
		s.Summary = r.Manifest.Ether.Summary
		if key, ok := strings.CutPrefix(s.Summary, "$t:"); ok {
			s.Summary = key
			if v, ok := m.ResolveText(ctx, r.ID, key, "en"); ok && strings.TrimSpace(v) != "" {
				s.Summary = v
			}
		}
		for _, c := range r.Manifest.Ether.Capabilities {
			s.Capabilities = append(s.Capabilities, string(c))
		}
	}
	s.Icon = m.resolveIconURL(ctx, r)
	// Plugin copy is often a "$t:" key; owners see the plugin's own text.
	if key, ok := strings.CutPrefix(s.Summary, "$t:"); ok {
		s.Summary = r.Manifest.Description
		if text, found := m.ResolveText(ctx, r.ID, key, "en"); found {
			s.Summary = text
		}
	}
	return s
}

func isHTTPURL(raw string) bool {
	return strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://")
}

func (m *Manager) declaredPluginIconURL(ctx context.Context, r Record) string {
	if r.Manifest.Ether != nil {
		icon := strings.TrimSpace(r.Manifest.Ether.Icon)
		if isHTTPURL(icon) {
			return icon
		}
		if icon != "" && !unsafePath(icon) && m.store.hasFile(ctx, r.ID, r.Version, icon) {
			return pluginIconURL(r, "", "")
		}
	}
	return ""
}

func (m *Manager) resolveIconURL(ctx context.Context, r Record) string {
	if icon := m.declaredPluginIconURL(ctx, r); icon != "" {
		return icon
	}
	if logo := strings.TrimSpace(r.Manifest.Logo); r.Manifest.Ether == nil && isHTTPURL(logo) {
		return logo
	}
	if cat, ok := m.getCatalogue().(interface{ EntryIconFor(Record) string }); ok {
		if icon := strings.TrimSpace(cat.EntryIconFor(r)); isHTTPURL(icon) {
			return icon
		}
	} else if cat, ok := m.getCatalogue().(interface{ EntryIcon(string) string }); ok {
		if catIcon := strings.TrimSpace(cat.EntryIcon(r.ID)); isHTTPURL(catIcon) {
			return catIcon
		}
	}
	return ""
}

// pluginIconURL is the cache-busted icon route for a plugin, or for one of
// its contributions when a selector is set.
func pluginIconURL(r Record, selector, key string) string {
	rev := r.Version
	if !r.UpdatedAt.IsZero() {
		rev += "-" + strconv.FormatInt(r.UpdatedAt.Unix(), 10)
	}
	q := url.Values{}
	if selector != "" {
		q.Set(selector, key)
	}
	q.Set("v", rev)
	return "/ether/api/plugins/" + url.PathEscape(r.ID) + "/icon?" + q.Encode()
}

// adapterIconPath returns the package path of an adapter's declared icon.
func adapterIconPath(r Record, key string) (string, bool) {
	if r.Manifest.Ether == nil {
		return "", false
	}
	for _, a := range r.Manifest.Ether.Contributes.FrontendAdapters {
		if a.Key == key && ValidAdapterIconPath(a.Icon) {
			return a.Icon, true
		}
	}
	return "", false
}

// AdapterIconURL is the mark the Apps page shows for one of a plugin's
// frontend adapters: the adapter's declared icon, else the plugin's own.
func (m *Manager) AdapterIconURL(ctx context.Context, r Record, key string) string {
	if p, ok := adapterIconPath(r, key); ok && m.store.hasFile(ctx, r.ID, r.Version, p) {
		return pluginIconURL(r, "adapter", key)
	}
	if u := m.resolveIconURL(ctx, r); u != "" {
		return u
	}
	if logo := strings.TrimSpace(r.Manifest.Logo); isHTTPURL(logo) {
		return logo
	}
	return ""
}

func kindIconPath(r Record, key string) string {
	if kind, ok := r.Manifest.MediaKindByKey(key); ok && ValidAdapterIconPath(kind.Library.Icon) {
		return kind.Library.Icon
	}
	return ""
}

// CatalogueIconURL resolves the mark for a plugin catalogue or library.
func (m *Manager) CatalogueIconURL(ctx context.Context, r Record, kindKey string) string {
	if p := kindIconPath(r, kindKey); p != "" && m.store.hasFile(ctx, r.ID, r.Version, p) {
		return pluginIconURL(r, "kind", kindKey)
	}
	if icon := m.declaredPluginIconURL(ctx, r); icon != "" {
		return icon
	}
	return r.Manifest.Logo
}

func (m *Manager) handleIcon(w http.ResponseWriter, r *http.Request) {
	rec, err := m.store.cachedRecord(r.Context(), r.PathValue("id"))
	if err != nil || rec.Manifest.Ether == nil {
		http.NotFound(w, r)
		return
	}
	iconPath := strings.TrimSpace(rec.Manifest.Ether.Icon)
	ref := "plugin-icon:" + rec.ID
	query := r.URL.Query()
	if key := query.Get("integration"); key != "" {
		if query.Get("kind") != "" || query.Get("adapter") != "" {
			http.NotFound(w, r)
			return
		}
		l := contentIntegrations(rec.Manifest)
		i := slices.IndexFunc(l, func(d ContentIntegration) bool { return d.Key == key && d.Logo != "" })
		if i < 0 {
			http.NotFound(w, r)
			return
		}
		iconPath = l[i].Logo
		ref += ":integration:" + key
	}
	if key := query.Get("kind"); key != "" {
		if query.Get("adapter") != "" {
			http.NotFound(w, r)
			return
		}
		iconPath, ref = kindIconPath(rec, key), "plugin-kind-icon:"+rec.ID+":"+key
	} else if key := query.Get("adapter"); key != "" {
		p, ok := adapterIconPath(rec, key)
		if !ok {
			http.NotFound(w, r)
			return
		}
		iconPath, ref = p, "plugin-adapter-icon:"+rec.ID+":"+key
	}
	if iconPath == "" || isHTTPURL(iconPath) || unsafePath(iconPath) {
		http.NotFound(w, r)
		return
	}
	raw, ok := m.store.file(r.Context(), rec.ID, rec.Version, iconPath)
	if !ok || len(raw) == 0 || m.iconRaster == nil {
		http.NotFound(w, r)
		return
	}
	data, ct, err := m.iconRaster.RasterizeIcon(
		r.Context(),
		ref+":"+digestOf(raw),
		raw,
		artwork.RasterOptions{Width: 128, Height: 128, Format: "png"},
	)
	if err != nil || len(data) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	// A browser must recheck owner access even after an authenticated load.
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

// Detail is the plugin drawer payload: overview, permissions, health, the
// privacy label and impact.
type Detail struct {
	Summary
	ConnectionEndpoint string                  `json:"connectionEndpoint,omitempty"`
	DurableQuota       *blobcache.DurableQuota `json:"durableQuota,omitempty"`
	Manifest           Manifest                `json:"manifest"`
	RuntimeLimits      *RuntimeLimits          `json:"runtimeLimits,omitempty"`
	// ListItems is how many titles one sync of each of its lists reads.
	ListItems   *ListItemsGrant `json:"listItems,omitempty"`
	Permissions struct {
		Lines              []string    `json:"lines"`
		Declared           Permissions `json:"declared"`
		Grants             Grants      `json:"grants"`
		NeedsViewers       bool        `json:"needsViewers"`
		NeedsFolders       bool        `json:"needsFolders"`
		NeedsOperatorHosts bool        `json:"needsOperatorHosts,omitempty"`
	} `json:"permissions"`
	HealthDetail Health `json:"healthDetail"`
	Privacy      struct {
		DeclaredHosts []string       `json:"declaredHosts"`
		ObservedHosts map[string]int `json:"observedHosts"`
		Undeclared    []string       `json:"undeclared,omitempty"`
	} `json:"privacy"`
	Impact struct {
		Calls       int   `json:"calls"`
		Errors      int   `json:"errors"`
		P50MS       int64 `json:"p50Ms"`
		P95MS       int64 `json:"p95Ms"`
		EgressBytes int64 `json:"egressBytes"`
		KVBytes     int64 `json:"kvBytes"`
		Items       int   `json:"items"`
		MaxItems    int   `json:"maxItems,omitempty"`
		Slow        int64 `json:"slow"`
		EventDrops  int64 `json:"eventDrops"`
		Restarts    int64 `json:"restarts"`
	} `json:"impact"`
	// AddedPermissions is set when an update is waiting and asks for more.
	AddedPermissions []string `json:"addedPermissions,omitempty"`
	// BlockedLocalHosts lists private-network hosts recently blocked for this plugin.
	BlockedLocalHosts []string `json:"blockedLocalHosts,omitempty"`
	// PendingOperatorHosts lists unapproved addresses from settings or recent requests
	// when the plugin declares "operator" in permissions.network.
	PendingOperatorHosts []string `json:"pendingOperatorHosts,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	httpjson.Write(w, status, v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string, fields []FieldError) {
	body := map[string]any{"error": map[string]any{"code": code, "message": msg}}
	if len(fields) > 0 {
		body["error"].(map[string]any)["fields"] = fields
	}
	writeJSON(w, status, body)
}

func (m *Manager) fail(w http.ResponseWriter, err error) {
	var ve *ValidationError
	var levelChange *libraryLevelChangeError
	var pie *PermissionIncreaseError
	var runtimeError *wasm.Error
	var input *CollectionInputError
	var versionErr *EtherVersionError
	switch {
	case errors.Is(err, operatorpolicy.ErrDisabled):
		operatorpolicy.DenyHTTP(w, err.Error())
	case errors.As(err, &input):
		writeErr(w, http.StatusBadRequest, "validation", input.Message, nil)
	case errors.As(err, &runtimeError) && runtimeError.Status == wasm.StatusInvalidInput:
		writeErr(w, http.StatusBadRequest, "validation", runtimeError.Message, nil)
	case errors.Is(err, ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found", "That plugin is not installed.", nil)
	case errors.As(err, &levelChange):
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{
			"code": "library_levels_changed", "message": "Some fields need attention.",
			"fields": levelChange.Fields, "confirmation": levelChange.confirmation,
		}})
	case errors.As(err, &ve):
		writeErr(w, http.StatusBadRequest, "validation", "Some fields need attention.", ve.Fields)
	case errors.As(err, &pie):
		fields := make([]FieldError, len(pie.Added))
		for i, a := range pie.Added {
			fields[i] = FieldError{"permissions", a}
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{
			"code": "permission_increase", "message": "This update asks for more access. Review it, then confirm.",
			"fields": fields, "confirmation": pie.confirmation,
		}})
	case errors.As(err, &versionErr):
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{
			"code": "plugin_needs_newer_ether", "message": versionErr.Error(), "minEther": versionErr.Minimum,
		}})
	case errors.Is(err, ErrNoUpdateSource):
		writeErr(w, http.StatusConflict, "no_update_source", "This plugin was installed from a file and the marketplace doesn't list it, so there's nothing to check for updates. Install a newer package file to update it.", nil)
	case errors.Is(err, ErrMarketplaceFileUpdate):
		writeErr(w, http.StatusConflict, "marketplace_file_update", err.Error(), nil)
	case errors.Is(err, ErrDigestMismatch):
		writeErr(w, http.StatusBadRequest, "digest_mismatch", "The downloaded package did not match its expected digest.", nil)
	case errors.Is(err, ErrRevoked):
		writeErr(w, http.StatusForbidden, "revoked", "This plugin has been revoked in the catalogue and cannot be enabled.", nil)
	case errors.Is(err, ErrPermissionDenied):
		writeErr(w, http.StatusForbidden, "permission_denied", "That access was not granted.", nil)
	case errors.Is(err, ErrBusy):
		w.Header().Set("Retry-After", "5")
		writeErr(w, http.StatusServiceUnavailable, "busy", "This plugin is busy right now. Try again shortly.", nil)
	case errors.Is(err, ErrNoRuntime):
		writeErr(w, http.StatusServiceUnavailable, "no_runtime", "This plugin cannot run yet because its runtime is not available.", nil)
	case errors.Is(err, ErrDisabled):
		writeErr(w, http.StatusConflict, "disabled", "This plugin is turned off.", nil)
	default:
		m.log.Warn("plugins api", "err", err)
		writeErr(w, http.StatusInternalServerError, "error", "Something went wrong. Details are in the server log.", nil)
	}
}

func decode(r *http.Request, v any) error {
	defer r.Body.Close() //nolint:errcheck
	return json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(v)
}

func (m *Manager) handleList(w http.ResponseWriter, r *http.Request) {
	recs, err := m.store.list(r.Context())
	if err != nil {
		m.fail(w, err)
		return
	}
	out := make([]Summary, 0, len(recs))
	for _, rec := range recs {
		h, _ := m.store.health(r.Context(), rec.ID)
		out = append(out, m.summary(r.Context(), rec, m.liveHealth(rec, h)))
	}
	writeJSON(w, http.StatusOK, map[string]any{"plugins": out})
}

func (m *Manager) handleGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rec, err := m.store.cachedRecord(r.Context(), id)
	if err != nil {
		m.fail(w, err)
		return
	}
	h, _ := m.store.health(r.Context(), id)
	h = m.liveHealth(rec, h)
	g, _ := m.store.grants(r.Context(), id)
	d := Detail{Summary: m.summary(r.Context(), rec, h), Manifest: m.localizedKindLibraries(r.Context(), id, rec.Manifest), RuntimeLimits: m.grantedRuntimeLimits(rec.Manifest), HealthDetail: h}
	m.mu.Lock()
	endpoint := m.connectionEndpoint
	m.mu.Unlock()
	if endpoint != nil {
		d.ConnectionEndpoint = endpoint(rec)
	}
	d.DurableQuota = m.grantedDurableQuota(rec.Manifest)
	d.Permissions.Lines, d.Permissions.NeedsViewers, d.Permissions.NeedsFolders = PermissionSheet(rec.Manifest)
	if rec.Manifest.Ether != nil {
		d.Permissions.Declared = rec.Manifest.Ether.Permissions
		d.Privacy.DeclaredHosts = slices.DeleteFunc(slices.Clone(d.Permissions.Declared.Network), func(entry string) bool {
			return strings.EqualFold(strings.TrimSpace(entry), OperatorNetworkEntry)
		})
	}
	d.Permissions.Grants = g
	d.Permissions.NeedsOperatorHosts = needsOperatorAddresses(rec.Manifest)
	d.BlockedLocalHosts = m.BlockedLocalHosts(id)
	if d.Permissions.NeedsOperatorHosts {
		// Privacy reports hostnames, like ObservedHosts. The original grants,
		// including any port restrictions, are returned in Permissions.Grants.
		for _, entry := range g.OperatorHosts {
			host := entry
			if name, _, err := net.SplitHostPort(entry); err == nil {
				host = name
			}
			if !strings.EqualFold(host, OperatorNetworkEntry) && !slices.Contains(d.Privacy.DeclaredHosts, host) {
				d.Privacy.DeclaredHosts = append(d.Privacy.DeclaredHosts, host)
			}
		}
		row, _ := m.store.requestSettings(r.Context(), id)
		d.PendingOperatorHosts = PendingOperatorHosts(rec.Manifest, g, row.Settings, row.Schema, m.BlockedOperatorHosts(id), false)
	}
	d.Privacy.ObservedHosts = h.Observed
	for host := range h.Observed {
		if !networkHostDeclaredOrGranted(rec.Manifest, g, host) {
			d.Privacy.Undeclared = append(d.Privacy.Undeclared, host)
		}
	}
	sort.Strings(d.Privacy.Undeclared)
	count, errs, p50, p95, _ := m.store.callStats(r.Context(), id)
	d.Impact.Calls, d.Impact.Errors, d.Impact.P50MS, d.Impact.P95MS = count, errs, p50, p95
	d.Impact.EgressBytes, d.Impact.Slow, d.Impact.EventDrops, d.Impact.Restarts = h.EgressBytes, h.Slow, h.Drops, h.Restarts
	d.Impact.KVBytes, _ = m.store.kvUsed(r.Context(), id)
	if fn := m.kindBackends().KindItemCount; fn != nil {
		d.Impact.Items, _ = fn(r.Context(), id)
	}
	d.Impact.MaxItems = m.grantedMaxItems(rec.Manifest, m.runtimeCeilings(id))
	d.ListItems = m.ListItemsGrant(id, rec.Manifest)
	if rec.UpdateVersion != "" && rec.updateManifest != "" {
		if next, err := ParseManifest([]byte(rec.updateManifest)); err == nil {
			d.AddedPermissions = PermissionDiff(rec.Manifest, next)
		}
	}
	writeJSON(w, http.StatusOK, d)
}

type installRequest struct {
	MarketplaceID          string                     `json:"marketplaceId,omitempty"`
	ReviewFingerprint      string                     `json:"reviewFingerprint,omitempty"`
	ID                     string                     `json:"id,omitempty"`
	Version                string                     `json:"version,omitempty"`
	SHA256                 string                     `json:"sha256,omitempty"`
	URL                    string                     `json:"url"`
	Kind                   string                     `json:"kind"`
	LAN                    bool                       `json:"lan"`
	Manifest               json.RawMessage            `json:"manifest,omitempty"`
	Files                  map[string]json.RawMessage `json:"files,omitempty"`
	Grants                 Grants                     `json:"grants"`
	Settings               map[string]any             `json:"settings,omitempty"`
	AutoUpdate             bool                       `json:"autoUpdate"`
	Shadow                 bool                       `json:"shadow"`
	AcceptAddedPermissions bool                       `json:"acceptAddedPermissions"`
	// ReplaceLibraries confirms rebuilding the libraries of kinds whose
	// shape changed (levels), which an update cannot do additively.
	ReplaceLibraries    bool   `json:"replaceLibraries"`
	RebuildConfirmation string `json:"rebuildConfirmation"`
}

func (req installRequest) source() Source {
	src := Source{Kind: req.Kind, ID: req.ID, MarketplaceID: req.MarketplaceID, Version: req.Version, SHA256: req.SHA256, URL: req.URL, LAN: req.LAN}
	if len(req.Manifest) > 0 {
		src.Kind = "studio"
		src.Manifest = req.Manifest
		src.Files = map[string][]byte{}
		for k, v := range req.Files {
			var s string
			if json.Unmarshal(v, &s) == nil {
				src.Files[k] = []byte(s)
			} else {
				src.Files[k] = v
			}
		}
	}
	return src
}

func (m *Manager) handlePreview(w http.ResponseWriter, r *http.Request) {
	var req installRequest
	// An uploaded .etherpkg arrives as the raw body.
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/octet-stream") ||
		strings.HasPrefix(r.Header.Get("Content-Type"), "application/zip") {
		b, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
		if err != nil {
			m.fail(w, err)
			return
		}
		p, err := m.PreviewInstall(r.Context(), Source{Kind: "pkg", Pkg: b})
		if err != nil {
			m.fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, p)
		return
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", "The request was not understood.", nil)
		return
	}
	p, err := m.PreviewInstall(r.Context(), req.source())
	if err != nil {
		m.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (m *Manager) handleInstall(w http.ResponseWriter, r *http.Request) {
	var src Source
	var opts InstallOptions
	var req installRequest
	requireReview := true
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<20)
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid", "The package could not be read.", nil)
			return
		}
		defer r.MultipartForm.RemoveAll()
		file, _, err := r.FormFile("package")
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid", "The package is missing.", nil)
			return
		}
		defer file.Close()
		b, err := io.ReadAll(file)
		if err != nil {
			m.fail(w, err)
			return
		}
		if err := json.Unmarshal([]byte(r.FormValue("options")), &req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid", "The request was not understood.", nil)
			return
		}
		src = Source{Kind: "pkg", Pkg: b}
		opts = InstallOptions{Grants: req.Grants, Settings: req.Settings, AutoUpdate: req.AutoUpdate, Shadow: req.Shadow, AcceptAddedPermissions: req.AcceptAddedPermissions, ReplaceLibraries: req.ReplaceLibraries, requireRebuildConfirmation: true, rebuildConfirmation: req.RebuildConfirmation}
	} else if strings.HasPrefix(r.Header.Get("Content-Type"), "application/octet-stream") ||
		strings.HasPrefix(r.Header.Get("Content-Type"), "application/zip") {
		b, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
		if err != nil {
			m.fail(w, err)
			return
		}
		// Command-line clients submit the exact package bytes without a preview.
		src = Source{Kind: "pkg", Pkg: b}
		requireReview = false
	} else {
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid", "The request was not understood.", nil)
			return
		}
		src = req.source()
		opts = InstallOptions{Grants: req.Grants, Settings: req.Settings, AutoUpdate: req.AutoUpdate, Shadow: req.Shadow, AcceptAddedPermissions: req.AcceptAddedPermissions, ReplaceLibraries: req.ReplaceLibraries, requireRebuildConfirmation: true, rebuildConfirmation: req.RebuildConfirmation}
	}
	if src.Kind == "catalogue" && !m.deps.OperatorPolicy.AdmitHTTP(w, operatorpolicy.Marketplace) {
		return
	}
	if requireReview && len(req.ReviewFingerprint) != 64 {
		writeErr(w, http.StatusConflict, "plugin_review_changed", InstallReviewMessage, nil)
		return
	}
	p, err := m.PreviewInstall(r.Context(), src)
	if err != nil {
		m.fail(w, err)
		return
	}
	if requireReview && req.ReviewFingerprint != p.ReviewFingerprint {
		writeErr(w, http.StatusConflict, "plugin_review_changed", InstallReviewMessage, nil)
		return
	}
	rec, err := m.Install(r.Context(), p, opts)
	if err != nil {
		m.fail(w, err)
		return
	}
	h, _ := m.store.health(r.Context(), rec.ID)
	writeJSON(w, http.StatusCreated, m.summary(r.Context(), rec, h))
}

func (m *Manager) handleGetAutoUpdate(w http.ResponseWriter, r *http.Request) {
	rec, err := m.store.cachedRecord(r.Context(), r.PathValue("id"))
	if err != nil {
		m.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"autoUpdate": rec.AutoUpdate})
}

func (m *Manager) handlePutAutoUpdate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AutoUpdate *bool `json:"autoUpdate"`
	}
	if err := decode(r, &body); err != nil || body.AutoUpdate == nil {
		writeErr(w, http.StatusBadRequest, "invalid", "The request was not understood.", nil)
		return
	}
	rec, err := m.store.record(r.Context(), r.PathValue("id"))
	if err != nil {
		m.fail(w, err)
		return
	}
	rec.AutoUpdate = *body.AutoUpdate
	if err := m.store.upsert(r.Context(), rec); err != nil {
		m.fail(w, err)
		return
	}
	m.broadcast(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"autoUpdate": rec.AutoUpdate})
}

// handlePutRoles switches an add-on's roles: {"off":["stream_source"]}.
func (m *Manager) handlePutRoles(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Off []Capability `json:"off"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", "The request was not understood.", nil)
		return
	}
	rec, err := m.SetRoles(r.Context(), r.PathValue("id"), body.Off)
	if err != nil {
		m.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec.RoleSettings())
}

// AddonPreview is what the console shows before adding a Stremio add-on:
// the add-on, the roles it can play, and whether that link is already
// installed (adding it again only switches roles on).
type AddonPreview struct {
	ID               string      `json:"id"`
	Name             string      `json:"name"`
	Description      string      `json:"description,omitempty"`
	Logo             string      `json:"logo,omitempty"`
	Version          string      `json:"version,omitempty"`
	Host             string      `json:"host"`
	Roles            []RoleState `json:"roles"`
	Catalogs         []AddonCat  `json:"catalogs,omitempty"`
	AlreadyInstalled bool        `json:"alreadyInstalled,omitempty"`
	ConfigureFirst   bool        `json:"configureFirst,omitempty"`
}

// AddonCat is one catalog an add-on lists, for pickers.
type AddonCat struct {
	Key  string `json:"key"`
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

func addonCats(man Manifest) []AddonCat {
	var out []AddonCat
	for _, c := range man.Catalogs {
		name := c.Name
		if name == "" {
			name = c.ID
		}
		out = append(out, AddonCat{Key: c.Key(), Type: c.Type, ID: c.ID, Name: name})
	}
	return out
}

// handleAddonPreview reads an add-on link without installing it:
// {"url": "...", "lan": true} when the owner enables local access.
func (m *Manager) handleAddonPreview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL string `json:"url"`
		LAN bool   `json:"lan"`
	}
	if err := decode(r, &body); err != nil || strings.TrimSpace(body.URL) == "" {
		writeErr(w, http.StatusBadRequest, "invalid", "Paste the plugin's install link.", nil)
		return
	}
	id, base, err := StremioInstallID(body.URL)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", "That is not a plugin install link. Paste the link its Stremio settings page gives you.", nil)
		return
	}
	out := AddonPreview{ID: id}
	if u, err := url.Parse(base); err == nil {
		out.Host = displayHost(u.Hostname())
	}
	if rec, err := m.Get(r.Context(), id); err == nil {
		out.AlreadyInstalled = true
		out.Name, out.Description, out.Logo, out.Version = rec.Name, rec.Manifest.Description, rec.Manifest.Logo, rec.Version
		out.Roles = rec.RoleSettings().Roles
		out.Catalogs = addonCats(rec.Manifest)
		writeJSON(w, http.StatusOK, out)
		return
	}
	p, err := m.PreviewInstall(r.Context(), Source{Kind: "url", URL: base, LAN: body.LAN, stremioOnly: true})
	if err != nil {
		m.failAddon(w, err)
		return
	}
	man := p.Manifest
	out.Name, out.Description, out.Logo, out.Version = man.Name, man.Description, man.Logo, man.Version
	out.ConfigureFirst = man.ConfigurationRequired()
	for _, c := range man.AddonRoles() {
		out.Roles = append(out.Roles, RoleState{Role: c, On: true})
	}
	out.Catalogs = addonCats(man)
	writeJSON(w, http.StatusOK, out)
}

// handleAddonInstall adds a Stremio add-on, or switches roles on for one
// already installed from the same link: {"url": "...", "roles": [...]}.
// An empty roles list switches every role the add-on offers on.
func (m *Manager) handleAddonInstall(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL   string       `json:"url"`
		Roles []Capability `json:"roles"`
		LAN   bool         `json:"lan"`
	}
	if err := decode(r, &body); err != nil || strings.TrimSpace(body.URL) == "" {
		writeErr(w, http.StatusBadRequest, "invalid", "Paste the plugin's install link.", nil)
		return
	}
	rec, err := m.InstallAddon(r.Context(), AddonInstall{Link: body.URL, Roles: body.Roles, LAN: body.LAN, Exclusive: len(body.Roles) > 0})
	if err != nil {
		m.failAddon(w, err)
		return
	}
	h, _ := m.store.health(r.Context(), rec.ID)
	writeJSON(w, http.StatusOK, m.summary(r.Context(), rec, h))
}

// failAddon reports an add-on link that could not be read in the owner's
// terms: the add-on is unreachable or did not answer with a manifest.
func (m *Manager) failAddon(w http.ResponseWriter, err error) {
	var ve *ValidationError
	if errors.As(err, &ve) || errors.Is(err, ErrNotFound) {
		m.fail(w, err)
		return
	}
	m.log.Info("add-on link not read", "err", err)
	writeErr(w, http.StatusBadGateway, "unreachable", "Ether couldn't read a plugin at that link. Check the link, and that the plugin is online and allows servers.", nil)
}

// RoleState is one role of an add-on for the console.
type RoleState struct {
	Role Capability `json:"role"`
	On   bool       `json:"on"`
}

func (m *Manager) handlePutSourceScope(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scope *string `json:"scope"`
	}
	if err := decode(r, &body); err != nil || body.Scope == nil {
		writeErr(w, http.StatusBadRequest, "invalid", "The request was not understood.", nil)
		return
	}
	rec, err := m.SetSourceScope(r.Context(), r.PathValue("id"), *body.Scope)
	if err != nil {
		m.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec.RoleSettings())
}

func (m *Manager) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	settings, schema, err := m.GetSettings(r.Context(), r.PathValue("id"))
	if err != nil {
		m.fail(w, err)
		return
	}
	rec, err := m.store.cachedRecord(r.Context(), r.PathValue("id"))
	if err != nil {
		m.fail(w, err)
		return
	}
	presence := rec.Manifest.IntegrationSettingPresence(settings)
	settings, schema = publicPluginSettings(rec.Manifest, settings, schema)
	if len(schema) == 0 {
		schema = json.RawMessage("{}")
	}
	// Field labels and hints use the plugin's own "$t:" strings.
	if walk := m.textResolver(r.Context(), r.PathValue("id"), r.URL.Query().Get("locale")); walk != nil {
		var node any
		if json.Unmarshal(schema, &node) == nil {
			if out, err := json.Marshal(walk(node)); err == nil {
				schema = out
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"settings": settings, "schema": schema, "integrationSettingPresence": presence})
}

func (m *Manager) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Settings map[string]any `json:"settings"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", "The request was not understood.", nil)
		return
	}
	fieldErrors, err := m.Configure(r.Context(), r.PathValue("id"), body.Settings)
	if err != nil {
		m.fail(w, err)
		return
	}
	if len(fieldErrors) > 0 {
		fields := make([]FieldError, 0, len(fieldErrors))
		for k, v := range fieldErrors {
			fields = append(fields, FieldError{k, v})
		}
		sort.Slice(fields, func(i, j int) bool { return fields[i].Field < fields[j].Field })
		writeErr(w, http.StatusBadRequest, "validation", "The plugin did not accept these settings.", fields)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "saved"})
}

func (m *Manager) handleOptions(w http.ResponseWriter, r *http.Request) {
	body, err := m.Options(r.Context(), r.PathValue("id"), r.PathValue("field"), map[string]string{"q": r.URL.Query().Get("q"), "locale": r.URL.Query().Get("locale")})
	if err != nil {
		m.fail(w, err)
		return
	}
	if len(body) == 0 {
		body = json.RawMessage("[]")
	}
	writeJSON(w, http.StatusOK, map[string]any{"options": body})
}

func (m *Manager) handleTest(w http.ResponseWriter, r *http.Request) {
	out, err := m.Test(r.Context(), r.PathValue("id"))
	if err != nil {
		m.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (m *Manager) handleEnable(w http.ResponseWriter, r *http.Request) {
	if err := m.SetEnabled(r.Context(), r.PathValue("id"), true); err != nil {
		m.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "enabled"})
}

func (m *Manager) handleDisable(w http.ResponseWriter, r *http.Request) {
	if err := m.SetEnabled(r.Context(), r.PathValue("id"), false); err != nil {
		m.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "disabled"})
}

func (m *Manager) handleGrants(w http.ResponseWriter, r *http.Request) {
	var g Grants
	if err := decode(r, &g); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", "The request was not understood.", nil)
		return
	}
	id := r.PathValue("id")
	if err := m.SetGrants(r.Context(), id, g); err != nil {
		m.fail(w, err)
		return
	}
	saved, _ := m.GrantsOf(r.Context(), id)
	writeJSON(w, http.StatusOK, map[string]any{"status": "saved", "grants": saved})
}

func (m *Manager) handleShadow(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Shadow bool `json:"shadow"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", "The request was not understood.", nil)
		return
	}
	if err := m.SetShadow(r.Context(), r.PathValue("id"), body.Shadow); err != nil {
		m.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"shadow": body.Shadow})
}

// ShadowReport lists what a shadow-mode plugin would have done.
func (m *Manager) handleShadowReport(w http.ResponseWriter, r *http.Request) {
	entries, err := m.Journal(r.Context(), r.PathValue("id"), 200, true)
	if err != nil {
		m.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "count": len(entries)})
}

// Journal returns a plugin's journal (liveOnly: applied and not undone;
// shadowOnly is handled by the caller through Journal).
func (m *Manager) Journal(ctx context.Context, id string, limit int, shadowOnly bool) ([]JournalEntry, error) {
	if _, err := m.store.cachedRecord(ctx, id); err != nil {
		return nil, err
	}
	entries, err := m.store.journalList(ctx, id, limit, false)
	if err != nil || !shadowOnly {
		return entries, err
	}
	out := entries[:0:0]
	for _, e := range entries {
		if e.Shadow {
			out = append(out, e)
		}
	}
	return out, nil
}

func limitOf(r *http.Request, def int) int {
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 1000 {
			return n
		}
	}
	return def
}

func (m *Manager) handleJournal(w http.ResponseWriter, r *http.Request) {
	entries, err := m.Journal(r.Context(), r.PathValue("id"), limitOf(r, 200), r.URL.Query().Get("shadow") == "1")
	if err != nil {
		m.fail(w, err)
		return
	}
	if entries == nil {
		entries = []JournalEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (m *Manager) handleUndo(w http.ResponseWriter, r *http.Request) {
	// ?since=<entry id> undoes back to that change; no value undoes all.
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	n, err := m.UndoSince(r.Context(), r.PathValue("id"), since)
	if err != nil {
		m.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"undone": n})
}

func (m *Manager) handleLogs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := m.store.cachedRecord(r.Context(), id); err != nil {
		m.fail(w, err)
		return
	}
	lines, err := m.store.logs(r.Context(), id, limitOf(r, LogsCap))
	if err != nil {
		m.fail(w, err)
		return
	}
	if lines == nil {
		lines = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"lines": lines})
}

func (m *Manager) handleCalls(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := m.store.cachedRecord(r.Context(), id); err != nil {
		m.fail(w, err)
		return
	}
	calls, err := m.store.calls(r.Context(), id, limitOf(r, CallsCap))
	if err != nil {
		m.fail(w, err)
		return
	}
	if calls == nil {
		calls = []CallRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"calls": calls})
}

func (m *Manager) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rec, err := m.store.record(ctx, r.PathValue("id"))
	if err != nil {
		m.fail(w, err)
		return
	}
	var cachedCatalogueAt *time.Time
	if rec.SourceKind != "studio" && (rec.SourceKind == "catalogue" || rec.SourceURL == "") {
		if err := m.deps.OperatorPolicy.Require(operatorpolicy.Marketplace); err != nil {
			m.fail(w, err)
			return
		}
		var refresh func(context.Context) (*time.Time, error)
		switch cat := m.getCatalogue().(type) {
		case interface {
			RefreshPluginSource(context.Context, Record) (*time.Time, error)
		}:
			refresh = func(ctx context.Context) (*time.Time, error) { return cat.RefreshPluginSource(ctx, rec) }
		case interface {
			RefreshForUpdateCheck(context.Context) (*time.Time, error)
		}:
			refresh = cat.RefreshForUpdateCheck
		}
		if refresh != nil {
			cachedCatalogueAt, err = refresh(ctx)
			if err != nil {
				m.log.Warn("plugin update check catalogue refresh failed", "err", err, "using_cache", cachedCatalogueAt != nil)
				if cachedCatalogueAt == nil {
					writeErr(w, http.StatusBadGateway, "refresh_failed", "Could not refresh the plugin marketplace to check for updates.", nil)
					return
				}
			}
			rec, err = m.store.record(ctx, rec.ID)
			if err != nil {
				m.fail(w, err)
				return
			}
		}
	}
	p, available, err := m.checkUpdate(ctx, rec)
	if err != nil {
		if cachedCatalogueAt != nil && (errors.Is(err, ErrNoUpdateSource) || errors.Is(err, ErrNotFound)) {
			writeErr(w, http.StatusConflict, "no_update_source", "Could not refresh the plugin marketplace. The cached index does not list an update source for this plugin.", nil)
			return
		}
		m.fail(w, err)
		return
	}
	applied := false
	if available && (rec.AutoUpdate || rec.Manifest.IsStremioOnly()) {
		if saved, err := m.store.record(ctx, rec.ID); err == nil {
			applied = saved.Version == p.Manifest.Version && saved.UpdateVersion == ""
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"updateAvailable": available, "version": p.Manifest.Version, "applied": applied,
		"addedPermissions":  p.AddedPermissions,
		"cachedCatalogueAt": cachedCatalogueAt,
	})
}

func (m *Manager) handleUpdate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AcceptAddedPermissions bool   `json:"acceptAddedPermissions"`
		ReplaceLibraries       bool   `json:"replaceLibraries"`
		RebuildConfirmation    string `json:"rebuildConfirmation"`
		PermissionConfirmation string `json:"permissionConfirmation"`
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	var pkgBytes []byte
	isFileUpload := false
	if ct == "multipart/form-data" {
		isFileUpload = true
		r.Body = http.MaxBytesReader(w, r.Body, 64<<20)
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid", "The package could not be read.", nil)
			return
		}
		defer r.MultipartForm.RemoveAll() //nolint:errcheck
		file, _, err := r.FormFile("package")
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid", "The package is missing.", nil)
			return
		}
		defer file.Close() //nolint:errcheck
		b, err := io.ReadAll(file)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid", "The package could not be read.", nil)
			return
		}
		pkgBytes = b
		if rawOpts := strings.TrimSpace(r.FormValue("options")); rawOpts != "" {
			if err := json.Unmarshal([]byte(rawOpts), &body); err != nil {
				writeErr(w, http.StatusBadRequest, "invalid", "The request was not understood.", nil)
				return
			}
		}
	} else if ct == "application/octet-stream" || ct == "application/zip" {
		isFileUpload = true
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<20))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid", "The package could not be read.", nil)
			return
		}
		pkgBytes = b
	} else {
		_ = decode(r, &body)
	}

	opts := InstallOptions{
		AcceptAddedPermissions:     body.AcceptAddedPermissions,
		ReplaceLibraries:           body.ReplaceLibraries,
		requireRebuildConfirmation: true,
		rebuildConfirmation:        body.RebuildConfirmation,
		permissionConfirmation:     body.PermissionConfirmation,
	}
	var (
		rec Record
		err error
	)
	if isFileUpload {
		rec, err = m.UpdateFromPackage(r.Context(), r.PathValue("id"), pkgBytes, opts)
	} else {
		rec, err = m.applyUpdate(r.Context(), r.PathValue("id"), opts)
	}
	if err != nil {
		m.fail(w, err)
		return
	}
	h, _ := m.store.health(r.Context(), rec.ID)
	writeJSON(w, http.StatusOK, m.summary(r.Context(), rec, h))
}

func (m *Manager) handleRollback(w http.ResponseWriter, r *http.Request) {
	rec, err := m.Rollback(r.Context(), r.PathValue("id"))
	if err != nil {
		m.fail(w, err)
		return
	}
	h, _ := m.store.health(r.Context(), rec.ID)
	writeJSON(w, http.StatusOK, m.summary(r.Context(), rec, h))
}

func (m *Manager) handleRemove(w http.ResponseWriter, r *http.Request) {
	undo := r.URL.Query().Get("undo") == "1"
	if err := m.Remove(r.Context(), r.PathValue("id"), undo); err != nil {
		m.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "removed"})
}

// handleView relays a plugin page request (SPEC §5.6): WS9j and WS10
// render the {spec,data} the plugin returns.
func (m *Manager) handleView(w http.ResponseWriter, r *http.Request) {
	id, page := r.PathValue("id"), r.PathValue("page")
	rec, err := m.store.cachedRecord(r.Context(), id)
	if err != nil {
		m.fail(w, err)
		return
	}
	route := ""
	managementPage := false
	if e := rec.Manifest.EffectiveEther(); e != nil {
		for _, p := range e.Contributes.Pages {
			if p.Key == page {
				route = p.Route
				managementPage = true
			}
		}
		if route == "" {
			for _, slot := range e.Contributes.Slots {
				if slot.Slot == "title.detail" {
					continue
				}
				if slot.Key == page {
					route = slot.Route
					break
				}
			}
		}
	}
	if route == "" {
		writeErr(w, http.StatusNotFound, "not_found", "That page does not exist.", nil)
		return
	}
	query := map[string]string{}
	for k := range r.URL.Query() {
		query[k] = r.URL.Query().Get(k)
	}
	resp, err := m.Call(r.Context(), id, Request{Method: "GET", Path: route, Query: query, Locale: query["locale"]})
	if err != nil {
		m.fail(w, err)
		return
	}
	if resp.Status >= 200 && resp.Status < 300 {
		var doc struct {
			Spec json.RawMessage `json:"spec"`
			Data json.RawMessage `json:"data"`
		}
		message := ""
		switch {
		case len(resp.Body) > 1<<20:
			message = "The plugin page is larger than 1 MiB."
		case json.Unmarshal(resp.Body, &doc) != nil:
			message = "Plugin returned an invalid view."
		default:
			view := viewspec.ValidatePlugin(doc.Spec)
			if view.BodyItemLimitExceeded {
				message = fmt.Sprintf("This page has more than %d items.", viewspec.MaxBodyItems)
			} else if !view.OK {
				message = "Plugin returned an invalid view."
			}
		}
		if message != "" {
			writeErr(w, http.StatusBadGateway, "invalid_view", message, nil)
			return
		}
	}
	if resp.Status >= 200 && resp.Status < 300 {
		if managementPage {
			m.QueueViewJob(id, resp.Body)
		}
		resp.Body = m.localizeView(r.Context(), id, query["locale"], resp.Body)
	}
	clean := m.store.redactKnown(r.Context(), id, string(resp.Body))
	if !json.Valid([]byte(clean)) {
		writeErr(w, http.StatusBadGateway, "invalid_view", "Plugin returned an invalid view.", nil)
		return
	}
	resp.Body = []byte(clean)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(resp.Status)
	_, _ = w.Write(resp.Body)
}

// ResolveTextFunc returns a "$t:key" -> localized string lookup backed by the
// plugin's shipped strings for locale (then its base language, then "en").
// Loading the strings once lets callers resolve many labels (such as a batch
// of kind projections or a view document) without repeated store reads.
// Returns nil when the plugin ships no strings.
func (m *Manager) ResolveTextFunc(ctx context.Context, id, locale string) func(string) (string, bool) {
	if m == nil {
		return nil
	}
	row, err := m.store.requestSettings(ctx, id)
	if err != nil || len(row.Strings) == 0 {
		return nil
	}
	return func(key string) (string, bool) {
		for _, loc := range []string{locale, strings.SplitN(locale, "-", 2)[0], "en"} {
			if loc == "" {
				continue
			}
			if s, ok := row.Strings[loc][key]; ok {
				return s, true
			}
		}
		return "", false
	}
}

// localizedKindLibraries returns man with owner-visible contributed labels
// (media kind library names/labels, live feed titles, and screen/section titles)
// resolved from the plugin's strings, so the console never shows "$t:" keys.
// The stored manifest is left untouched.
func (m *Manager) localizedKindLibraries(ctx context.Context, id string, man Manifest) Manifest {
	if man.Ether == nil {
		return man
	}
	c := man.Ether.Contributes
	if len(c.MediaKinds) == 0 && len(c.LiveFeeds) == 0 && len(c.Screens) == 0 {
		return man
	}
	resolve := m.ResolveTextFunc(ctx, id, "")
	if resolve == nil {
		return man
	}
	resolveField := func(field *string) {
		if key, ok := strings.CutPrefix(*field, "$t:"); ok {
			if text, found := resolve(key); found {
				*field = text
			}
		}
	}
	ether := *man.Ether
	if len(c.MediaKinds) > 0 {
		kinds := append([]MediaKindMeta(nil), c.MediaKinds...)
		for i := range kinds {
			resolveField(&kinds[i].Library.Name)
			resolveField(&kinds[i].Label)
		}
		ether.Contributes.MediaKinds = kinds
	}
	if len(c.LiveFeeds) > 0 {
		feeds := append([]LiveFeedMeta(nil), c.LiveFeeds...)
		for i := range feeds {
			resolveField(&feeds[i].Title)
		}
		ether.Contributes.LiveFeeds = feeds
	}
	if len(c.Screens) > 0 {
		screens := append([]ScreenMeta(nil), c.Screens...)
		for i := range screens {
			resolveField(&screens[i].Title)
		}
		ether.Contributes.Screens = screens
	}
	man.Ether = &ether
	return man
}

// textResolver returns a walker that replaces "$t:key" strings with the
// plugin's shipped text for locale (then its language, then English), or
// nil when the plugin ships no strings.
func (m *Manager) textResolver(ctx context.Context, id, locale string) func(any) any {
	resolve := m.ResolveTextFunc(ctx, id, locale)
	if resolve == nil {
		return nil
	}
	var walk func(any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case string:
			if key, ok := strings.CutPrefix(t, "$t:"); ok {
				if s, found := resolve(key); found {
					return s
				}
			}
		case map[string]any:
			for k, child := range t {
				t[k] = walk(child)
			}
		case []any:
			for i, child := range t {
				t[i] = walk(child)
			}
		}
		return v
	}
	return walk
}

// localizeView resolves "$t:key" references in a view's spec and title from
// the plugin's shipped strings, the way Studio's preview does. View data is
// plugin-supplied values and is left as sent.
func (m *Manager) localizeView(ctx context.Context, id, locale string, body []byte) []byte {
	walk := m.textResolver(ctx, id, locale)
	if walk == nil {
		return body
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return body
	}
	for _, field := range []string{"spec", "title"} {
		raw, ok := doc[field]
		if !ok {
			continue
		}
		var node any
		if json.Unmarshal(raw, &node) != nil {
			continue
		}
		if out, err := json.Marshal(walk(node)); err == nil {
			doc[field] = out
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return out
}

func (m *Manager) handleAction(w http.ResponseWriter, r *http.Request) {
	id, action := r.PathValue("id"), r.PathValue("action")
	body, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
	if err != nil {
		m.fail(w, err)
		return
	}
	if len(body) > 1<<20 {
		writeErr(w, http.StatusRequestEntityTooLarge, "too_large", "Action request is too large.", nil)
		return
	}
	resp, err := m.Call(r.Context(), id, Request{Method: "POST", Path: "/ether/action/" + action, Body: body, Locale: r.URL.Query().Get("locale")})
	if err != nil {
		m.fail(w, err)
		return
	}
	if resp.Status < 200 || resp.Status >= 300 {
		clean := m.store.redactKnown(r.Context(), id, string(resp.Body))
		if !json.Valid([]byte(clean)) {
			writeErr(w, http.StatusBadGateway, "invalid_action", "Plugin returned an invalid action.", nil)
			return
		}
		resp.Body = []byte(clean)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.Status)
		_, _ = w.Write(resp.Body)
		return
	}
	if _, err := m.startJob(id, resp.Body, nil, "", true, false); err != nil {
		m.fail(w, err)
		return
	}
	result, err := m.saveActionProposal(r.Context(), id, resp.Body)
	if err != nil {
		m.fail(w, err)
		return
	}
	clean := m.store.redactKnown(r.Context(), id, string(result))
	if !json.Valid([]byte(clean)) {
		writeErr(w, http.StatusBadGateway, "invalid_action", "Plugin returned an invalid action.", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write([]byte(clean))
}
