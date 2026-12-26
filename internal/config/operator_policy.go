package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/frontend/kit/jellyfinweb"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

type OperatorLockError struct{ Path string }

func (e *OperatorLockError) Error() string { return e.Path + " is fixed by operator policy" }

type settingLock struct {
	path             string
	environment      string
	get              func(Config) any
	set              func(*Config, any)
	value            any
	sharedCacheField []int
}

// ValidateOperatorPolicy lets startup reject invalid policy before applying a restore.
func ValidateOperatorPolicy() error {
	_, _, err := loadOperatorPolicy("")
	return err
}

func loadOperatorPolicy(dataDir string) (operatorpolicy.Policy, []settingLock, error) {
	if _, err := parseDebridDefaultURLs(); err != nil {
		return operatorpolicy.Policy{}, nil, err
	}
	policy, declared, err := operatorpolicy.Load()
	if err != nil {
		return policy, nil, err
	}
	if declared == nil {
		declared = make(map[string]json.RawMessage)
	}
	envOutbound, err := EnvOutboundLocks()
	if err != nil {
		return policy, nil, err
	}
	for path, value := range envOutbound {
		if _, exists := declared[path]; exists {
			return policy, nil, fmt.Errorf("operator policy lock %q conflicts with outbound environment", path)
		}
		raw, _ := json.Marshal(value)
		declared[path] = raw
	}
	if value := strings.TrimSpace(os.Getenv("ETHER_PREFER_DIRECT_VERSIONS")); value != "" {
		const path = "resolver.preferDirectVersions"
		if _, locked := declared[path]; locked {
			return policy, nil, fmt.Errorf("operator policy lock %q conflicts with ETHER_PREFER_DIRECT_VERSIONS", path)
		}
		declared[path], _ = json.Marshal(value)
	}
	for path, value := range declared {
		if _, err := compileSettingLock(path, value); err != nil {
			return policy, nil, fmt.Errorf("operator policy lock %q: %w", path, err)
		}
	}
	cacheDir, _ := json.Marshal(filepath.Join(dataDir, "cache"))
	// Capability restrictions always win over explicit settings.
	for capability, values := range map[string]map[string]string{
		operatorpolicy.OwnerReleaseBlocklists: {"usenet.releaseHealth.blocklistUrls": "null"},
		operatorpolicy.Updates:                {"updates.enabled": "false", "updates.autoUpdate": "false"},
		operatorpolicy.Downloads:              {"downloads.enabled": "false"},
		operatorpolicy.VideoEncode:            {"transcode.videoTranscoding": `"off"`},
		operatorpolicy.LiveTV:                 {"liveTV.offerToApps": "false"},
		operatorpolicy.PersistentCache: {
			"cache.mode": `"off"`, "cache.storage": `"local"`, "cache.preloadEnabled": "false",
			"cache.dir":                string(cacheDir),
			"cache.disableSpeculation": "true", "cache.detailWarmup": `"off"`, "cache.speculativeWarming": `"off"`,
			"cache.keepWarmTitles": "null", "cache.prefetchNextEpisode": "false", "cache.keepInProgressWarm": "false",
		},
		operatorpolicy.ExternalCommands: {
			"extras.resolverCommand": `""`, "extras.resolverArgs": "null", "transcode.ffmpegPath": `""`,
			"transcode.ffprobePath": `""`, "transcode.rtxVideo.executablePath": `""`,
		},
	} {
		if !policy.Allows(capability) {
			for path, value := range values {
				declared[path] = json.RawMessage(value)
			}
		}
	}
	for capability := range policy.Capabilities() {
		if id, ok := strings.CutPrefix(capability, "frontend:"); ok {
			declared["frontends."+id+".enabled"] = json.RawMessage("false")
		}
	}
	environment, err := integrationEnvironmentLocks()
	if err != nil {
		return policy, nil, err
	}
	locks := make([]settingLock, 0, len(declared)+len(environment))
	for _, path := range slices.Sorted(maps.Keys(environment)) {
		lock := environment[path]
		if _, exists := declared[path]; exists {
			return policy, nil, fmt.Errorf("operator policy lock %q conflicts with %s", path, lock.environment)
		}
		locks = append(locks, lock)
	}
	for _, path := range slices.Sorted(maps.Keys(declared)) {
		lock, err := compileSettingLock(path, declared[path])
		if err != nil {
			return policy, nil, fmt.Errorf("operator policy lock %q: %w", path, err)
		}
		if _, fromEnv := envOutbound[path]; fromEnv {
			lock.environment = outboundEnvSource(path)
		}
		if path == "resolver.preferDirectVersions" && strings.TrimSpace(os.Getenv("ETHER_PREFER_DIRECT_VERSIONS")) != "" {
			lock.environment = "ETHER_PREFER_DIRECT_VERSIONS"
		}
		locks = append(locks, lock)
	}
	return policy, locks, nil
}

func compileSettingLock(path string, raw json.RawMessage) (settingLock, error) {
	lock := settingLock{path: path}
	if path == "server.contact" {
		var contact *OwnerContact
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if !json.Valid(raw) || decoder.Decode(&contact) != nil || contact == nil {
			return lock, fmt.Errorf("expected an object with owner contact details")
		}
		if problems := ValidateOwner(*contact); len(problems) > 0 {
			return lock, fmt.Errorf("%s: %s", problems[0].Field, problems[0].Message)
		}
		lock.value = NormalizeOwner(*contact)
		lock.get = func(c Config) any { return c.Server.Contact }
		lock.set = func(c *Config, value any) { c.Server.Contact = value.(OwnerContact) }
		return lock, nil
	}
	if strings.HasPrefix(path, "server.contact.") {
		return lock, fmt.Errorf("lock server.contact as a whole")
	}
	if host, ok := strings.CutPrefix(path, OutboundRuleLockPrefix); ok {
		var proxy string
		rule := OutboundRule{Host: host}
		if host != OutboundHost(host) || json.Unmarshal(raw, &proxy) != nil || proxy == "" {
			return lock, fmt.Errorf("invalid outbound proxy rule")
		}
		rule.Proxy = proxy
		if len(outboundRuleProblems([]OutboundRule{rule})) != 0 {
			return lock, fmt.Errorf("invalid outbound proxy rule")
		}
		lock.value = proxy
		lock.get = func(c Config) any { return c.Outbound.Rule(host).Proxy }
		lock.set = func(c *Config, value any) {
			c.Outbound.SetRule(OutboundRule{Host: host, Proxy: value.(string)})
		}
		return lock, nil
	}
	parts := strings.Split(path, ".")
	if len(parts) == 3 && parts[0] == "frontends" && parts[1] != "" && parts[2] == "enabled" {
		id := parts[1]
		var enabled bool
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &enabled) != nil {
			return lock, fmt.Errorf("expected a boolean")
		}
		lock.value = enabled
		lock.get = func(c Config) any {
			if c.Frontends == nil && id == "plex" {
				return true
			}
			return c.Frontends[id].Enabled
		}
		lock.set = func(c *Config, value any) {
			if c.Frontends == nil {
				c.Frontends = map[string]Frontend{"plex": {Enabled: true}}
			}
			fe := c.Frontends[id]
			fe.Enabled = value.(bool)
			c.Frontends[id] = fe
		}
		return lock, nil
	}
	if field, ok := strings.CutPrefix(path, "frontends.jellyfin.settings."); ok && (field == "webTheme" || field == "customCss") {
		var value *string
		if json.Unmarshal(raw, &value) != nil || value == nil {
			return lock, fmt.Errorf("expected a string")
		}
		if field == "webTheme" && !jellyfinweb.ValidTheme(*value) {
			return lock, fmt.Errorf("unknown Jellyfin Web theme")
		}
		if field == "customCss" && len(*value) > jellyfinweb.MaxCustomCSS {
			return lock, fmt.Errorf("custom CSS exceeds 64 KiB")
		}
		lock.value = *value
		lock.get = func(c Config) any { return c.Frontends["jellyfin"].Settings[field] }
		lock.set = func(c *Config, value any) {
			if c.Frontends == nil {
				c.Frontends = map[string]Frontend{"plex": {Enabled: true}}
			}
			jellyfin := c.Frontends["jellyfin"]
			if value == nil {
				delete(jellyfin.Settings, field)
				if len(jellyfin.Settings) == 0 {
					jellyfin.Settings = nil // lets prepareUpdate drop a row only the lock created
				}
			} else {
				if jellyfin.Settings == nil {
					jellyfin.Settings = make(map[string]any)
				}
				jellyfin.Settings[field] = value
			}
			c.Frontends["jellyfin"] = jellyfin
		}
		return lock, nil
	}

	// These fields record internal state or are computed from other settings.
	switch path {
	case "catalog.releaseMode", "catalog.homeReleaseOffsetDays", "server.machineIdentifier",
		"plex.clientIdentifier", "plex.claimed", "plex.token", "plex.ownerPlexId", "plex.ownerUsername",
		"plex.claimedFromEnvironment", "plex.certHash", "server.portExplicit", "extras.defaultOnMigrated", "posters.generation":
		return lock, fmt.Errorf("internal setting")
	}
	t := reflect.TypeFor[Config]()
	var indices []int
	for _, part := range parts {
		if t.Kind() != reflect.Struct || part == "" {
			return lock, fmt.Errorf("unknown setting")
		}
		found := false
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if name, _, _ := strings.Cut(field.Tag.Get("json"), ","); name == part && field.IsExported() {
				indices = append(indices, i)
				t = field.Type
				found = true
				break
			}
		}
		if !found {
			return lock, fmt.Errorf("unknown setting")
		}
	}
	if parts[0] == "sharedCache" || len(parts) < 2 || t.Kind() == reflect.Struct || t.Kind() == reflect.Map || (t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Struct) {
		return lock, fmt.Errorf("expected a leaf setting")
	}
	value := reflect.New(t)
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) && t.Kind() != reflect.Slice && t.Kind() != reflect.Pointer {
		return lock, fmt.Errorf("null is not valid for this setting")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(value.Interface()) != nil {
		return lock, fmt.Errorf("invalid value for this setting")
	}
	lock.value = value.Elem().Interface()
	switch path {
	case "cache.mode":
		if !slices.Contains([]string{"off", "demand", "adaptive", ""}, lock.value.(string)) {
			return lock, fmt.Errorf("expected off, demand or adaptive")
		}
	case "cache.storage":
		if !slices.Contains([]string{"local", "shared", ""}, lock.value.(string)) {
			return lock, fmt.Errorf("expected local or shared")
		}
	case "database.driver":
		if !slices.Contains([]string{DatabaseSQLite, DatabasePostgres}, lock.value.(string)) {
			return lock, fmt.Errorf("expected sqlite or postgres")
		}
	case "server.trustedProxyCIDRs":
		for _, entry := range lock.value.([]string) {
			if err := clientnet.ValidateProxyEntry(entry); err != nil {
				return lock, fmt.Errorf("invalid trusted proxy entry")
			}
		}
	case "resolver.sourcePreference":
		if !ValidSourcePreference(lock.value.(string)) {
			return lock, fmt.Errorf("expected auto, usenet, debrid or iptv")
		}
	case "resolver.preferDirectVersions":
		if !slices.Contains([]string{"off", "prefer", "strong", "only"}, lock.value.(string)) {
			return lock, fmt.Errorf("expected off, prefer, strong or only")
		}
	case "server.mediaDelivery":
		if !slices.Contains([]string{DeliveryRelay, DeliveryAuto, DeliveryRedirect}, lock.value.(string)) {
			return lock, fmt.Errorf("expected relay, auto or redirect")
		}
	case "transcode.videoTranscoding":
		if !slices.Contains([]string{"on", "off"}, lock.value.(string)) {
			return lock, fmt.Errorf("expected on or off")
		}
	case "debrid.realDebridSkipAddNames":
		if problem := (Debrid{RealDebridSkipAddNames: lock.value.([]string)}).RealDebridSkipAddNamesProblem(); problem != "" {
			return lock, fmt.Errorf("%s", problem)
		}
	}
	// Existing environment overrides resolve at their consumers. Reject
	// competing sources so every reported lock matches the running value.
	env := map[string]string{
		"server.trustedProxyCIDRs": TrustedProxiesEnv,
		"catalog.tmdbKey":          "ETHER_TMDB_API_KEY",
		"catalog.tvdbKey":          "ETHER_TVDB_API_KEY",
		"catalog.fanartKey":        "ETHER_FANART_API_KEY",
		"database.driver":          DatabaseURLEnv,
		"database.url":             DatabaseURLEnv,
	}[path]
	if env != "" && strings.TrimSpace(os.Getenv(env)) != "" {
		return lock, fmt.Errorf("conflicts with %s", env)
	}
	// Fields SetCachePolicy keeps on this node stay out of the shared policy.
	if parts[0] == "cache" && parts[1] != "storage" && parts[1] != "dir" && parts[1] != "memoryBytes" {
		lock.sharedCacheField = indices[1:]
	}
	lock.get = func(c Config) any {
		if len(lock.sharedCacheField) > 0 && c.Cache.Storage == "shared" && c.SharedCache != nil {
			return reflect.ValueOf(c.SharedCache).Elem().FieldByIndex(lock.sharedCacheField).Interface()
		}
		return reflect.ValueOf(c).FieldByIndex(indices).Interface()
	}
	lock.set = func(c *Config, value any) {
		reflect.ValueOf(c).Elem().FieldByIndex(indices).Set(reflect.ValueOf(value))
	}
	return lock, nil
}

func (s *Store) OperatorPolicy() operatorpolicy.Policy {
	if s == nil {
		return operatorpolicy.Policy{}
	}
	return s.operatorPolicy
}

// LockedSettings reports paths only. Policy values can contain credentials.
func (s *Store) LockedSettings() []string {
	paths := make([]string, 0, len(s.settingLocks)+3)
	for _, lock := range s.settingLocks {
		paths = append(paths, lock.path)
	}
	return paths
}

func (s *Store) effectiveConfig(raw Config) Config {
	raw.operatorPolicy = s.operatorPolicy
	raw.Transcode.videoEncodeBlocked = !s.operatorPolicy.Allows(operatorpolicy.VideoEncode)
	if len(s.settingLocks) == 0 && s.sources.sourceFileLocks == nil {
		return raw
	}
	effective := clone(raw)
	effective.sourceFileLocks = s.sources.sourceFileLocks
	effective.Usenet.Providers = overlaySourceRows(effective.Usenet.Providers, s.sources.Usenet.Providers, usenetSourceID)
	effective.Debrid.Providers = overlaySourceRows(effective.Debrid.Providers, s.sources.Debrid.Providers, debridSourceID)
	effective.ArrIntegrations = overlaySourceRows(effective.ArrIntegrations, s.sources.ArrIntegrations, arrSourceID)
	effective.Indexers = overlaySourceRows(effective.Indexers, s.sources.Indexers, indexerSourceID)
	for _, lock := range s.settingLocks {
		lock.set(&effective, lock.value)
		if host, ok := strings.CutPrefix(lock.path, OutboundRuleLockPrefix); ok {
			effective.Outbound.lockedRules = append(effective.Outbound.lockedRules, host)
		}
		if lock.path == "llm.enabled" {
			effective.LLM.lockedOff = !lock.value.(bool)
		}
		if len(lock.sharedCacheField) > 0 && effective.SharedCache != nil {
			reflect.ValueOf(effective.SharedCache).Elem().FieldByIndex(lock.sharedCacheField).Set(reflect.ValueOf(lock.value))
		}
	}
	syncDerived(&effective)
	// Isolate slices/pointers in the effective snapshot from the policy.
	return clone(effective)
}

// prepareUpdate validates the effective candidate and restores the owner's
// underlying values before writing the local or shared document.
func (s *Store) prepareUpdate(raw Config, edit func(*Config) error) (Config, error) {
	base := s.effectiveConfig(raw)
	next := clone(base)
	if err := edit(&next); err != nil {
		return Config{}, err
	}
	// Revision is store-managed metadata. Compare operator locks against the
	// connection settings, then advance the revision for an explicit save or
	// a settings change through another config entry point.
	advanceProwlarr := !next.Prowlarr.Equal(base.Prowlarr)
	next.Prowlarr.Revision = base.Prowlarr.Revision
	if _, set := EnvReleaseHealthHubURL(); set && next.Usenet.ReleaseHealth.HubURL != base.Usenet.ReleaseHealth.HubURL {
		return Config{}, &OperatorLockError{Path: "usenet.releaseHealth.hubUrl"}
	}
	if err := preserveLockedDebridAddresses(next.Debrid.Providers, base.Debrid.Providers); err != nil {
		return Config{}, err
	}
	var previous map[DebridProvider]int
	for i, provider := range next.Debrid.Providers {
		if s.operatorPolicy.AllowsDebridKind(provider.Kind) {
			continue
		}
		// Keep existing blocked accounts editable as a list so owners can
		// remove them or add allowed accounts. Reject new or modified rows.
		if previous == nil {
			previous = make(map[DebridProvider]int)
			for _, old := range base.Debrid.Providers {
				old.Priority = 0
				previous[old]++
			}
		}
		provider.Priority = 0
		if previous[provider] == 0 {
			return Config{}, &DebridKindPolicyError{Index: i, Kind: provider.Kind}
		}
		previous[provider]--
	}
	for _, lock := range s.settingLocks {
		if !reflect.DeepEqual(lock.get(next), lock.get(base)) {
			return Config{}, &OperatorLockError{Path: lock.path}
		}
	}
	for _, lock := range s.settingLocks {
		local := raw
		local.SharedCache = nil
		lock.set(&next, lock.get(local))
		if len(lock.sharedCacheField) > 0 && next.SharedCache != nil {
			saved := &raw.Cache
			if raw.SharedCache != nil {
				saved = raw.SharedCache
			}
			reflect.ValueOf(next.SharedCache).Elem().FieldByIndex(lock.sharedCacheField).
				Set(reflect.ValueOf(saved).Elem().FieldByIndex(lock.sharedCacheField))
		}
	}
	if err := s.restoreSources(&next, raw); err != nil {
		return Config{}, err
	}
	// Applying an enabled-state lock can create a frontend entry only in
	// memory. Remove its synthetic row when saving an unrelated edit.
	for _, lock := range s.settingLocks {
		id, ok := strings.CutPrefix(lock.path, "frontends.")
		if !ok {
			continue
		}
		id, _, _ = strings.Cut(id, ".")
		if _, exists := raw.Frontends[id]; !exists {
			fe := next.Frontends[id]
			if reflect.DeepEqual(fe, Frontend{}) {
				delete(next.Frontends, id)
			}
		}
	}
	if raw.Frontends == nil && reflect.DeepEqual(next.Frontends, map[string]Frontend{"plex": {Enabled: true}}) {
		next.Frontends = nil
	}
	next.Prowlarr.Revision = raw.Prowlarr.Revision
	if advanceProwlarr {
		next.Prowlarr.Revision++
	}
	DropFrontendServerNames(&next)
	syncDerived(&next)
	return next, nil
}

// Call with the writer lock or snapshot lock held, or during Open.
func (s *Store) storedConfig() Config { return s.rawConfig }

func (s *Store) setConfigs(raw Config) {
	s.rawConfig = clone(raw)
	effective := clone(s.effectiveConfig(raw))
	s.snapshot.Store(&effective)
}

func (c Config) OperatorPolicy() operatorpolicy.Policy { return c.operatorPolicy }
