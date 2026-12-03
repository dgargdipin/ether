package admin

import (
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/remote"
)

// FieldError is one validation problem, addressed by dotted field path.
type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func (e FieldError) Error() string { return e.Field + ": " + e.Message }

type validator struct{ errs []FieldError }

func (v *validator) qualityLimits(field string, l config.QualityLimits) {
	switch l.MaxHeight {
	case 0, 480, 720, 1080, 2160:
	default:
		v.add(field+".maxHeight", "must be 0, 480, 720, 1080 or 2160")
	}
	if l.MaxBitrateKbps < 0 {
		v.add(field+".maxBitrateKbps", "must be >= 0")
	}
}

func (v *validator) add(field, format string, args ...any) {
	v.errs = append(v.errs, FieldError{Field: field, Message: fmt.Sprintf(format, args...)})
}
func (v *validator) port(field string, n int, allowZero bool) {
	if allowZero && n == 0 {
		return
	}
	if n < 1 || n > 65535 {
		v.add(field, "must be a port between 1 and 65535")
	}
}
func (v *validator) httpURL(field, s string, required bool) {
	if s == "" {
		if required {
			v.add(field, "is required")
		}
		return
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		v.add(field, "must be an http(s) URL")
	}
}
func (v *validator) oneOf(field, s string, allowed ...string) {
	for _, a := range allowed {
		if s == a {
			return
		}
	}
	v.add(field, "must be one of: %s", strings.Join(allowed, ", "))
}

// clock accepts an empty value (default) or a 24-hour "HH:MM" time.
func (v *validator) clock(field, s string) {
	if s == "" {
		return
	}
	if _, err := time.Parse("15:04", s); err != nil || len(s) != 5 {
		v.add(field, "must be a 24-hour time like 03:00")
	}
}

// ValidateConfig checks a candidate config for the problems the owner can
// fix in the UI. It is intentionally permissive about empty optional
// sections (an unconfigured install must remain saveable mid-wizard) and
// strict about structurally broken values.
func sortedFrontendIDs(cfg config.Config) []string {
	ids := make([]string, 0, len(cfg.Frontends))
	for id := range cfg.Frontends {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func ValidateConfig(cfg config.Config) []FieldError {
	v := &validator{}
	ids := map[string]bool{}
	openSubtitles := false
	subdl := false
	subsource := false
	for i, provider := range cfg.Subtitles.Providers {
		field := fmt.Sprintf("subtitles.providers[%d]", i)
		if strings.TrimSpace(provider.ID) == "" || ids[provider.ID] {
			v.add(field+".id", "must be unique and nonempty")
		}
		ids[provider.ID] = true
		switch provider.Kind {
		case config.SubtitleProviderOpenSubtitles:
			if openSubtitles {
				v.add(field+".kind", "OpenSubtitles can only appear once")
			}
			openSubtitles = true
		case config.SubtitleProviderSubDL:
			if subdl {
				v.add(field+".kind", "SubDL can only appear once")
			}
			subdl = true
		case config.SubtitleProviderSubSource:
			if subsource {
				v.add(field+".kind", "SubSource can only appear once")
			}
			subsource = true
		default:
			if !strings.HasPrefix(provider.Kind, "plugin:") || !strings.HasSuffix(provider.Kind, "/subtitles") || provider.ID != provider.Kind {
				v.add(field+".kind", "unknown subtitle provider")
			}
		}
	}
	if cfg.LiveTV.HealthSweepMinutes < -1 || cfg.LiveTV.HealthSweepMinutes > 1440 {
		v.add("liveTV.healthSweepMinutes", "must be between -1 and 1440")
	}
	v.httpURL("liveTV.logoIndexUrl", cfg.LiveTV.LogoIndexURL, false)
	if !config.ValidLiveLatencyProfile(cfg.LiveTV.LatencyProfile) {
		v.add("liveTV.latencyProfile", "must be auto, low or stable")
	}
	if !config.ValidLiveTVStability(cfg.LiveTV.Stability) {
		v.add("liveTV.stability", "must be fastest, balanced or rocksolid")
	}
	if err := cfg.Posters.Validate(); err != nil {
		v.add("posters", "%s", err.Error())
	}
	a := cfg.Availability
	if a.MovieEvidenceDays < 0 || a.MovieEvidenceDays > 366 {
		v.add("availability.movieEvidenceDays", "must be between 1 and 366 days (0 uses the default)")
	}
	if a.HomeReleaseOffsetDays < -366 || a.HomeReleaseOffsetDays > 366 {
		v.add("availability.homeReleaseOffsetDays", "must be between -366 and 366 days")
	}
	if a.PollMinutes < 5 || a.PollMinutes > 1440 {
		v.add("availability.pollMinutes", "must be between 5 and 1440 minutes")
	}
	if a.MaxPages < 1 || a.MaxPages > 20 {
		v.add("availability.maxPages", "must be between 1 and 20")
	}
	for key, n := range map[string]int{"feedRequests": a.FeedRequests, "checkRequests": a.CheckRequests, "grabs": a.Grabs, "checks": a.Checks, "pluginUsenetChecks": a.PluginUsenetChecks} {
		if n < 0 || n > 100000 {
			v.add("availability."+key, "must be between 0 and 100000 (0 disables this work)")
		}
	}
	if a.CheckBytes < 0 || a.CheckBytes > 100<<30 {
		v.add("availability.checkBytes", "must be between 0 and 100 GiB")
	}
	if a.ReservePercent < 0 || a.ReservePercent > 99 {
		v.add("availability.reservePercent", "must be between 0 and 99")
	}
	switch a.Effort {
	case "", "gentle", "normal", "unlimited", "custom":
	default:
		v.add("availability.effort", "must be gentle, normal, unlimited, or custom")
	}
	for _, m := range []struct{ field, val string }{
		{"availability.mode", a.Mode},
		{"availability.movieMode", a.MovieMode},
		{"availability.showMode", a.ShowMode},
	} {
		switch m.val {
		case "", config.ModePlayable, config.ModeDigital, config.ModeImmediate:
		default:
			v.add(m.field, "must be playable, digital, or immediate")
		}
	}

	if cfg.SharedCache != nil {
		shared := cfg
		shared.Cache, shared.SharedCache = *cfg.SharedCache, nil
		shared.Cache.Dir = cfg.Cache.Dir
		shared.Cache.Storage = ""
		for _, e := range ValidateConfig(shared) {
			if strings.HasPrefix(e.Field, "cache.") {
				v.add("sharedCache."+strings.TrimPrefix(e.Field, "cache."), "%s", e.Message)
			}
		}
	}
	if cfg.Cache.Storage != "" && cfg.Cache.Storage != "local" && cfg.Cache.Storage != "shared" {
		v.add("cache.storage", "must be local or shared")
	}
	if cfg.Cache.Storage == "shared" && (!filepath.IsAbs(cfg.Cache.Dir) || strings.Contains(cfg.Cache.Dir, "://")) {
		v.add("cache.dir", "use an absolute path to an already mounted NAS directory")
	}

	v.port("server.port", cfg.Server.Port, false)
	v.port("server.consolePort", cfg.Server.ConsolePort, true)
	if cfg.Server.ConsolePort > 0 && cfg.Server.ConsolePort == cfg.Server.Port {
		v.add("server.consolePort", "must be different from the main server port")
	}
	if cfg.Server.DisableConsoleOnMainPort && cfg.Server.ConsolePort == 0 {
		v.add("server.disableConsoleOnMainPort", "requires a dedicated console port")
	}
	if _, err := frameOrigins(cfg.Server.WebFrameOrigins); err != nil {
		v.add("server.webFrameOrigins", "%s", err)
	}
	for _, raw := range cfg.Server.TrustedProxyCIDRs {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if err := identity.ValidateProxyEntry(raw); err != nil {
			v.add("server.trustedProxyCIDRs", "%s", err)
			break
		}
	}
	if strings.TrimSpace(cfg.Server.FriendlyName) == "" {
		v.add("server.friendlyName", "is required")
	}
	if cfg.Server.LogLevel != "" {
		v.oneOf("server.logLevel", cfg.Server.LogLevel, "debug", "info", "warn", "error")
	}
	if cfg.Server.DefaultStreamLimit < 0 {
		v.add("server.defaultStreamLimit", "must be >= 0")
	}
	if cfg.Server.MaxStreams < 0 {
		v.add("server.maxStreams", "must be >= 0")
	}
	if cfg.Server.ClusterWeight < 0 || cfg.Server.ClusterWeight > 100 {
		v.add("server.clusterWeight", "must be between 0 and 100")
	}
	for _, p := range cfg.Outbound.Problems() {
		v.add(p.Field, "%s", p.Message)
	}

	v.port("plex.publicPort", cfg.Plex.PublicPort, true)
	if cfg.Plex.SecureConnections != "" {
		v.oneOf("plex.secureConnections", cfg.Plex.SecureConnections, "required", "preferred", "disabled")
	}
	for _, raw := range cfg.Plex.CustomURLs {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if _, err := remote.ParseCustomURL(raw); err != nil {
			v.add("plex.customUrls", "Enter full http:// or https:// server URLs, separated by commas.")
			break
		}
	}
	for _, id := range sortedFrontendIDs(cfg) {
		fe := cfg.Frontends[id]
		if len(fe.PublishedAddresses) > 16 {
			v.add("frontends."+id+".publishedAddresses", "Enter at most 16 published addresses.")
		}
		for _, raw := range fe.PublishedAddresses {
			if strings.TrimSpace(raw) == "" {
				continue
			}
			if _, err := remote.ParsePublishedURL(raw); err != nil {
				v.add("frontends."+id+".publishedAddresses", "Enter full http:// or https:// addresses, with an optional path.")
				break
			}
		}
		raw := fe.PublicURL
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if _, err := remote.ParsePublishedURL(raw); err != nil {
			v.add("frontends."+id+".publicUrl", "Enter a full http:// or https:// address, or leave it blank.")
		}
	}

	if mode := cfg.Usenet.LoadMode; mode != "" {
		v.oneOf("usenet.loadMode", mode, config.UsenetLoadInOrder, config.UsenetLoadBalanced)
	}
	seenProv := map[string]bool{}
	for i, p := range cfg.Usenet.Providers {
		f := fmt.Sprintf("usenet.providers[%d]", i)
		if strings.TrimSpace(p.Host) == "" {
			v.add(f+".host", "is required")
		}
		v.port(f+".port", p.Port, false)
		if p.Connections < 0 || p.Connections > 500 {
			v.add(f+".connections", "must be between 0 and 500")
		}
		if p.ID != "" {
			if seenProv[p.ID] {
				v.add(f+".id", "duplicate provider id %q", p.ID)
			}
			seenProv[p.ID] = true
		}
	}

	seenIx := map[string]bool{}
	for _, e := range cfg.ClientIdentity.Validate() {
		v.add("clientIdentity."+e.Field, "%s", e.Message)
	}

	for i, ix := range cfg.Indexers {
		f := fmt.Sprintf("indexers[%d]", i)
		v.httpURL(f+".url", ix.URL, true)
		if ix.Kind != "" {
			v.oneOf(f+".kind", ix.Kind, config.IndexerKindNewznab, config.IndexerKindCardigann, config.IndexerKindStremio, config.IndexerKindZilean)
		}
		if ix.IsStremio() && ix.Protocol != "" && ix.Protocol != "torrent" {
			v.add(f+".protocol", "must be torrent for a Stremio addon")
		}
		if ix.UseAddonOrder && !ix.IsStremio() {
			v.add(f+".useAddonOrder", "is only supported for a Stremio addon")
		}
		if ix.IsZilean() && ix.Protocol != "" && ix.Protocol != "torrent" {
			v.add(f+".protocol", "must be torrent for a Zilean instance")
		}
		if ix.IsBuiltin() && strings.TrimSpace(ix.Definition) == "" {
			v.add(f+".definition", "is required for a built-in site")
		}
		if ix.DailyLimit < 0 {
			v.add(f+".dailyLimit", "must be >= 0")
		}
		if ix.DailyGrabs < 0 {
			v.add(f+".dailyGrabs", "must be >= 0")
		}
		if ix.Protocol != "" {
			v.oneOf(f+".protocol", ix.Protocol, "usenet", "torrent")
		}
		if ix.ID != "" {
			if seenIx[ix.ID] {
				v.add(f+".id", "duplicate indexer id %q", ix.ID)
			}
			seenIx[ix.ID] = true
		}
	}

	v.httpURL("indexerSites.definitionsUrl", cfg.IndexerSites.DefinitionsURL, false)
	v.httpURL("indexerSites.flareSolverrUrl", cfg.IndexerSites.FlareSolverrURL, false)

	seenDebrid := map[string]bool{}
	for i, p := range cfg.Debrid.Providers {
		f := fmt.Sprintf("debrid.providers[%d]", i)
		v.oneOf(f+".kind", p.Kind, config.DebridKinds...)
		if p.Enabled && strings.TrimSpace(p.APIKey) == "" {
			v.add(f+".apiKey", "is required when the provider is enabled")
		}
		if p.ID != "" {
			if seenDebrid[p.ID] {
				v.add(f+".id", "duplicate provider id %q", p.ID)
			}
			seenDebrid[p.ID] = true
		}
	}
	if cfg.Debrid.ChunkBytes != 0 && (cfg.Debrid.ChunkBytes < 256<<10 || cfg.Debrid.ChunkBytes > 64<<20) {
		v.add("debrid.chunkBytes", "must be between 256 KiB and 64 MiB")
	}
	if cfg.Debrid.MaxConnections < 0 || cfg.Debrid.MaxConnections > 16 {
		v.add("debrid.maxConnections", "must be between 0 and 16")
	}
	if cfg.Debrid.ReadAheadChunks > 32 {
		v.add("debrid.readAheadChunks", "must be at most 32")
	}

	if cfg.Cache.PreloadBudgetBytes < 0 || (cfg.Cache.BudgetBytes > 0 && cfg.Cache.PreloadBudgetBytes > cfg.Cache.BudgetBytes) {
		v.add("cache.preloadBudgetBytes", "must fit inside the total cache budget")
	}
	if cfg.Cache.PreloadEnabled && (cfg.Cache.Mode == "off" || cfg.Cache.PreloadBudgetBytes <= 0) {
		v.add("cache.preloadEnabled", "requires persistent storage and a positive preload allocation")
	}
	if cfg.Cache.PreloadMaxTitles < 0 || cfg.Cache.PreloadMaxTitles > 5000 {
		v.add("cache.preloadMaxTitles", "must be between 0 and 5000")
	}
	if cfg.Cache.PreloadRateMiB < 0 || cfg.Cache.PreloadRateMiB > 10000 {
		v.add("cache.preloadRateMiB", "must be between 0 and 10000")
	}
	if cfg.Cache.PreloadMinFreeBytes < 0 {
		v.add("cache.preloadMinFreeBytes", "must not be negative")
	}
	if c := cfg.Cache.PreloadContent; c != "" && c != "mixed" && c != "movies" && c != "tv" {
		v.add("cache.preloadContent", "must be mixed, movies or tv")
	}
	if w := cfg.Cache.PreloadHouseholdWeight; w != nil && (*w < 0 || *w > 100) {
		v.add("cache.preloadHouseholdWeight", "must be between 0 and 100")
	}
	if m := cfg.Cache.PlaybackReadAheadMinutes; m != nil && (*m < 0 || *m > config.MaxPlaybackReadAheadMinutes) {
		v.add("cache.playbackReadAheadMinutes", "must be between 0 and %d minutes", config.MaxPlaybackReadAheadMinutes)
	}
	if s := cfg.Cache.PreloadHouseholdScope; s != "" && s != "home" && s != "all" {
		v.add("cache.preloadHouseholdScope", "must be home or all")
	}
	if n := cfg.Cache.PreloadEpisodesAhead; n < 0 || n > 24 {
		v.add("cache.preloadEpisodesAhead", "must be between 0 and 24 (0 uses 3)")
	}
	if n := cfg.Cache.PreloadHistoryDays; n < 0 || n > 730 {
		v.add("cache.preloadHistoryDays", "must be between 0 and 730 (0 uses 90)")
	}
	if cfg.Cache.PreloadSource != "" && cfg.Cache.PreloadSource != "popular" && cfg.Cache.PreloadSource != "recent" && cfg.Cache.PreloadSource != "smart" {
		v.add("cache.preloadSource", "must be smart, popular or recent")
	}
	switch cfg.Cache.Mode {
	case "", "demand", "adaptive", "off":
	default:
		v.add("cache.mode", "must be demand, adaptive or off")
	}
	if cfg.Cache.RetentionDays < 0 || cfg.Cache.RetentionDays > 3650 {
		v.add("cache.retentionDays", "must be between 0 and 3650")
	}
	if cfg.Cache.ReplayBoostHours < 0 || cfg.Cache.ReplayBoostHours > 720 {
		v.add("cache.replayBoostHours", "must be between 0 and 720")
	}
	if cfg.Cache.SpeculativeWarming != "" && cfg.Cache.SpeculativeWarming != "on" && cfg.Cache.SpeculativeWarming != "off" {
		v.add("cache.speculativeWarming", "must be on or off")
	}
	if len(cfg.Cache.KeepWarmTitles) > 200 {
		v.add("cache.keepWarmTitles", "must contain at most 200 titles")
	}
	for _, key := range cfg.Cache.KeepWarmTitles {
		if key.Kind() != core.KindMovie && key.Kind() != core.KindShow {
			v.add("cache.keepWarmTitles", "must contain movie or show keys")
			break
		}
	}
	if cfg.Cache.DetailWarmup != "" && cfg.Cache.DetailWarmup != "on" && cfg.Cache.DetailWarmup != "off" {
		v.add("cache.detailWarmup", "must be on or off")
	}
	if cfg.Cache.DetailBytes < 0 || cfg.Cache.DetailBytes > 64<<20 {
		v.add("cache.detailBytes", "must be between 0 and 64 MiB")
	}
	if cfg.Cache.InProgressPinPercent < 0 || cfg.Cache.InProgressPinPercent > 100 {
		v.add("cache.inProgressPinPercent", "must be between 0 and 100")
	}
	if cfg.Cache.InProgressPinMaxAge.D() < 0 {
		v.add("cache.inProgressPinMaxAge", "must not be negative")
	}
	if strings.TrimSpace(cfg.Cache.Dir) == "" {
		v.add("cache.dir", "is required")
	}
	if cfg.Cache.BudgetBytes < 0 {
		v.add("cache.budgetBytes", "must be >= 0")
	}
	if cfg.Cache.PrefetchBytes < 0 {
		v.add("cache.prefetchBytes", "must be >= 0")
	}
	if cfg.Cache.NextEpisodeAt < 0 || cfg.Cache.NextEpisodeAt > 1 {
		v.add("cache.nextEpisodeAt", "must be between 0 and 1")
	}

	if cfg.Catalog.MinPopularity < 0 {
		v.add("catalog.minPopularity", "must be >= 0")
	}
	if cfg.Catalog.MinVotes < 0 {
		v.add("catalog.minVotes", "must be >= 0")
	}

	if cfg.Resolver.HealthSamples < 0 {
		v.add("resolver.healthSamples", "must be >= 0")
	}
	switch cfg.Resolver.SourcePreference {
	case "", "auto", "usenet", "debrid":
	default:
		v.add("resolver.sourcePreference", `must be "auto", "usenet" or "debrid"`)
	}
	if cfg.Resolver.SourceAlwaysFirst && cfg.Resolver.SourcePreference != "usenet" && cfg.Resolver.SourcePreference != "debrid" {
		v.add("resolver.sourceAlwaysFirst", `needs sourcePreference "usenet" or "debrid"`)
	}
	if cfg.Resolver.SourceScoreMargin < 0 {
		v.add("resolver.sourceScoreMargin", "must be >= 0")
	}
	if cfg.Resolver.MaxCandidates < 0 {
		v.add("resolver.maxCandidates", "must be >= 0")
	}
	if n := cfg.Resolver.SameQualityAlternatives; n < 0 || n > config.MaxSameQualityAlternatives {
		v.add("resolver.sameQualityAlternatives", fmt.Sprintf("must be between 0 and %d", config.MaxSameQualityAlternatives))
	}

	profiles := map[string]bool{}
	for i, p := range cfg.Quality.Profiles {
		f := fmt.Sprintf("quality.profiles[%d]", i)
		if strings.TrimSpace(p.Name) == "" {
			v.add(f+".name", "is required")
			continue
		}
		if profiles[p.Name] {
			v.add(f+".name", "duplicate profile name %q", p.Name)
		}
		profiles[p.Name] = true
		if _, err := releasepolicy.Compile(p.ReleaseRules); err != nil {
			v.add(f+".releaseRules", "%s", err)
		} else if msg := releasepolicy.Conflict(p.ReleaseRules); msg != "" {
			v.add(f+".releaseRules", "%s", msg)
		}
		if msg := core.QualityOrderError(p.QualityOrder); msg != "" {
			v.add(f+".qualityOrder", "%s", msg)
		}
		prefer := map[string]bool{}
		for _, r := range p.ReleaseRules {
			if r.Action == "prefer" {
				prefer[core.RuleFormatPrefix+r.ID] = true
			}
		}
		for id, score := range p.CustomFormatScores {
			switch {
			case score < -1e9 || score > 1e9:
				v.add(f+".customFormatScores", "%s: score must be between -1000000000 and 1000000000", id)
			case strings.HasPrefix(id, core.BuiltinFormatPrefix) && !core.IsBuiltinFormat(id):
				v.add(f+".customFormatScores", "%s is not one of Ether's formats", id)
			case strings.HasPrefix(id, core.RuleFormatPrefix) && !prefer[id]:
				v.add(f+".customFormatScores", "%s does not name a Prefer rule of this profile", id)
			}
		}
		for id := range p.PluginScores {
			if !core.IsPluginRankingStep(id) {
				v.add(f+".pluginScores", "%s is not a plugin ranking step", id)
			}
		}
		if p.MinHeight < 0 || p.MaxHeight < 0 || (p.MaxHeight > 0 && p.MinHeight > p.MaxHeight) {
			v.add(f+".minHeight", "must be <= maxHeight")
		}
		if p.MinSizeMBPerMin < 0 || p.MaxSizeMBPerMin < 0 ||
			(p.MaxSizeMBPerMin > 0 && p.MinSizeMBPerMin > p.MaxSizeMBPerMin) {
			v.add(f+".minSizeMbPerMin", "must be <= maxSizeMbPerMin")
		}
		if p.AudioLanguageMode != "" {
			v.oneOf(f+".audioLanguageMode", p.AudioLanguageMode, core.AudioLanguageModeRequired, core.AudioLanguageModePreferred)
		}
		if p.EpisodeMinSizeMBPerMin < 0 || p.EpisodeMaxSizeMBPerMin < 0 ||
			(p.EpisodeMaxSizeMBPerMin > 0 && p.EpisodeMinSizeMBPerMin > p.EpisodeMaxSizeMBPerMin) {
			v.add(f+".episodeMinSizeMbPerMin", "must be <= episodeMaxSizeMbPerMin")
		}
	}
	exists := func(name string) bool {
		_, ok := core.FindProfile(cfg.Quality.Profiles, name)
		return ok
	}
	if len(profiles) > 0 && strings.TrimSpace(cfg.Quality.Default) == "" {
		v.add("quality.default", "is required")
	} else if cfg.Quality.Default != "" && len(profiles) > 0 && !exists(cfg.Quality.Default) {
		v.add("quality.default", "names a profile that does not exist")
	}
	if cfg.Quality.DefaultAway != "" && len(profiles) > 0 && !exists(cfg.Quality.DefaultAway) {
		v.add("quality.defaultAway", "names a profile that does not exist")
	}
	v.qualityLimits("quality.defaultLimits", cfg.Quality.DefaultLimits)
	v.qualityLimits("quality.defaultAwayLimits", cfg.Quality.DefaultAwayLimits)
	ruleIDs := map[string]bool{}
	for i, r := range cfg.Quality.Rules {
		f := fmt.Sprintf("quality.rules[%d]", i)
		if r.ID != "" {
			if r.ID == "default" || r.ID == "defaultAway" {
				v.add(f+".id", "is reserved for a fallback row")
			} else if ruleIDs[r.ID] {
				v.add(f+".id", "is used by another rule")
			}
			ruleIDs[r.ID] = true
		}
		v.oneOf(f+".where", r.Where, "", config.WhereHome, config.WhereAway)
		v.oneOf(f+".kind", r.Kind, "", config.KindMovie, config.KindEpisode)
		if r.Profile == "" && !r.HasLimits() {
			v.add(f+".profile", "choose a profile or at least one limit")
		} else if r.Profile != "" && len(profiles) > 0 && !exists(r.Profile) {
			v.add(f+".profile", "names a profile that does not exist")
		}
		v.qualityLimits(f, r.Limits())
		for j, d := range r.Devices {
			n := 0
			for _, s := range []string{d.Group, d.Type, d.App, d.Client, d.Contains} {
				if strings.TrimSpace(s) != "" {
					n++
				}
			}
			if n != 1 {
				v.add(fmt.Sprintf("%s.devices[%d]", f, j), "must name exactly one device kind, type, app, device or text")
			}
			if d.Group != "" {
				v.oneOf(fmt.Sprintf("%s.devices[%d].group", f, j), d.Group, "tv", "mobile", "computer")
			}
		}
		if r.ExceptLibraries && len(r.Libraries) == 0 {
			v.add(f+".libraries", "choose the libraries to leave out")
		}
		if r.ExceptViewers && len(r.Viewers) == 0 {
			v.add(f+".viewers", "choose the viewers to leave out")
		}
		if r.ExceptDevices && len(r.Devices) == 0 {
			v.add(f+".devices", "choose the devices to leave out")
		}
	}
	dbIDs := map[string]bool{}
	for i, d := range cfg.Quality.Databases {
		f := fmt.Sprintf("quality.databases[%d]", i)
		if strings.TrimSpace(d.ID) == "" || dbIDs[d.ID] {
			v.add(f+".id", "must be unique and not empty")
		}
		dbIDs[d.ID] = true
		if !validProfileDatabaseRepo(d.Repo) {
			v.add(f+".repo", "must be https://github.com/<owner>/<repo> or an https tarball URL")
		}
	}
	if cfg.Quality.Sync.Enabled && time.Duration(cfg.Quality.Sync.Interval) <= 0 {
		v.add("quality.sync.interval", "must be positive when sync is enabled")
	}

	if cfg.Transcode.VideoTranscoding != "" {
		v.oneOf("transcode.videoTranscoding", cfg.Transcode.VideoTranscoding, "on", "off")
	}
	if cfg.Transcode.HWAccel != "" {
		v.oneOf("transcode.hwAccel", cfg.Transcode.HWAccel, "auto", "none", "videotoolbox", "nvenc", "qsv", "vaapi")
	}
	if cfg.Transcode.MaxTranscodes < 0 {
		v.add("transcode.maxTranscodes", "must be >= 0")
	}
	if cfg.Downloads.LimitUnit != "" {
		v.oneOf("downloads.limitUnit", cfg.Downloads.LimitUnit, "titles", "gb")
	}
	if cfg.Downloads.LimitPeriod != "" {
		v.oneOf("downloads.limitPeriod", cfg.Downloads.LimitPeriod, "day", "month")
	}
	if cfg.Downloads.LimitAmount < 0 || cfg.Downloads.LimitAmount > 100000 {
		v.add("downloads.limitAmount", "must be between 0 and 100000")
	}
	if n := cfg.Server.PausedStreamMinutes; n != 0 && (n < 2 || n > 1440) {
		v.add("server.pausedStreamMinutes", "must be 0 (default) or between 2 and 1440")
	}
	if n := cfg.Server.ResumeAfterSeconds; n < 0 || n > 3600 {
		v.add("server.resumeAfterSeconds", "must be between 0 and 3600")
	}
	if cfg.Transcode.RemoteMaxBitrateKbps < 0 {
		v.add("transcode.remoteMaxBitrateKbps", "must be >= 0")
	}
	if n := cfg.Transcode.ThrottleSeconds; n != 0 && (n < 16 || n > 600) {
		v.add("transcode.throttleSeconds", "must be 0 (built-in) or between 16 and 600")
	}
	if cfg.Transcode.RemoteUploadBudgetKbps < 0 {
		v.add("transcode.remoteUploadBudgetKbps", "must be >= 0")
	}
	rtx := cfg.Transcode.RTXVideo
	if rtx.Mode != "" {
		v.oneOf("transcode.rtxVideo.mode", rtx.Mode, "off", "auto", "on")
	}
	for _, limit := range []struct {
		name            string
		value, min, max int
	}{
		{"sourceMaxHeight", rtx.SourceMaxHeight, 144, 2160},
		{"targetMaxHeight", rtx.TargetMaxHeight, 144, 2160},
		{"maxConcurrent", rtx.MaxConcurrent, 1, 8},
	} {
		if limit.value != 0 && (limit.value < limit.min || limit.value > limit.max) {
			v.add("transcode.rtxVideo."+limit.name, "must be between %d and %d (0 uses the default)", limit.min, limit.max)
		}
	}
	switch rtx.Quality {
	case 0, 1, 2, 3, 4, 21, 23:
	default:
		v.add("transcode.rtxVideo.quality", "must be 1, 2, 3, 4, 21 or 23 (0 uses the default)")
	}

	if p, ok := config.LookupLLMProvider(cfg.LLM.Provider); !ok {
		v.add("llm.provider", "is not a supported provider")
	} else {
		if p.Local {
			v.httpURL("llm.baseUrl", cfg.LLM.BaseURL, cfg.LLM.Enabled && p.RequiresBaseURL)
		}
		if cfg.LLM.Enabled {
			if p.NeedsKey && strings.TrimSpace(cfg.LLM.APIKey) == "" {
				v.add("llm.apiKey", "is required for %s", p.Label)
			}
			if strings.TrimSpace(cfg.LLM.Model) == "" {
				v.add("llm.model", "is required when the language model is enabled")
			}
		}
	}
	if cfg.Simkl.Enabled && strings.TrimSpace(cfg.Simkl.ClientID) == "" {
		v.add("simkl.clientId", "is required when Simkl is enabled")
	}
	if cfg.Trakt.Enabled && strings.TrimSpace(cfg.Trakt.ClientID) == "" {
		v.add("trakt.clientId", "is required when Trakt is enabled")
	}
	if cfg.Updates.Channel != "" {
		v.oneOf("updates.channel", cfg.Updates.Channel, "stable", "beta")
	}
	if cfg.Updates.FeedURL != "" {
		v.httpURL("updates.feedUrl", cfg.Updates.FeedURL, false)
	}
	v.clock("updates.maintenanceStart", cfg.Updates.MaintenanceStart)
	v.clock("updates.maintenanceEnd", cfg.Updates.MaintenanceEnd)
	if cfg.Updates.MaxDrain < 0 {
		v.add("updates.maxDrain", "must not be negative")
	}
	// Migrated shared settings and their copies must not consume the owner's
	// existing allowance. Bound the total separately for resource safety.
	ordinary := 0
	for _, o := range cfg.Clients.Overrides {
		if o.ProductMatch != "contains" && o.CopiedFrom == "" {
			ordinary++
		}
	}
	if ordinary > 128 || len(cfg.Clients.Overrides) > 8192 {
		v.add("clients.overrides", "must be 128 entries or fewer")
	}
	for i, o := range cfg.Clients.Overrides {
		f := fmt.Sprintf("clients.overrides[%d]", i)
		if o.ID == "" && o.Product == "" && o.Platform == "" && o.Device == "" {
			v.add(f, "needs a client id or a product, platform or device")
		}
		if o.MaxHeight < 0 || o.MaxHeight > 8640 || o.MaxBitrateKbps < 0 {
			v.add(f+".maxHeight", "is out of range")
		}
		if len(o.VideoCodecs) > 64 || len(o.AudioCodecs) > 64 || len(o.Containers) > 64 || len(o.SubtitleCodecs) > 64 || len(o.DolbyVisionProfiles) > 32 {
			v.add(f, "lists too many values")
		}
	}
	return v.errs
}

// validProfileDatabaseRepo accepts a GitHub repository URL
// (https://github.com/<owner>/<repo>) or an https tarball URL.
func validProfileDatabaseRepo(repo string) bool {
	_, err := config.NormalizeProfileDatabase(repo, "")
	return err == nil
}
