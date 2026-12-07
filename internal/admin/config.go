package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/tvdb"
)

// configSections maps URL section identities to JSON field names on Config.
// Account section names below select persisted fields, not frontend behavior.
var configSections = map[string]string{
	"vela":         "vela",
	"posters":      "posters",
	"plexservers":  "plexServers",
	"availability": "availability",
	"downloads":    "downloads",
	"extras":       "extras",
	"personalize":  "personalize",
	"markers":      "markers", "server": "server", "plex": "plex", "usenet": "usenet", "indexers": "indexers",
	"cache": "cache", "catalog": "catalog", "resolver": "resolver", "quality": "quality",
	"transcode": "transcode", "trakt": "trakt", "simkl": "simkl", "opensubtitles": "openSubtitles",
	"subtitles": "subtitles", "openSubtitles": "openSubtitles", "subdl": "subdl", "subsource": "subsource", "llm": "llm", "updates": "updates", "spike": "spike",
	"debrid": "debrid", "indexerSites": "indexerSites", "outbound": "outbound", "clients": "clients",
	"clientIdentity": "clientIdentity", "livetv": "liveTV", "mdblist": "mdblist", "remuxdb": "remuxdb",
}

func (h *Handler) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	cfg := h.deps.Config.Read()
	response := map[string]any{"config": effectiveRedacted(cfg)}
	// The default envelope can be echoed back to PUT /config.
	if r.URL.Query().Get("include") == "streamLimit" {
		response["streamLimit"] = map[string]int{
			"effective":         playback.ServerStreamLimit(cfg, 0),
			"usenetConnections": playback.PrimaryUsenetConnections(cfg),
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func (h *Handler) environmentLockedSettings() []string {
	paths := h.deps.Config.LockedSettings()
	if tmdb.EnvKey() != "" {
		paths = append(paths, "catalog.tmdbKey")
	}
	if tvdb.EnvKey() != "" {
		paths = append(paths, "catalog.tvdbKey")
	}
	if entries, _ := config.EnvTrustedProxies(); entries != nil {
		paths = append(paths, "server.trustedProxyCIDRs")
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

var errConfigValidation = errors.New("invalid configuration")

// saveConfig builds and validates the candidate against the same snapshot it
// replaces. Cluster conflict retries call prepare again with the latest state.
func (h *Handler) saveConfig(prepare func(config.Config) (config.Config, []FieldError, error), plexFields map[string]json.RawMessage, requestPlex *config.Plex, bumpPosters func(config.Config, config.Config) bool, sections ...string) ([]FieldError, error) {
	var errs []FieldError
	var prevCatalog, nextCatalog config.Catalog
	err := h.persistConfig(func(c *config.Config) error {
		prev := *c
		next, prepareErrs, err := prepare(prev)
		if err != nil {
			return err
		}
		next.ArrIntegrations = prev.ArrIntegrations // Saved only through the integrations API.
		if envErrs := h.validateEnvironmentLocks(next, prev); len(envErrs) > 0 {
			errs = envErrs
		} else {
			errs = labelConfigItems(next, prepareErrs)
		}
		if len(errs) == 0 {
			scope := sections
			if len(sections) == 0 {
				// The wizard and older consoles send a full document even
				// when they edit only part of it.
				scope = ChangedConfigSections(prev, next)
			}
			if slices.Contains(scope, "quality") {
				config.AssignRuleIDs(&next.Quality)
			}
			scope = configValidationScope(next, scope)
			errs = ValidateConfigSections(next, scope)
			errs = append(errs, validateNewSourceIDs(prev, next, scope)...)
			if h.deps.ValidateExtra != nil {
				errs = append(errs, h.deps.ValidateExtra(next, scope)...)
			}
			errs = labelConfigItems(next, errs)
		}
		if len(errs) > 0 {
			return errConfigValidation
		}
		rollPosters := bumpPosters(next, prev)
		keepMachine, keepClient := c.Server.MachineIdentifier, c.Plex.ClientIdentifier
		livePlex := c.Plex
		oldPlex := livePlex
		if requestPlex != nil {
			oldPlex = *requestPlex
		}
		// An omitted field or a redacted token represents no identity edit.
		// Unchanged snapshot values also must not undo a concurrent claim.
		next.Plex.ClaimedFromEnvironment = livePlex.ClaimedFromEnvironment
		_, claimProvided := plexFields["claimed"]
		if !claimProvided {
			next.Plex.Claimed = livePlex.Claimed
		}
		if !next.Plex.Claimed {
			next.Plex.ClaimedFromEnvironment = false
		}
		// Older unclaimed documents contain empty identity values. Treat those
		// as stale when they omit claimed and a claim now exists; explicit
		// unclaim or a new nonempty account value remains an owner edit.
		staleEmptyIdentity := !claimProvided && livePlex.Claimed && next.Plex.Token == ""
		if raw, ok := plexFields["token"]; !ok || isRedactedJSON(raw) || staleEmptyIdentity || next.Plex.Token == oldPlex.Token {
			next.Plex.Token = livePlex.Token
		}
		if _, ok := plexFields["ownerplexid"]; !ok || (staleEmptyIdentity && next.Plex.OwnerPlexID == 0) || next.Plex.OwnerPlexID == oldPlex.OwnerPlexID {
			next.Plex.OwnerPlexID = livePlex.OwnerPlexID
		}
		if _, ok := plexFields["ownerusername"]; !ok || (staleEmptyIdentity && next.Plex.OwnerUsername == "") || next.Plex.OwnerUsername == oldPlex.OwnerUsername {
			next.Plex.OwnerUsername = livePlex.OwnerUsername
		}
		// The database is node-local and chosen at startup (config file or
		// ETHER_DATABASE_URL); the admin API shows it redacted, never edits it.
		keepDatabase := c.Database
		next.Server.PortExplicit = c.Server.PortExplicit || next.Server.Port != c.Server.Port
		// Setup completion gates tokenless local-network access
		// (requireAuth) and changes only through /api/setup/complete: a
		// config document loaded before setup finished must not clear it.
		keepSetup := c.SetupComplete
		keepExtrasMigrated := c.Extras.DefaultOnMigrated
		keepMigratedRules := c.Quality.MigratedRules
		keepPosterGen := c.Posters.Generation
		keepLLMOwnerConfigured := c.LLM.OwnerConfigured
		keepLLMDefaultApplied := c.LLM.DefaultApplied
		preserveQualityMigration(&next.Quality, c.Quality)
		*c = next
		c.Database = keepDatabase
		c.SetupComplete = keepSetup
		c.Extras.DefaultOnMigrated = keepExtrasMigrated || c.Extras.DefaultOnMigrated
		c.LLM.OwnerConfigured = keepLLMOwnerConfigured || c.LLM.OwnerConfigured
		c.LLM.DefaultApplied = keepLLMDefaultApplied || c.LLM.DefaultApplied
		c.LLM.BuiltIn = false
		if keepMigratedRules > c.Quality.MigratedRules {
			c.Quality.MigratedRules = keepMigratedRules
		}
		if rollPosters {
			c.Posters.Generation = keepPosterGen + 1
		} else {
			c.Posters.Generation = keepPosterGen
		}
		if keepMachine != "" {
			c.Server.MachineIdentifier = keepMachine
		}
		if keepClient != "" {
			c.Plex.ClientIdentifier = keepClient
		}
		prevCatalog, nextCatalog = prev.Catalog, next.Catalog
		return nil
	})
	var lock *config.OperatorLockError
	if errors.As(err, &lock) {
		message := lock.Error()
		if env := h.deps.Config.EnvironmentLock(lock.Path); env != "" {
			message = "set by environment (" + env + ")"

		}
		return []FieldError{{Field: lock.Path, Message: message}}, nil
	}
	var sourceLock *config.SourceFileLockError
	if errors.As(err, &sourceLock) {
		return []FieldError{{Field: sourceLock.Section, Message: sourceLock.Error()}}, nil
	}
	var debridPolicy *config.DebridKindPolicyError
	if errors.As(err, &debridPolicy) {
		return []FieldError{{Field: debridPolicy.Field(), Message: debridPolicy.Error()}}, nil
	}
	if errors.Is(err, errConfigValidation) {
		return errs, nil
	}
	if err != nil {
		return nil, err
	}
	if h.deps.CatalogBarsChanged != nil &&
		(prevCatalog.MinPopularity != nextCatalog.MinPopularity || prevCatalog.MinVotes != nextCatalog.MinVotes) {
		h.deps.CatalogBarsChanged(prevCatalog, nextCatalog)
	}
	return nil, nil
}

// ChangedConfigSections returns the persisted JSON sections modified by an edit.
func ChangedConfigSections(prev, next config.Config) []string {
	before, after := reflect.ValueOf(prev), reflect.ValueOf(next)
	typ := after.Type()
	changed := make([]string, 0, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" && !reflect.DeepEqual(before.Field(i).Interface(), after.Field(i).Interface()) {
			changed = append(changed, name)
		}
	}
	return changed
}

func (h *Handler) validateEnvironmentLocks(next, prev config.Config) []FieldError {
	var errs []FieldError
	if h.deps.ProxyAuth != nil && next.Server.AllowRemoteConsole != prev.Server.AllowRemoteConsole {
		errs = append(errs, FieldError{Field: "server.allowRemoteConsole", Message: "managed by reverse proxy authentication"})
	}
	if tmdb.EnvKey() != "" && next.Catalog.TMDBKey != prev.Catalog.TMDBKey {
		errs = append(errs, FieldError{Field: "catalog.tmdbKey", Message: "set by environment (" + tmdb.APIKeyEnv + ")"})
	}
	if tvdb.EnvKey() != "" && next.Catalog.TVDBKey != prev.Catalog.TVDBKey {
		errs = append(errs, FieldError{Field: "catalog.tvdbKey", Message: "set by environment (" + tvdb.APIKeyEnv + ")"})
	}
	if tvdb.EnvKey() != "" && next.Catalog.TVDBDisabled != prev.Catalog.TVDBDisabled {
		errs = append(errs, FieldError{Field: "catalog.tvdbDisabled", Message: "set by environment (" + tvdb.APIKeyEnv + ")"})
	}
	if env, _ := config.EnvTrustedProxies(); env != nil && !slices.Equal(next.Server.TrustedProxyCIDRs, prev.Server.TrustedProxyCIDRs) {
		errs = append(errs, FieldError{Field: "server.trustedProxyCIDRs", Message: "set by environment (" + config.TrustedProxiesEnv + ")"})
	}
	if config.EnvPublicURLSet() {
		// ETHER_PUBLIC_URL replaces the saved Plex address settings, so
		// none of them may change while it is set.
		lock := "set by environment (" + config.PublicURLEnv + ")"
		if !slices.Equal(next.Plex.CustomURLs, prev.Plex.CustomURLs) {
			errs = append(errs, FieldError{Field: "plex.customUrls", Message: lock})
		}
		if next.Plex.RemoteAccess != prev.Plex.RemoteAccess {
			errs = append(errs, FieldError{Field: "plex.remoteAccess", Message: lock})
		}
		if next.Plex.UseUPnP != prev.Plex.UseUPnP {
			errs = append(errs, FieldError{Field: "plex.useUpnp", Message: lock})
		}
		if next.Plex.PublicHost != prev.Plex.PublicHost {
			errs = append(errs, FieldError{Field: "plex.publicHost", Message: lock})
		}
		if next.Plex.PublicPort != prev.Plex.PublicPort {
			errs = append(errs, FieldError{Field: "plex.publicPort", Message: lock})
		}
	}
	if _, set := config.EnvReleaseHealthHubURL(); set && next.Usenet.ReleaseHealth.HubURL != prev.Usenet.ReleaseHealth.HubURL {
		errs = append(errs, FieldError{Field: "usenet.releaseHealth.hubUrl", Message: "set by environment (" + config.ReleaseHealthHubURLEnv + ")"})
	}
	for _, item := range []struct {
		path    string
		changed bool
	}{
		{"outbound.enabled", next.Outbound.Enabled != prev.Outbound.Enabled},
		{"outbound.preset", next.Outbound.Preset != prev.Outbound.Preset},
		{"outbound.url", next.Outbound.URL != prev.Outbound.URL},
		{"outbound.username", next.Outbound.Username != prev.Outbound.Username},
		{"outbound.password", next.Outbound.Password != prev.Outbound.Password && strings.TrimSpace(next.Outbound.URL) == strings.TrimSpace(prev.Outbound.URL)},
		{"outbound.indexers", next.Outbound.Indexers != prev.Outbound.Indexers},
		{"outbound.stremio", next.Outbound.Stremio != prev.Outbound.Stremio},
		{"outbound.liveTV", next.Outbound.LiveTV != prev.Outbound.LiveTV},
		{"outbound.debrid", next.Outbound.Debrid != prev.Outbound.Debrid},
		{"outbound.usenet", next.Outbound.Usenet != prev.Outbound.Usenet},
		{"outbound.metadata", next.Outbound.Metadata != prev.Outbound.Metadata},
		{"outbound.extras", next.Outbound.Extras != prev.Outbound.Extras},
		{"outbound.plextv", next.Outbound.PlexTV != prev.Outbound.PlexTV},
	} {
		if !item.changed {
			continue
		}
		if env := h.deps.Config.EnvironmentLock(item.path); env != "" {
			errs = append(errs, FieldError{Field: item.path, Message: "set by environment (" + env + ")"})
		}
	}
	return errs
}

func (h *Handler) persistConfig(edit func(*config.Config) error) error {
	if err := h.deps.Config.Update(edit); err != nil {
		return err
	}
	h.log.Info("admin: config updated")
	return nil
}

// Provenance and the notice timestamp belong to the migration. Only the
// dismissal can be changed by a config write.
func preserveQualityMigration(next *config.Quality, current config.Quality) {
	origins := make(map[string]*config.QualityRuleOrigin)
	for _, rule := range current.Rules {
		if rule.From != nil {
			origins[rule.ID] = rule.From
		}
	}
	for i := range next.Rules {
		next.Rules[i].From = origins[next.Rules[i].ID]
	}
	requested := next.MigrationNote
	next.MigrationNote = nil
	if current.MigrationNote != nil {
		note := *current.MigrationNote
		if requested != nil && requested.At.Equal(note.At) && requested.Dismissed {
			note.Dismissed = true
		}
		next.MigrationNote = &note
		next.RulesMigrationNote = !note.Dismissed
	}
}

func postersEqual(a, b config.Posters) bool {
	if (a.OwnerEnabled == nil) != (b.OwnerEnabled == nil) {
		return false
	}
	if a.OwnerEnabled != nil && *a.OwnerEnabled != *b.OwnerEnabled {
		return false
	}
	a.OwnerEnabled, b.OwnerEnabled = nil, nil
	a.Generation, b.Generation = 0, 0
	return a == b
}

func (h *Handler) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	// Distinguish explicit identity edits from values echoed by a request
	// that was already in flight when another operation claimed the server.
	requestPlex := h.deps.Config.Read().Plex
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil || len(body) > maxBodyBytes || len(body) == 0 {
		writeError(w, http.StatusBadRequest, "bad_json", "could not read request body")
		return
	}
	var submitted config.Config
	document := body
	if err := strictDecode(body, &submitted); err != nil {
		// Accept the {"config": {...}} envelope the GET returns.
		var env struct {
			Config config.Config `json:"config"`
		}
		if err2 := strictDecode(body, &env); err2 != nil {
			writeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		document = nil
	}
	// A full document may come from an older client that does not know the
	// claim field. Only an explicit false is an instruction to unclaim.
	if err := rejectDuplicateKeys(body, "config", "plex"); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(body, &fields)
	for key, envelope := range fields {
		if strings.EqualFold(key, "config") {
			if err := rejectDuplicateKeys(envelope, "plex"); err != nil {
				writeError(w, http.StatusBadRequest, "bad_json", err.Error())
				return
			}
			document = envelope
			fields = nil
			_ = json.Unmarshal(envelope, &fields)
			break
		}
	}
	var plexRaw json.RawMessage
	hasPlex := false
	for key, value := range fields {
		if strings.EqualFold(key, "plex") {
			if hasPlex {
				writeError(w, http.StatusBadRequest, "bad_json", "duplicate plex field")
				return
			}
			plexRaw, hasPlex = value, true
		}
	}
	present := false
	if hasPlex {
		var err error
		present, err = validatePlexClaimInput(plexRaw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
	}
	hasCache, hasPlexServers, hasLLM, hasOutboundRules := false, false, false, false
	for field, raw := range fields {
		if strings.EqualFold(field, "outbound") {
			var section map[string]json.RawMessage
			_ = json.Unmarshal(raw, &section)
			for key := range section {
				hasOutboundRules = hasOutboundRules || strings.EqualFold(key, "rules")
			}
		}
	}
	for field := range fields {
		hasCache = hasCache || strings.EqualFold(field, "cache")
		hasPlexServers = hasPlexServers || strings.EqualFold(field, "plexServers")
		hasLLM = hasLLM || strings.EqualFold(field, "llm")
	}
	errs, err := h.saveConfig(func(prev config.Config) (config.Config, []FieldError, error) {
		var candidate config.Config
		if len(document) != 0 {
			if err := json.Unmarshal(document, &candidate); err != nil {
				return config.Config{}, nil, err
			}
		}
		if !hasPlexServers {
			candidate.PlexServers = prev.PlexServers
		}
		if !present {
			candidate.Plex.Claimed = prev.Plex.Claimed
		}
		if !hasOutboundRules {
			candidate.Outbound.Rules = prev.Outbound.Rules
		}
		candidate, errs := UnredactConfig(candidate, prev)
		if !hasLLM && prev.LLM.UsingBuiltIn() {
			candidate.LLM = prev.LLM
		} else {
			candidate.LLM = reconcileLLMWrite(prev.LLM, candidate.LLM, false)
		}
		candidate.Availability.ApplyMode()
		// GET returns effective cache settings. An omitted cache policy
		// preserves the node-local and shared policies at commit time.
		if hasCache {
			candidate.SetCachePolicy(candidate.Cache)
		} else {
			candidate.Cache, candidate.SharedCache = prev.Cache, prev.SharedCache
		}
		return candidate, errs, nil
	}, identityFields(plexRaw), &requestPlex, func(next, prev config.Config) bool {
		return !postersEqual(next.Posters, prev.Posters)
	})
	switch {
	case err != nil:
		h.log.Error("admin: save config", "err", err)
		writeError(w, http.StatusInternalServerError, "save_failed", "could not save configuration")
	case len(errs) > 0:
		writeValidationError(w, errs)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"config": effectiveRedacted(h.deps.Config.Read())})
	}
}

// strictDecode decodes one JSON document rejecting unknown fields.
func strictDecode(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.More() {
		return errBadJSON
	}
	return nil
}

func (h *Handler) handleGetSection(w http.ResponseWriter, r *http.Request) {
	field, ok := configSections[r.PathValue("section")]
	if !ok {
		writeError(w, http.StatusNotFound, "unknown_section", "no such config section")
		return
	}
	cfg := h.deps.Config.Read()
	raw, err := json.Marshal(effectiveRedacted(cfg))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not encode config")
		return
	}
	var all map[string]json.RawMessage
	_ = json.Unmarshal(raw, &all)
	out := map[string]any{"section": field, "value": json.RawMessage(all[field])}
	scope := configValidationScope(cfg, []string{field})
	if warnings := h.savedConfigWarnings(cfg, scope); len(warnings) > 0 {
		out["warnings"] = warnings
	}
	if field == "clientIdentity" {
		out["defaultUserAgent"] = config.DefaultUserAgent()
	}
	if field == "usenet" {
		out["environment"] = h.releaseHealthEnvironment()
	}
	writeJSON(w, http.StatusOK, out)
}

// handlePutSection replaces (PUT) or patches (PATCH) one section. Both
// verbs decode the body onto the current section value, so omitted fields
// keep their stored values — a full replace is achieved by sending every
// field, a patch by sending only the changed ones.
func (h *Handler) handlePutSection(w http.ResponseWriter, r *http.Request) {
	field, ok := configSections[r.PathValue("section")]
	if !ok {
		writeError(w, http.StatusNotFound, "unknown_section", "no such config section")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil || len(body) > maxBodyBytes {
		writeError(w, http.StatusBadRequest, "bad_json", "could not read request body")
		return
	}
	// Reject ambiguous envelope keys before decoding into a map.
	if err := rejectDuplicateKeys(body, "value"); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	// Accept {"value": {...}} envelope too.
	var probe map[string]json.RawMessage
	if json.Unmarshal(body, &probe) == nil {
		if v, has := probe["value"]; has && len(probe) == 1 {
			body = v
		}
	}
	if field == "plex" {
		if _, err := validatePlexClaimInput(body); err != nil {
			writeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
	}
	var identity map[string]json.RawMessage
	if field == "plex" {
		identity = identityFields(body)
		// The account action changes only the claim bit. The registrar
		// observes this transition and releases the device from plex.tv.
		var patch map[string]json.RawMessage
		if json.Unmarshal(body, &patch) == nil && len(patch) == 1 && string(patch["claimed"]) == "false" {
			h.signOutPlex(w)
			return
		}
	}
	var badSection *configSectionInputError
	errs, err := h.saveConfig(func(prev config.Config) (config.Config, []FieldError, error) {
		next, fieldErrors, err := mergeConfigSection(prev, field, body)
		badSection = nil
		errors.As(err, &badSection)
		return next, fieldErrors, err
	}, identity, nil, func(_, _ config.Config) bool { return field == "posters" }, field)
	switch {
	case badSection != nil:
		writeError(w, http.StatusBadRequest, "bad_json", badSection.Error())
	case err != nil:
		h.log.Error("admin: save config section", "section", field, "err", err)
		writeError(w, http.StatusInternalServerError, "save_failed", "could not save configuration")
	case len(errs) > 0:
		writeValidationError(w, errs)
	default:
		raw, _ := json.Marshal(effectiveRedacted(h.deps.Config.Read()))
		var out map[string]json.RawMessage
		_ = json.Unmarshal(raw, &out)
		writeJSON(w, http.StatusOK, map[string]any{"section": field, "value": json.RawMessage(out[field])})
	}
}

func (h *Handler) signOutPlex(w http.ResponseWriter) {
	if err := h.persistConfig(func(c *config.Config) error {
		c.Plex.Claimed = false
		c.Plex.ClaimedFromEnvironment = false
		return nil
	}); err != nil {
		h.log.Error("admin: sign out of Plex", "err", err)
		writeError(w, http.StatusInternalServerError, "save_failed", "could not save configuration")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"section": "plex", "value": effectiveRedacted(h.deps.Config.Read()).Plex})
}

type configSectionInputError struct{ error }

func mergeConfigSection(prev config.Config, field string, body []byte) (config.Config, []FieldError, error) {
	// Merge onto the redacted config: a stored secret the patch leaves out
	// then comes back as a placeholder and is restored only if still bound
	// to its destination (UnredactConfig), so a patch that repoints an
	// endpoint cannot carry the old secret along by omitting it.
	prevRaw, err := json.Marshal(effectiveRedacted(prev))
	if err != nil {
		return config.Config{}, nil, err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(prevRaw, &all); err != nil {
		return config.Config{}, nil, err
	}
	merged, err := mergeSection(all[field], body)
	if err != nil {
		return config.Config{}, nil, &configSectionInputError{err}
	}
	if field == "quality" {
		merged = mergeQualitySync(all[field], merged)
	}
	all[field] = merged
	mergedAll, _ := json.Marshal(all)
	var next config.Config
	if err := json.Unmarshal(mergedAll, &next); err != nil {
		return config.Config{}, nil, &configSectionInputError{fmt.Errorf("section value does not match the config schema: %w", err)}
	}
	if field == "usenet" {
		var edit struct {
			ReleaseHealth json.RawMessage `json:"releaseHealth"`
		}
		if err := json.Unmarshal(body, &edit); err != nil {
			return config.Config{}, nil, &configSectionInputError{err}
		}
		if len(edit.ReleaseHealth) > 0 && !bytes.Equal(edit.ReleaseHealth, []byte("null")) {
			// Preserve omitted settings while allowing explicit false and empty values.
			previous, err := json.Marshal(prev.Usenet.ReleaseHealth)
			if err != nil {
				return config.Config{}, nil, err
			}
			mergedHealth, err := mergeSection(previous, edit.ReleaseHealth)
			if err != nil {
				return config.Config{}, nil, &configSectionInputError{err}
			}
			var health config.ReleaseHealth
			if err := json.Unmarshal(mergedHealth, &health); err != nil {
				return config.Config{}, nil, &configSectionInputError{err}
			}
			next.Usenet.ReleaseHealth = health
		}
	}
	if field == "catalog" {
		var edit struct {
			Key      string `json:"tmdbKey"`
			Disabled *bool  `json:"tmdbDisabled"`
		}
		// A newly submitted key enables TMDB unless the same edit turns it off.
		if tmdb.EnvKey() == "" && json.Unmarshal(body, &edit) == nil && edit.Disabled == nil && strings.TrimSpace(edit.Key) != "" && !isRedacted(edit.Key) {
			next.Catalog.TMDBDisabled = false
		}
	}
	next, perrs := UnredactConfig(next, prev)
	if len(perrs) > 0 {
		return config.Config{}, perrs, nil
	}
	if field == "llm" {
		next.LLM = reconcileLLMWrite(prev.LLM, next.LLM, true)
	}
	if field == "availability" {
		next.Availability.ApplyMode()
	}
	if field == "cache" {
		next.SetCachePolicy(next.Cache)
	} else {
		next.Cache, next.SharedCache = prev.Cache, prev.SharedCache
	}
	return next, nil, nil
}

// Reject null and duplicate spellings: JSON null decoded into a bool would
// otherwise silently become false and release the device.
func validatePlexClaimInput(raw json.RawMessage) (bool, error) {
	if err := rejectDuplicateKeys(raw, "claimed"); err != nil {
		return false, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return false, errors.New("plex configuration must be an object")
	}
	seen := false
	for key, value := range fields {
		if !strings.EqualFold(key, "claimed") {
			continue
		}
		if key != "claimed" {
			return false, errors.New("plex claimed field must use canonical spelling")
		}
		if seen {
			return false, errors.New("duplicate plex claimed field")
		}
		seen = true
		if string(bytes.TrimSpace(value)) != "true" && string(bytes.TrimSpace(value)) != "false" {
			return false, errors.New("plex claimed must be a boolean")
		}
	}
	return seen, nil
}

// rejectDuplicateKeys inspects object members before map decoding loses duplicates.
func rejectDuplicateKeys(raw []byte, keys ...string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil
	} // schema validation handles non-objects
	seen := map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := t.(string)
		if !ok {
			return errBadJSON
		}
		for _, target := range keys {
			if strings.EqualFold(key, target) {
				if seen[target] {
					return errors.New("duplicate " + target + " field")
				}
				seen[target] = true
			}
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
}

func identityFields(raw []byte) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	out := make(map[string]json.RawMessage, len(fields))
	for k, v := range fields {
		out[strings.ToLower(k)] = v
	}
	return out
}

func isRedactedJSON(raw json.RawMessage) bool {
	var value string
	return json.Unmarshal(raw, &value) == nil && isRedacted(value)
}

// mergeSection overlays patch onto current: for objects the patch keys win
// with unspecified keys preserved; arrays/scalars are replaced wholesale.
func mergeSection(current, patch json.RawMessage) (json.RawMessage, error) {
	var curObj, patchObj map[string]json.RawMessage
	if json.Unmarshal(patch, &patchObj) != nil || json.Unmarshal(current, &curObj) != nil {
		// Not both objects: replace (validates on decode into Config).
		var probe any
		if err := json.Unmarshal(patch, &probe); err != nil {
			return nil, err
		}
		return patch, nil
	}
	for k, v := range patchObj {
		curObj[k] = v
	}
	return json.Marshal(curObj)
}

// mergeQualitySync keeps server-owned run state when a settings form patches
// only enabled/interval. mergeSection is shallow, so without this a sync
// form save would erase lastRun/lastError and make the next check due.
func mergeQualitySync(current, merged json.RawMessage) json.RawMessage {
	var cur, next map[string]json.RawMessage
	if json.Unmarshal(current, &cur) != nil || json.Unmarshal(merged, &next) != nil {
		return merged
	}
	curSync, curOK := cur["sync"]
	nextSync, nextOK := next["sync"]
	if !curOK || !nextOK {
		return merged
	}
	var cs, ns map[string]json.RawMessage
	if json.Unmarshal(curSync, &cs) != nil || json.Unmarshal(nextSync, &ns) != nil {
		return merged
	}
	// Run state belongs to the server even when a stale form sends it back.
	for _, k := range []string{"lastRun", "lastError"} {
		if v, ok := cs[k]; ok {
			ns[k] = v
		} else {
			delete(ns, k)
		}
	}
	for k, v := range cs {
		if _, ok := ns[k]; !ok {
			ns[k] = v
		}
	}
	if b, err := json.Marshal(ns); err == nil {
		next["sync"] = b
	}
	if b, err := json.Marshal(next); err == nil {
		return b
	}
	return merged
}

func effectiveRedacted(c config.Config) config.Config {
	c.Cache = c.EffectiveCache()
	out := RedactConfig(c)
	out.LLM.OwnerConfigured = false
	out.LLM.DefaultApplied = false
	out.LLM.BuiltIn = false
	if c.LLM.UsingBuiltIn() {
		out.LLM.Enabled = true
		out.LLM.BuiltIn = true
	}
	return out
}

// reconcileLLMWrite keeps server-owned built-in AI state accurate across full
// and section config writes. Echoing the built-in representation unchanged
// (including while editing only speech-to-text) keeps the environment default
// active; disabling, changing or clearing chat settings marks OwnerConfigured
// permanently.
func reconcileLLMWrite(prev, next config.LLM, llmSectionWrite bool) config.LLM {
	next.BuiltIn = false
	next.DefaultApplied = prev.DefaultApplied
	next.OwnerConfigured = prev.OwnerConfigured

	hasChatFields := strings.TrimSpace(next.Provider) != "" ||
		strings.TrimSpace(next.BaseURL) != "" ||
		strings.TrimSpace(next.APIKey) != "" ||
		strings.TrimSpace(next.Model) != ""

	if prev.UsingBuiltIn() {
		if next.Enabled && !hasChatFields {
			next.Enabled = false
			return next
		}
		next.OwnerConfigured = true
		return next
	}

	if config.IntegrationEnvironmentSet("llm.apiKey") && next.APIKey == prev.APIKey &&
		next.Enabled == prev.Enabled && next.Provider == prev.Provider &&
		next.BaseURL == prev.BaseURL && next.Model == prev.Model {
		return next
	}
	if next.Enabled || hasChatFields ||
		next.Enabled != prev.Enabled ||
		next.Provider != prev.Provider ||
		next.BaseURL != prev.BaseURL ||
		next.APIKey != prev.APIKey ||
		next.Model != prev.Model {
		next.OwnerConfigured = true
	} else if llmSectionWrite && !prev.LockedOff() {
		speechChanged := next.SpeechBaseURL != prev.SpeechBaseURL ||
			next.SpeechAPIKey != prev.SpeechAPIKey ||
			next.SpeechModel != prev.SpeechModel
		if !speechChanged {
			next.OwnerConfigured = true
		}
	}
	return next
}

func (h *Handler) releaseHealthEnvironment() map[string]any {
	_, hub := config.EnvReleaseHealthHubURL()
	return map[string]any{
		"operatorReleaseBlocklistUrls":  config.OperatorReleaseBlocklistURLs(),
		"releaseBlocklistUrls":          slices.Contains(h.deps.Config.LockedSettings(), "usenet.releaseHealth.blocklistUrls"),
		"releaseHealthHubUrl":           hub,
		"operatorReleaseHealthHubUrl":   config.ReleaseHealth{}.Effective().HubURL,
		"operatorReleaseHealthDefaults": config.OperatorReleaseHealthDefaults(),
	}
}
