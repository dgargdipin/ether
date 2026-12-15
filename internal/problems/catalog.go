package problems

import (
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Problem types.
const (
	TypePlaybackNeverStarted = "playback.never_started"
	TypePlaybackFailed       = "playback.failed"
	TypePlaybackStalls       = "playback.stalls"
	TypePlaybackSlowStart    = "playback.slow_start"
	TypePlaybackFailover     = "playback.failover"
	TypePlaybackAdmission    = "playback.admission_denied"
	TypeStreamLimit          = "playback.stream_limit"
	TypeTranscodeFallback    = "playback.transcode_fallback"
	TypeIndexerOutage        = "indexer.outage"
	TypeIndexerFailing       = "indexer.failing"
	TypeIndexerBudget        = "indexer.budget"
	TypeIndexerRateLimited   = "indexer.rate_limited"
	TypeProviderAuth         = "provider.auth"
	TypeProviderOutage       = "provider.outage"
	TypeProviderQuota        = "provider.quota"
	TypeProviderSaturated    = "provider.saturated"
	TypeDebridFailed         = "provider.debrid_failed"
	TypeLiveInputLost        = "livetv.input_lost"
	TypeLiveInputStalled     = "livetv.input_stalled"
	TypeLiveDegraded         = "livetv.source_degraded"
	TypeLiveProviderAuth     = "livetv.provider_auth"
	TypeLiveProviderLimit    = "livetv.provider_limit"
	TypeLiveGuide            = "livetv.guide"
	TypeLibrarySync          = "library.sync"
	TypeMetadata             = "library.metadata"
	TypePluginHealth         = "plugin.health"
	TypePluginJob            = "plugin.job"
	TypeBackupFailed         = "backup.failed"
	TypeCacheFull            = "cache.full"
	TypeDBSharedFolder       = "system.database_shared_folder"
	TypeDiskLow              = "system.disk_low"
	TypeNodeLost             = "cluster.node_lost"
	TypeDatabase             = "cluster.database"
	TypeFlowFailed           = "flows.failed"
	TypeSignInFailures       = "auth.sign_in_failures"
	TypeServerCrashed        = "server.crashed"
	TypeHostRestarted        = "server.host_restarted"
	TypeHeartbeat            = "server.heartbeat"
	TypeHealth               = "system.health"
	TypeServerError          = "server.error"
	TypeProviderThrottled    = "provider.throttled"
	TypeViewerRelease        = "viewer.release_report"
	TypeReleasesRejected     = "playback.releases_rejected"

	TypeProviderPlaybackTimeout = "provider.playback_timeout"
)

// Fix action names, run by POST /api/problems/{id}/actions/{action}.
const (
	ActionBlockRelease = "block-release"
	ActionBackupNow    = "backup-now"
	ActionRefreshGuide = "refresh-guide"
)

// spec is the fixed text and advice for one problem type.
type spec struct {
	severity string
	// quiet resolves an open problem by itself after this long without a
	// new occurrence, for kinds that have no recovery signal. Zero waits
	// for recovery or the owner.
	quiet       time.Duration
	headline    func(r *record) text
	summary     func(r *record) text
	alreadyDone []template
	fixes       []fixSpec
	// action is offered as the first fix when the app can run it.
	action string
}

// fixSpec is a recommended link; href may hold a marker filled per problem.
type fixSpec struct {
	label template
	href  string
}

func link(label template, href string) fixSpec { return fixSpec{label: label, href: href} }

// Lines shared by several problem types.
var (
	doneOtherIndexers   = def("done.other_indexers", "Kept searching your other indexers")
	doneOtherProviders  = def("done.other_providers", "Used your other providers where possible")
	doneTryAgain        = def("done.try_again", "Will try again by itself")
	doneExtraLogging    = def("done.extra_logging", "Turned on extra logging so the next time is easier to diagnose")
	fixCheckSources     = def("fix.check_sources", "Check your sources")
	fixPlaybackSettings = def("fix.playback_settings", "Review playback settings")
	fixIndexerSettings  = def("fix.indexer_settings", "Open indexer settings")
	fixIndexerUsage     = def("fix.indexer_usage", "See indexer usage")
	fixProviderSettings = def("fix.provider_settings", "Open provider settings")
	fixAccountDetails   = def("fix.account_details", "Update the account details")
	fixChannels         = def("fix.channels", "Open channels")
	fixPlugins          = def("fix.plugins", "Open plugins")
	fixBackups          = def("fix.backups", "Open backups")
	fixCacheSize        = def("fix.cache_size", "Change the cache size")
	fixServers          = def("fix.servers", "Open servers")
	fixStartTimes       = def("fix.start_times", "See start times")
	fixDebridSettings   = def("provider.debrid_failed.fix.settings", "Open debrid settings")
)

// actionLabels name the fixes Ether can run itself.
var actionLabels = map[string]template{
	ActionBlockRelease: def("action.block_release", "Block release"),
	ActionBackupNow:    def("action.backup_now", "Back up now"),
	ActionRefreshGuide: def("action.refresh_guide", "Update the guide now"),
}

var (
	viewerReleaseHeadline   = def("viewer.release_report.headline", "Viewer reported a bad copy of {name}")
	viewerReleaseSummary    = def("viewer.release_report.summary", "Reported copy: {name}")
	viewerReleaseSaved      = def("viewer.release_report.done.saved", "Saved the report and recent play details")
	viewerReleaseBlocklist  = def("viewer.release_report.fix.blocklist", "View blocked copies")
	neverStartedHeadline    = defN("playback.never_started.headline", "{name} couldn't start {count} title", "{name} couldn't start {count} titles")
	neverStartedSummary     = def("playback.never_started.summary", "Someone pressed Play on {name} and it never began. The last reason was: {reason}.")
	neverStartedSummaryBare = def("playback.never_started.summary_no_reason", "Someone pressed Play on {name} and it never began.")
	failedHeadline          = defN("playback.failed.headline", "{name} stopped playing {count} title", "{name} stopped playing {count} titles")
	failedSummary           = def("playback.failed.summary", "Playback on {name} stopped partway through. The last reason was: {reason}.")
	failedSummaryBare       = def("playback.failed.summary_no_reason", "Playback on {name} stopped partway through.")
	stallsSummary           = defN("playback.stalls.summary", "Playback on {name} stopped to load more video {count} time. This usually means the connection to that device is too slow for the picture quality.", "Playback on {name} stopped to load more video {count} times. This usually means the connection to that device is too slow for the picture quality.")
	slowStartSummary        = def("playback.slow_start.summary", "Titles on {name} took about {seconds} seconds to show a picture, much longer than usual.")
	slowStartSummaryBare    = def("playback.slow_start.summary_no_seconds", "Titles on {name} took much longer than usual to show a picture.")
	slowStartGaveUp         = defN("playback.slow_start.summary_gave_up", "Titles on {name} were slow to show a picture. Once, the viewer gave up before it appeared.", "Titles on {name} were slow to show a picture. Viewers gave up before it appeared {count} times.")
	failoverSummary         = defN("playback.failover.summary", "Ether had to switch {name} to another copy {count} time while people watched. The copies it picks first may be damaged.", "Ether had to switch {name} to another copy {count} times while people watched. The copies it picks first may be damaged.")
	admissionSummary        = defN("playback.admission_denied.summary", "A playback rule stopped {name} from watching {count} time. The last reason was: {reason}.", "A playback rule stopped {name} from watching {count} times. The last reason was: {reason}.")
	admissionSummaryBare    = defN("playback.admission_denied.summary_no_reason", "A playback rule stopped {name} from watching {count} time.", "A playback rule stopped {name} from watching {count} times.")
	streamLimitSummary      = def("playback.stream_limit.summary", "Plays were refused because the server already had {limit} streams running.")
	streamLimitSummaryBare  = def("playback.stream_limit.summary_no_limit", "Plays were refused because the server already had as many streams running as it allows.")
	budgetSummarySearches   = def("indexer.budget.summary_searches", "{name} allows {limit} searches a day and they are used up. Ether won't use it again until the limit resets.")
	budgetSummaryDownloads  = def("indexer.budget.summary_downloads", "{name} allows {limit} downloads a day and they are used up. Ether won't use it again until the limit resets.")
	budgetSummaryBare       = def("indexer.budget.summary_no_limit", "{name} has used up what it allows in a day. Ether won't use it again until the limit resets.")
	indexerFailingSummary   = def("indexer.failing.summary", "Many requests to {name} failed in a short time. Its address, key or account may need attention.")
	indexerFailingStatus    = def("indexer.failing.summary_status", "Many requests to {name} failed in a short time. It answered with error {status}. Its address, key or account may need attention.")
	saturatedSummary        = def("provider.saturated.summary", "Every connection your {name} plan allows ({max}) was busy, so some video had to wait.")
	saturatedSummaryBare    = def("provider.saturated.summary_no_max", "Every connection your {name} plan allows was busy, so some video had to wait.")
	debridSummary           = defN("provider.debrid_failed.summary", "{name} couldn't get {count} title ready to play.", "{name} couldn't get {count} titles ready to play.")
	inputLostSummary        = def("livetv.input_lost.summary", "{name} stopped sending video and didn't come back after several tries. There is no backup source for it.")
	inputLostBackup         = def("livetv.input_lost.summary_backup", "{name} stopped sending video and didn't come back after several tries. Ether switched to its backup source.")
	inputStalledSummary     = defN("livetv.input_stalled.summary", "{name} stopped sending video for a moment {count} time.", "{name} stopped sending video for a moment {count} times.")
	liveLimitSummary        = def("livetv.provider_limit.summary", "{name} lets you watch {max} channels at once and all were in use, so another channel couldn't start.")
	liveLimitSummaryBare    = def("livetv.provider_limit.summary_no_max", "Every channel {name} lets you watch at once was in use, so another channel couldn't start.")
	guideSummary            = def("livetv.guide.summary", "Ether couldn't download new guide data from {name}. Viewers may see old or missing programmes.")
	guideSummaryStale       = defN("livetv.guide.summary_stale", "Ether couldn't download new guide data from {name}. It is {count} hour old. Viewers may see old or missing programmes.", "Ether couldn't download new guide data from {name}. It is {count} hours old. Viewers may see old or missing programmes.")
	metadataHeadline        = defN("library.metadata.headline", "{name} couldn't fill in details for {count} title", "{name} couldn't fill in details for {count} titles")
	pluginJobSummary        = def("plugin.job.summary", "The {name} plugin's task “{job}” failed more than once.")
	pluginJobSummaryBare    = def("plugin.job.summary_no_job", "A background task of the {name} plugin failed more than once.")
	dbFolderSummary         = def("system.database_shared_folder.summary", "The shared folder ({name}) can interrupt library updates. Move Ether's data folder to a local disk for reliable storage.")
	dockerDBFolderSummary   = def("system.database_shared_folder.summary_docker", "The shared folder ({name}) can interrupt library updates. Move /config to a named Docker volume for reliable storage.")
	diskSummary             = def("system.disk_low.summary", "{name} is {percent}% full. When it fills up, Ether can't save settings, backups or video.")
	diskSummaryBare         = def("system.disk_low.summary_no_percent", "{name} is almost full. When it fills up, Ether can't save settings, backups or video.")
	flowHeadline            = def("flows.failed.headline", "{name} keeps failing")
	flowHeadlineOff         = def("flows.failed.headline_disabled", "{name} was turned off after failing")
	flowSummary             = defN("flows.failed.summary", "The flow {name} didn't finish {count} time.", "The flow {name} didn't finish {count} times.")
	signInSummary           = defN("auth.sign_in_failures.summary", "Someone tried to sign in as {name} and failed {count} time in a short time. It may be a forgotten password, or someone guessing.", "Someone tried to sign in as {name} and failed {count} times in a short time. It may be a forgotten password, or someone guessing.")
	crashedHeadline         = def("server.crashed.headline", "Ether stopped unexpectedly")
	hostRestartedHeadline   = def("server.host_restarted.headline", "The computer Ether runs on restarted unexpectedly")
	serverStartedAgain      = def("server.crashed.done.restarted", "Started again")
	serverCheckUpdates      = def("server.crashed.fix.updates", "Check for updates")
	crashedHeadlineMany     = defN("server.crashed.headline_repeated", "Ether stopped unexpectedly {count} time", "Ether stopped unexpectedly {count} times")
	healthHeadline          = def("system.health.headline", "{name} needs attention")
	healthSummary           = def("system.health.summary", "{name} reported a problem.")
	recordedHeadline        = def("recorded.headline", "You recorded a problem")
	recordedOn              = def("recorded.headline_device", "You recorded a problem on {name}")
	serverErrorSummary      = defN("server.error.summary", "Ether logged this error {count} time: {message}", "Ether logged this error {count} times: {message}")
	rateLimitSummary        = def("source.rate_limit.summary", "{name} asked Ether to slow down. Ether will try this account again at {time}.")
	throttledSummary        = defN("provider.throttled.summary", "{name} refused requests because too many arrived too quickly, so {count} Play couldn't start.", "{name} refused requests because too many arrived too quickly, so {count} Plays couldn't start.")
	rejectedSummary         = defN("playback.releases_rejected.summary", "Ether found versions of {name}, but none of them matched, so {count} Play couldn't start.", "Ether found versions of {name}, but none of them matched, so {count} Plays couldn't start.")
	genericHeadline         = def("generic.headline", "Something needs attention")
	genericSummary          = def("generic.summary", "Ether noticed something going wrong.")
)

// recordedSummaries say what the owner recorded, by the category they picked.
var recordedSummaries = map[string]template{
	"playback":  def("recorded.summary.playback", "You recorded a problem with playback. The timeline shows what the device and Ether did while you recorded."),
	"picture":   def("recorded.summary.picture", "You recorded a problem with the picture. The timeline shows what the device and Ether did while you recorded."),
	"subtitles": def("recorded.summary.subtitles", "You recorded a problem with subtitles. The timeline shows what the device and Ether did while you recorded."),
	"library":   def("recorded.summary.library", "You recorded a problem with the library. The timeline shows what the device and Ether did while you recorded."),
	"other":     def("recorded.summary.other", "You recorded a problem. The timeline shows what the device and Ether did while you recorded."),
}

// fixed is a headline or summary that only uses the subject's name.
func fixed(tp template) func(*record) text {
	return func(r *record) text { return tp.with("name", r.Subject.Name) }
}

// withFact picks full when the fact is known and bare otherwise.
func withFact(full, bare template, param, fact string, extra ...any) func(*record) text {
	return func(r *record) text {
		if v := r.Facts[fact]; v != "" {
			return full.with(append([]any{"name", r.Subject.Name, param, v}, extra...)...)
		}
		return bare.with(append([]any{"name", r.Subject.Name}, extra...)...)
	}
}

func counted(tp template, n func(*record) int) func(*record) text {
	return func(r *record) text { return tp.with("name", r.Subject.Name, "count", n(r)) }
}

func occurrences(r *record) int { return r.Occurrences }

var (
	groupedStartHeadline = def("playback.never_started.grouped_headline", "Couldn't start playing ({count} attempts): {reason}")
	groupedStopHeadline  = def("playback.failed.grouped_headline", "Stopped playing ({count} attempts): {reason}")
	fixQualityProfile    = def("playback.fix.quality_profile", "Change the quality profile")
)

func problemHeadline(r *record) text {
	if r.Subject.Kind == "cause" {
		tp := groupedStartHeadline
		if r.Type == TypePlaybackFailed {
			tp = groupedStopHeadline
		}
		return tp.with("count", r.Affected.Plays, "reason", r.Facts["reason"])
	}
	sp := displayedSpec(r)
	result := sp.headline(r)
	copy := *r
	if first, size := utf8.DecodeRuneInString(r.Subject.Name); size != 0 && strings.HasPrefix(result.english, r.Subject.Name) {
		copy.Subject.Name = string(unicode.ToUpper(first)) + r.Subject.Name[size:]
		return sp.headline(&copy)
	}
	return result
}

func displayedSpec(r *record) spec {
	if r.Type == TypeIndexerOutage && r.Facts["requestFailure"] != "" && r.Facts["paused"] == "" {
		return specFor(TypeIndexerFailing)
	}
	if r.Type == TypePluginHealth && r.Facts["job"] != "" && r.Facts["unhealthy"] == "" {
		return specFor(TypePluginJob)
	}
	return specFor(r.Type)
}

func problemSummary(r *record) text {
	if r.Subject.Kind == "cause" {
		return text{english: r.Facts["reason"]}
	}
	return displayedSpec(r).summary(r)
}

func quietFor(typ string) time.Duration {
	switch typ {
	case TypePlaybackNeverStarted, TypePlaybackFailed, TypePlaybackSlowStart, TypeProviderSaturated:
		return 3 * time.Hour
	case TypeBackupFailed, TypeRecorded:
		return 7 * 24 * time.Hour
	}
	if d := specFor(typ).quiet; d > 0 {
		return d
	}
	return 24 * time.Hour
}

var triedOtherCopies = def("playback.never_started.done.tried_copies", "Tried other matching copies before giving up")

// catalog holds the recommendations for every problem type. The language
// model is optional: these are always shown.
var catalog = map[string]spec{
	TypePlaybackNeverStarted: {severity: Warning, quiet: 24 * time.Hour,
		headline: counted(neverStartedHeadline, titleCount),
		summary:  withFact(neverStartedSummary, neverStartedSummaryBare, "reason", "reason"),
		alreadyDone: []template{
			triedOtherCopies,
			def("playback.never_started.done.recorded", "Recorded each attempt in Activity › History"),
		},
		fixes: []fixSpec{
			link(def("playback.never_started.fix.history", "See these attempts in History"), "/activity/history"),
			link(fixCheckSources, "/sources"),
		},
	},
	TypePlaybackFailed: {severity: Warning, quiet: 24 * time.Hour,
		headline: counted(failedHeadline, titleCount),
		summary:  withFact(failedSummary, failedSummaryBare, "reason", "reason"),
		alreadyDone: []template{
			def("playback.failed.done.tried_switch", "Tried to switch to another copy before stopping"),
			def("playback.failed.done.recorded", "Recorded each Play in Activity › History"),
		},
		fixes: []fixSpec{
			link(def("playback.failed.fix.history", "See these Plays in History"), "/activity/history"),
			link(fixPlaybackSettings, "/playback"),
		},
	},
	TypePlaybackStalls: {severity: Warning, quiet: 6 * time.Hour,
		headline:    fixed(def("playback.stalls.headline", "{name} keeps pausing to buffer")),
		summary:     counted(stallsSummary, occurrences),
		alreadyDone: []template{def("playback.stalls.done.measured", "Kept the stream going and measured each pause")},
		fixes: []fixSpec{
			link(def("playback.stalls.fix.plays", "Look at this device's Plays"), "/activity/experience"),
			link(def("playback.stalls.fix.remote_quality", "Lower quality for remote viewers"), "/playback"),
		},
	},
	TypePlaybackSlowStart: {severity: Info, quiet: 24 * time.Hour,
		headline: fixed(def("playback.slow_start.headline", "{name} is slow to start playing")),
		summary: func(r *record) text {
			if n, _ := strconv.Atoi(r.Facts[factGaveUp]); n > 0 {
				return slowStartGaveUp.with("name", r.Subject.Name, "count", n)
			}
			return withFact(slowStartSummary, slowStartSummaryBare, "seconds", "seconds")(r)
		},
		alreadyDone: []template{def("playback.slow_start.done.measured", "Measured how long each Play took to start")},
		fixes:       []fixSpec{link(fixStartTimes, "/activity/experience"), link(fixCheckSources, "/sources")},
	},
	TypePlaybackFailover: {severity: Info, quiet: 24 * time.Hour,
		headline:    fixed(def("playback.failover.headline", "{name} keeps switching copies")),
		summary:     counted(failoverSummary, occurrences),
		alreadyDone: []template{def("playback.failover.done.switched", "Switched to a working copy each time so playback continued")},
		fixes:       []fixSpec{link(def("playback.failover.fix.copies", "Review copies of this title"), "/releases")},
	},
	TypePlaybackAdmission: {severity: Info, quiet: 24 * time.Hour,
		headline: fixed(def("playback.admission_denied.headline", "{name} keeps being turned away")),
		summary: func(r *record) text {
			return withFact(admissionSummary, admissionSummaryBare, "reason", "reason", "count", r.Occurrences)(r)
		},
		alreadyDone: []template{def("playback.admission_denied.done.applied", "Applied the viewer's rules as set")},
		fixes:       []fixSpec{link(def("playback.admission_denied.fix.rules", "Review this viewer's rules"), "/viewers")},
	},
	TypeStreamLimit: {severity: Info, quiet: 6 * time.Hour,
		headline:    fixed(def("playback.stream_limit.headline", "Viewers hit the stream limit")),
		summary:     withFact(streamLimitSummary, streamLimitSummaryBare, "limit", "limit"),
		alreadyDone: []template{def("playback.stream_limit.done.kept", "Kept the streams already running")},
		fixes:       []fixSpec{link(def("playback.stream_limit.fix.limit", "Change the stream limit"), "/playback")},
	},
	TypeTranscodeFallback: {severity: Warning, quiet: 24 * time.Hour,
		headline:    fixed(def("playback.transcode_fallback.headline", "{name} isn't working for video conversion")),
		summary:     fixed(def("playback.transcode_fallback.summary", "Ether tried to use {name} to convert video and it failed, so it used the processor instead. That works but uses much more power and allows fewer streams at once.")),
		alreadyDone: []template{def("playback.transcode_fallback.done.processor", "Switched to processor conversion so playback continued")},
		fixes:       []fixSpec{link(def("playback.transcode_fallback.fix.settings", "Check video conversion settings"), "/playback")},
	},
	TypeIndexerOutage: {severity: Warning,
		headline: fixed(def("indexer.outage.headline", "{name} isn't answering")),
		summary:  fixed(def("indexer.outage.summary", "Searches to {name} kept failing, so Ether paused it. New titles may not be found until it works again.")),
		alreadyDone: []template{
			def("indexer.outage.done.paused", "Paused searches to this indexer"),
			doneOtherIndexers,
			def("indexer.outage.done.retry", "Will try it again by itself"),
		},
		fixes: []fixSpec{link(fixIndexerSettings, "/sources/indexers")},
	},
	TypeIndexerFailing: {severity: Warning, quiet: 6 * time.Hour,
		headline:    fixed(def("indexer.failing.headline", "Searches to {name} keep failing")),
		summary:     withFact(indexerFailingStatus, indexerFailingSummary, "status", "status"),
		alreadyDone: []template{doneOtherIndexers},
		fixes:       []fixSpec{link(fixIndexerSettings, "/sources/indexers")},
	},
	TypeIndexerBudget: {severity: Warning, quiet: 24 * time.Hour,
		headline: fixed(def("indexer.budget.headline", "{name} reached its daily limit")),
		summary: func(r *record) text {
			full := budgetSummarySearches
			if r.Facts["metric"] == "grabs" {
				full = budgetSummaryDownloads
			}
			return withFact(full, budgetSummaryBare, "limit", "limit")(r)
		},
		alreadyDone: []template{def("indexer.budget.done.stopped", "Stopped using this indexer until its limit resets"), doneOtherIndexers},
		fixes:       []fixSpec{link(fixIndexerUsage, "/sources/usage"), link(fixIndexerSettings, "/sources/indexers")},
	},
	TypeIndexerRateLimited: {severity: Info, quiet: 6 * time.Hour,
		headline:    fixed(def("indexer.rate_limited.headline", "{name} keeps asking Ether to slow down")),
		summary:     withFact(rateLimitSummary, def("indexer.rate_limited.summary", "{name} refused requests because too many arrived too quickly."), "time", "retryTime"),
		alreadyDone: []template{def("indexer.rate_limited.done.waited", "Waited before asking again")},
		fixes:       []fixSpec{link(fixIndexerUsage, "/sources/usage")},
	},
	TypeProviderAuth: {severity: Critical,
		headline:    fixed(def("provider.auth.headline", "{name} rejected Ether's sign-in")),
		summary:     fixed(def("provider.auth.summary", "{name} won't accept the saved account details, so nothing can be played through it. The password or key may have changed, or the account may have expired.")),
		alreadyDone: []template{def("provider.auth.done.stopped", "Stopped using this provider so other sources are tried first")},
		fixes:       []fixSpec{link(fixAccountDetails, providerHref)},
	},
	TypeProviderOutage: {severity: Critical,
		headline:    fixed(def("provider.outage.headline", "{name} is down")),
		summary:     fixed(def("provider.outage.summary", "{name} stopped responding. Titles that need it can't play until it's back.")),
		alreadyDone: []template{doneOtherProviders, def("provider.outage.done.checking", "Will keep checking it by itself")},
		fixes:       []fixSpec{link(fixProviderSettings, providerHref)},
	},
	TypeProviderQuota: {severity: Warning, quiet: 24 * time.Hour,
		headline:    fixed(def("provider.quota.headline", "{name} ran out of its allowance")),
		summary:     fixed(def("provider.quota.summary", "Your {name} account has used everything its plan allows for now.")),
		alreadyDone: []template{doneOtherProviders},
		fixes:       []fixSpec{link(fixProviderSettings, providerHref)},
	},
	TypeProviderPlaybackTimeout: {severity: Warning, quiet: 5 * time.Minute,
		headline:    fixed(def("provider.playback_timeout.headline", "{name} took too long to respond")),
		summary:     fixed(def("provider.playback_timeout.summary", "Ether waited too long for video from {name}. This can pause playback.")),
		alreadyDone: []template{def("provider.playback_timeout.done.recorded", "Recorded the delay")},
		fixes:       []fixSpec{link(fixProviderSettings, providerHref)},
	},
	TypeProviderSaturated: {severity: Warning, quiet: 6 * time.Hour,
		headline:    fixed(def("provider.saturated.headline", "{name} ran out of connections")),
		summary:     withFact(saturatedSummary, saturatedSummaryBare, "max", "max"),
		alreadyDone: []template{def("provider.saturated.done.shared", "Shared the connections between the streams that needed them")},
		fixes:       []fixSpec{link(fixProviderSettings, "/sources/usenet")},
	},
	TypeDebridFailed: {severity: Warning, quiet: 24 * time.Hour,
		headline:    fixed(def("provider.debrid_failed.headline", "{name} keeps failing to prepare titles")),
		summary:     counted(debridSummary, titleCount),
		alreadyDone: []template{def("provider.debrid_failed.done.other_copies", "Tried other copies of each title")},
		fixes:       []fixSpec{link(fixDebridSettings, "/sources/debrid")},
	},
	TypeLiveInputLost: {severity: Warning,
		headline: fixed(def("livetv.input_lost.headline", "{name} lost its signal")),
		summary: func(r *record) text {
			if r.Facts["hasBackup"] == "true" {
				return inputLostBackup.with("name", r.Subject.Name)
			}
			return inputLostSummary.with("name", r.Subject.Name)
		},
		alreadyDone: []template{
			def("livetv.input_lost.done.reconnected", "Reconnected several times"),
			def("livetv.input_lost.done.backup", "Switched to a backup source when one was set up"),
		},
		fixes: []fixSpec{link(fixChannels, "/livetv/channels")},
	},
	TypeLiveInputStalled: {severity: Info, quiet: 6 * time.Hour,
		headline:    fixed(def("livetv.input_stalled.headline", "{name} keeps stalling")),
		summary:     counted(inputStalledSummary, occurrences),
		alreadyDone: []template{def("livetv.input_stalled.done.reconnected", "Reconnected each time")},
		fixes:       []fixSpec{link(fixChannels, "/livetv/channels")},
	},
	TypeLiveDegraded: {severity: Info, quiet: 24 * time.Hour,
		headline:    fixed(def("livetv.source_degraded.headline", "{name} has a poor picture")),
		summary:     fixed(def("livetv.source_degraded.summary", "Video from {name} often arrives damaged or freezes. Another source for this channel may work better.")),
		alreadyDone: []template{def("livetv.source_degraded.done.measured", "Kept the channel playing and measured the damage")},
		fixes:       []fixSpec{link(fixChannels, "/livetv/channels")},
	},
	TypeLiveProviderAuth: {severity: Critical, quiet: 24 * time.Hour,
		headline:    fixed(def("livetv.provider_auth.headline", "{name} rejected Ether's sign-in")),
		summary:     fixed(def("livetv.provider_auth.summary", "{name} won't accept the saved account details, so its channels can't play.")),
		alreadyDone: []template{def("livetv.provider_auth.done.stopped", "Stopped tuning channels from this provider")},
		fixes:       []fixSpec{link(fixAccountDetails, "/sources/iptv")},
	},
	TypeLiveProviderLimit: {severity: Warning, quiet: 6 * time.Hour,
		headline:    fixed(def("livetv.provider_limit.headline", "{name} has no free connections")),
		summary:     withFact(liveLimitSummary, liveLimitSummaryBare, "max", "max"),
		alreadyDone: []template{def("livetv.provider_limit.done.kept", "Kept the channels already playing")},
		fixes:       []fixSpec{link(def("livetv.provider_limit.fix.limit", "Change the connection limit"), "/sources/iptv")},
	},
	TypeLiveGuide: {severity: Warning, action: ActionRefreshGuide,
		headline: fixed(def("livetv.guide.headline", "The guide from {name} isn't updating")),
		summary: func(r *record) text {
			if h, err := strconv.Atoi(r.Facts["staleHours"]); err == nil && h > 0 {
				return guideSummaryStale.with("name", r.Subject.Name, "count", h)
			}
			return guideSummary.with("name", r.Subject.Name)
		},
		alreadyDone: []template{def("livetv.guide.done.kept", "Kept showing the last guide it had"), doneTryAgain},
		fixes:       []fixSpec{link(def("livetv.guide.fix.guide_data", "Open guide data"), "/livetv/guide-data")},
	},
	TypeLibrarySync: {severity: Warning,
		headline: fixed(def("library.sync.headline", "{name} couldn't be updated")),
		summary:  fixed(def("library.sync.summary", "Ether tried to update {name} and it failed. New titles won't appear until an update works.")),
		alreadyDone: []template{
			def("library.sync.done.kept", "Kept everything already in the library"),
			def("library.sync.done.next_update", "Will try again on the next update"),
		},
		fixes: []fixSpec{link(def("library.sync.fix.libraries", "Open libraries"), "/libraries")},
	},
	TypeMetadata: {severity: Info, quiet: 24 * time.Hour,
		headline: counted(metadataHeadline, titleCount),
		summary:  fixed(def("library.metadata.summary", "Posters, descriptions or episode lists may be missing because {name} didn't answer.")),
		alreadyDone: []template{
			def("library.metadata.done.kept", "Kept the details it already had"),
			def("library.metadata.done.later", "Will try again later"),
		},
		fixes: []fixSpec{link(def("library.metadata.fix.settings", "Open metadata settings"), "/metadata")},
	},
	TypePluginHealth: {severity: Warning,
		headline:    fixed(def("plugin.health.headline", "{name} stopped working")),
		summary:     fixed(def("plugin.health.summary", "The {name} plugin isn't responding properly. What it adds to Ether may be missing.")),
		alreadyDone: []template{def("plugin.health.done.restarted", "Restarted the plugin")},
		fixes:       []fixSpec{link(fixPlugins, "/plugins")},
	},
	TypePluginJob: {severity: Warning, quiet: 24 * time.Hour,
		headline:    fixed(def("plugin.job.headline", "{name} keeps failing a task")),
		summary:     withFact(pluginJobSummary, pluginJobSummaryBare, "job", "job"),
		alreadyDone: []template{def("plugin.job.done.schedule", "Will run the task again on schedule")},
		fixes:       []fixSpec{link(fixPlugins, "/plugins")},
	},
	TypeBackupFailed: {severity: Critical, action: ActionBackupNow,
		headline:    fixed(def("backup.failed.headline", "Backups are failing")),
		summary:     fixed(def("backup.failed.summary", "Ether couldn't save a backup. If something goes wrong with the server, recent changes could be lost.")),
		alreadyDone: []template{def("backup.failed.done.kept", "Kept your older backups"), doneTryAgain},
		fixes:       []fixSpec{link(fixBackups, "/maintenance/backups")},
	},
	TypeCacheFull: {severity: Warning,
		headline:    fixed(def("cache.full.headline", "The cache is full")),
		summary:     fixed(def("cache.full.summary", "The space set aside for the cache is used up, so Ether has to throw away older video to make room. Starting titles may be slower.")),
		alreadyDone: []template{def("cache.full.done.oldest", "Removed the oldest cached video first")},
		fixes:       []fixSpec{link(fixCacheSize, "/cache")},
	},
	TypeDBSharedFolder: {severity: Warning,
		headline: fixed(def("system.database_shared_folder.headline", "Ether's database is on a shared folder")),
		summary: func(r *record) text {
			if r.Facts["docker"] == "true" {
				return dockerDBFolderSummary.with("name", r.Subject.Name)
			}
			return dbFolderSummary.with("name", r.Subject.Name)
		},
		alreadyDone: []template{def("system.database_shared_folder.done.safer_settings", "Switched to safer database settings for this folder")},
		fixes:       []fixSpec{link(def("system.database_shared_folder.fix.guide", "Open the storage setup guide"), "https://github.com/braedonsaunders/ether/blob/main/docs/install.md#docker")},
	},
	TypeDiskLow: {severity: Critical, quiet: 6 * time.Hour,
		headline: fixed(def("system.disk_low.headline", "{name} is almost full")),
		summary: func(r *record) text {
			if p := trimFloat(r.Facts["percent"]); p != "" {
				return diskSummary.with("name", r.Subject.Name, "percent", p)
			}
			return diskSummaryBare.with("name", r.Subject.Name)
		},
		alreadyDone: []template{def("system.disk_low.done.running", "Kept running normally for now")},
		fixes:       []fixSpec{link(fixCacheSize, "/cache"), link(fixBackups, "/maintenance/backups")},
	},
	TypeNodeLost: {severity: Critical,
		headline:    fixed(def("cluster.node_lost.headline", "{name} went offline")),
		summary:     fixed(def("cluster.node_lost.summary", "{name} stopped checking in with the other servers. Its work moved to the servers still running.")),
		alreadyDone: []template{def("cluster.node_lost.done.moved", "Moved work to the servers still running")},
		fixes:       []fixSpec{link(fixServers, "/cluster")},
	},
	TypeDatabase: {severity: Critical,
		headline: fixed(def("cluster.database.headline", "The shared database is unreachable")),
		summary:  fixed(def("cluster.database.summary", "Ether couldn't reach its shared database. Changes are held and saved once it is back.")),
		alreadyDone: []template{
			def("cluster.database.done.held", "Held changes to save later"),
			def("cluster.database.done.playback", "Kept playback going where possible"),
		},
		fixes: []fixSpec{link(fixServers, "/cluster")},
	},
	TypeFlowFailed: {severity: Warning, quiet: 24 * time.Hour,
		headline: func(r *record) text {
			if r.Facts["disabled"] == "true" {
				return flowHeadlineOff.with("name", r.Subject.Name)
			}
			return flowHeadline.with("name", r.Subject.Name)
		},
		summary:     counted(flowSummary, occurrences),
		alreadyDone: []template{def("flows.failed.done.recorded", "Recorded each run")},
		fixes:       []fixSpec{link(def("flows.failed.fix.flow", "Open this flow"), flowHref)},
	},
	TypeSignInFailures: {severity: Warning, quiet: 6 * time.Hour,
		headline:    fixed(def("auth.sign_in_failures.headline", "Many failed sign-ins as {name}")),
		summary:     counted(signInSummary, occurrences),
		alreadyDone: []template{def("auth.sign_in_failures.done.slowed", "Slowed down further sign-in attempts")},
		fixes:       []fixSpec{link(def("auth.sign_in_failures.fix.security", "Review sign-in security"), "/viewers/security")},
	},
	TypeServerCrashed: {severity: Critical, quiet: 24 * time.Hour,
		headline: func(r *record) text {
			if r.Occurrences > 1 {
				return crashedHeadlineMany.with("count", r.Occurrences)
			}
			return crashedHeadline.with()
		},
		summary: fixed(def("server.crashed.summary", "The server process ended without a normal shutdown and was started again. Anyone watching at the time was interrupted.")),
		alreadyDone: []template{
			serverStartedAgain,
			def("server.crashed.done.alerted", "Sent Server crashed to the destinations that want it"),
		},
		fixes: []fixSpec{
			link(def("server.crashed.fix.alerts", "Choose who gets crash alerts"), "/notifications/channels"),
			link(serverCheckUpdates, "/maintenance/updates"),
		},
	},
	TypeHostRestarted: {severity: Warning, quiet: 24 * time.Hour,
		headline:    fixed(hostRestartedHeadline),
		summary:     fixed(hostRestartedHeadline),
		alreadyDone: []template{serverStartedAgain},
		fixes:       []fixSpec{link(serverCheckUpdates, "/maintenance/updates")},
	},
	TypeHeartbeat: {severity: Warning,
		headline:    fixed(def("server.heartbeat.headline", "The uptime heartbeat isn't getting through")),
		summary:     fixed(def("server.heartbeat.summary", "Ether pings your uptime monitor once a minute and the pings are failing. Your monitor may report Ether as down when it isn't.")),
		alreadyDone: []template{def("server.heartbeat.done.retrying", "Kept trying every minute")},
		fixes:       []fixSpec{link(def("server.heartbeat.fix.address", "Check the heartbeat address"), "/problems?checks=1")},
	},
	TypeViewerRelease: {
		severity: Warning,
		headline: func(r *record) text {
			return viewerReleaseHeadline.with("name", r.Subject.Name)
		},
		summary: func(r *record) text {
			return viewerReleaseSummary.with("name", r.Facts["releaseName"])
		},
		alreadyDone: []template{viewerReleaseSaved},
		fixes:       []fixSpec{link(viewerReleaseBlocklist, "/releases/blocklist")},
		action:      ActionBlockRelease,
	},
	TypeRecorded: {severity: Warning,
		headline: func(r *record) text {
			if r.Subject.Name != "" {
				return recordedOn.with("name", r.Subject.Name)
			}
			return recordedHeadline.with()
		},
		summary: func(r *record) text {
			if tp, ok := recordedSummaries[r.Facts["category"]]; ok {
				return tp.with()
			}
			return recordedSummaries["other"].with()
		},
		alreadyDone: []template{
			def("recorded.done.timeline", "Saved what the device and Ether did while you recorded"),
			def("recorded.done.logs", "Kept the server's log lines from the recording"),
		},
		fixes: []fixSpec{link(def("recorded.fix.logs", "Open the server logs"), "/problems/logs")},
	},
	TypeHealth: {severity: Warning,
		headline: fixed(healthHeadline),
		summary: func(r *record) text {
			// A health check's own wording is English only; the console
			// shows it as sent.
			if s := r.Facts["summary"]; s != "" {
				return text{english: s}
			}
			return healthSummary.with("name", r.Subject.Name)
		},
		alreadyDone: []template{def("system.health.done.checking", "Kept checking it")},
		fixes:       []fixSpec{link(def("system.health.fix.dashboard", "Open the dashboard"), "/")},
	},
	TypeServerError: {severity: Warning, quiet: 24 * time.Hour,
		headline: fixed(def("server.error.headline", "The same error keeps coming up in {name}")),
		summary: func(r *record) text {
			n, _ := strconv.Atoi(r.Facts[factTally])
			return serverErrorSummary.with("count", max(n, r.Occurrences), "message", r.Facts["message"])
		},
		alreadyDone: []template{def("server.error.done.saved", "Saved the log lines from around each time it happened")},
		fixes:       []fixSpec{link(def("server.error.fix.logs", "Open the logs"), "/problems/logs")},
	},
	TypeProviderThrottled: {severity: Warning, quiet: 6 * time.Hour,
		headline: fixed(def("provider.throttled.headline", "{name} asked Ether to slow down")),
		summary: func(r *record) text {
			if at := r.Facts["retryTime"]; at != "" {
				return rateLimitSummary.with("name", r.Subject.Name, "time", at)
			}
			return counted(throttledSummary, plays)(r)
		},
		alreadyDone: []template{def("provider.throttled.done.waited", "Waited before asking again"), doneOtherProviders},
		fixes:       []fixSpec{link(fixDebridSettings, "/sources/debrid")},
	},
	TypeReleasesRejected: {severity: Warning, quiet: 24 * time.Hour,
		headline:    fixed(def("playback.releases_rejected.headline", "No version of {name} could be played")),
		summary:     counted(rejectedSummary, plays),
		alreadyDone: []template{def("playback.releases_rejected.done.checked", "Checked every version it found")},
		fixes: []fixSpec{
			link(def("playback.releases_rejected.fix.versions", "Review versions of this title"), "/releases"),
			link(fixPlaybackSettings, "/playback"),
		},
	},
}

func plays(r *record) int { return max(1, r.Affected.Plays) }

// Markers in fix hrefs filled from the problem.
const (
	providerHref = "{provider}"
	flowHref     = "{flow}"
)

func specFor(typ string) spec {
	if sp, ok := catalog[typ]; ok {
		return sp
	}
	return spec{severity: Warning,
		headline: func(r *record) text {
			if r.Subject.Name == "" {
				return genericHeadline.with()
			}
			return healthHeadline.with("name", r.Subject.Name)
		},
		summary: fixed(genericSummary),
	}
}

// alreadyDoneFor is the "What Ether already did" list.
func alreadyDoneFor(sp spec) []Line {
	out := make([]Line, 0, len(sp.alreadyDone)+1)
	for _, tp := range sp.alreadyDone {
		out = append(out, tp.with().line())
	}
	return out
}

// fixesFor resolves hrefs and adds the action fix when it can run.
func (s *Service) fixesFor(r *record) []Fix {
	sp := displayedSpec(r)
	if r.Subject.Kind == "cause" {
		switch r.Facts["cause"] {
		case "quality_profile", "required_audio_missing":
			sp.fixes = []fixSpec{link(fixQualityProfile, "/releases/profiles")}
		case "video_conversion_off":
			sp.fixes = catalog[TypeTranscodeFallback].fixes
		case "no_sources", "search_paused", "indexer_budget_exhausted", "source_budget_exhausted":
			sp.fixes = []fixSpec{link(fixIndexerSettings, "/sources/indexers")}
		case "provider_sign_in_failed":
			sp.fixes = []fixSpec{link(fixAccountDetails, "/sources")}
		case "download_service_busy", "download_limit", "download_refused":
			sp.fixes = []fixSpec{link(fixDebridSettings, "/sources/debrid")}
		case "provider_stream_limit":
			sp.fixes = []fixSpec{link(fixProviderSettings, "/sources/usenet")}
		case "pinned_release_failed", "version_unavailable", "no_matching_version", "release_identity_rejected", "unsupported_archive", "source_missing", "source_damaged":
			sp.fixes = catalog[TypeReleasesRejected].fixes[:1]
		}
	}
	out := make([]Fix, 0, len(sp.fixes)+1)
	if sp.action != "" && r.Status == StatusOpen {
		if _, ok := s.opts.Actions[sp.action]; ok {
			out = append(out, Fix{Line: actionLabels[sp.action].with().line(), Kind: "action", Action: sp.action,
				Href: "/ether/api/problems/" + url.PathEscape(r.ID) + "/actions/" + sp.action})
		}
	}
	for _, f := range sp.fixes {
		href := f.href
		switch href {
		case providerHref:
			href = "/sources/usenet"
			if strings.Contains(strings.ToLower(r.Facts["kind"]), "debrid") {
				href = "/sources/debrid?provider=" + url.QueryEscape(r.Subject.ID)
			}
		case flowHref:
			href = "/flows/" + url.PathEscape(r.Subject.ID)
		}
		if r.Type == TypeDebridFailed && href == "/sources/debrid" {
			href += "?provider=" + url.QueryEscape(r.Subject.ID)
		}
		if r.Type == TypePluginHealth && href == "/plugins" {
			href += "?plugin=" + url.QueryEscape(r.Subject.ID)
		}
		out = append(out, Fix{Line: f.label.with().line(), Href: href, Kind: "link"})
	}
	return out
}

func titleCount(r *record) int {
	if n := len(r.Affected.Titles); n > 0 {
		return n
	}
	return max(1, r.Occurrences)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	if one == "time" && n == 2 {
		return "twice"
	}
	return strconv.Itoa(n) + " " + many
}
