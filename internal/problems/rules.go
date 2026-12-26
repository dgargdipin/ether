package problems

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/events"
)

// Occurrence is one sighting of a problem, built from an event or reported
// directly (heartbeat, a crash found at start, slow starts).
type Occurrence struct {
	Type    string
	Subject Subject
	At      time.Time
	// Text is the plain-language timeline line.
	Text string
	// Detail is technical detail shown under the line.
	Detail map[string]string
	// Facts update the problem's remembered facts (used by summaries).
	Facts  map[string]string
	Viewer *Ref
	Device *Ref
	Title  *TitleRef
	// Play counts this occurrence as one affected Play.
	Play        bool
	interrupted []InterruptedPlay
	// attemptID identifies a single Play even when several requests fail.
	attemptID string
	prior     *Occurrence
	logLines  []LogLine
	// Correlate are values (session id, indexer name, title key) whose log
	// lines belong to this occurrence.
	Correlate []string
	// Scopes turn on extra detail logging for a repeated problem.
	Scopes []string
	// Count is how many signals this occurrence stands for (thresholds).
	Count     int
	threshold int
	window    time.Duration
	// Tally adds to the problem's running count of repeats (server errors
	// read from the log, counted per scan).
	Tally int
	// GaveUp marks a Play the viewer left before the picture came up.
	GaveUp bool
}

// Recovery resolves the open problem of Type for SubjectID.
type Recovery struct {
	Type      string
	SubjectID string
	Text      string
}

// payload is a decoded event payload with dotted-path accessors.
type payload map[string]any

func decode(ev events.Envelope) payload {
	var p payload
	_ = json.Unmarshal(ev.Payload, &p)
	if p == nil {
		p = payload{}
	}
	return p
}

func (p payload) str(path string) string {
	var cur any = map[string]any(p)
	for part := range strings.SplitSeq(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = m[part]
	}
	switch v := cur.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	}
	return ""
}

func (p payload) num(path string) float64 {
	f, _ := strconv.ParseFloat(p.str(path), 64)
	return f
}

// firstOf returns the first non-empty value.
func (p payload) firstOf(paths ...string) string {
	for _, path := range paths {
		if v := p.str(path); v != "" {
			return v
		}
	}
	return ""
}

// detail keeps the named payload fields that are set.
func (p payload) detail(fields ...string) map[string]string {
	out := map[string]string{}
	for _, f := range fields {
		if v := p.str(f); v != "" && v != "0" {
			out[f] = clip(v, 300)
		}
	}
	return out
}

func (p payload) device() *Ref {
	id := p.firstOf("client.id", "client.name")
	name := p.firstOf("client.name", "client.product", "client.platform")
	if id == "" && name == "" {
		return nil
	}
	return &Ref{ID: cmp.Or(id, name), Name: cmp.Or(name, "A device")}
}

func (p payload) viewer() *Ref {
	id := p.firstOf("viewer.id", "viewerId")
	name := p.firstOf("viewer.displayName", "viewer.username", "username")
	if (id == "" || id == "0") && name == "" {
		return nil
	}
	return &Ref{ID: cmp.Or(id, name), Name: cmp.Or(name, "Viewer "+id)}
}

func (p payload) title() *TitleRef {
	key := p.str("titleKey")
	name := p.firstOf("showTitle", "titleName")
	if p.str("showTitle") != "" && p.num("season") > 0 {
		name = fmt.Sprintf("%s S%02dE%02d", p.str("showTitle"), int(p.num("season")), int(p.num("episode")))
	}
	if key == "" && name == "" {
		return nil
	}
	return &TitleRef{Key: cmp.Or(key, name), Title: cmp.Or(name, "A title")}
}

// policy reasons are the owner's own rules working as intended, not problems.
var policyReasons = map[string]bool{
	"unreleased": true, "content_rating": true, "content_policy": true, "bedtime": true, "access_denied": true,
}

type rule struct {
	// threshold opens a problem only after this many signals in window.
	threshold int
	window    time.Duration
	build     func(ev events.Envelope, p payload) (Occurrence, bool)
}

// rules maps event types to the problems they signal.
var rules = map[string]rule{
	events.EventPlaybackSessionFailed: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		if p.str("reasonCode") == "source_cooldown" || policyReasons[p.str("reasonCode")] {
			return Occurrence{}, false
		}
		dev := p.device()
		o := Occurrence{
			Type: TypePlaybackFailed, Device: dev, Viewer: p.viewer(), Title: p.title(), Play: true,
			Detail:    p.detail("reasonCode", "reason", "stage", "error", "indexer", "releaseId", "playId", "sessionId", "client.product", "client.platform", "stream.delivery"),
			Facts:     map[string]string{"reason": p.firstOf("reason", "error"), "otherCopiesTried": cmp.Or(p.str("otherCopiesTried"), "false")},
			Correlate: []string{p.str("sessionId"), p.str("playId"), p.str("titleKey"), p.str("indexer")},
		}
		attempt := cmp.Or(p.firstOf("playId", "sessionId"), ev.ID)
		prefix := "stop:"
		if p.str("pictured") != "true" {
			o.Type = TypePlaybackNeverStarted
			attempt = cmp.Or(ev.Meta.PlaybackAttemptID, attempt)
			prefix = "start:"
		}
		if attempt == "" {
			// Events handled directly have no ID from the bus. Give each
			// one a stable claim so its prior occurrence is counted once.
			attempt = events.NewID()
		}
		o.attemptID = prefix + attempt
		o.Text = fmt.Sprintf("%s couldn't play %s: %s", deviceSubject(dev).Name, titleName(o.Title), cmp.Or(p.str("reason"), "the stream stopped"))
		if o.Type == TypePlaybackNeverStarted {
			o.Text = fmt.Sprintf("%s couldn't start %s: %s", deviceSubject(dev).Name, titleName(o.Title), cmp.Or(p.str("reason"), "it never began playing"))
		}
		if o.Title != nil {
			o.Scopes = []string{"title:" + p.str("titleKey")}
		}
		return o, true
	}},
	events.EventPlaybackStreamStalled: {threshold: 3, window: time.Hour, build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		dev := p.device()
		o := Occurrence{Type: TypePlaybackStalls, Subject: deviceSubject(dev), Device: dev, Viewer: p.viewer(), Title: p.title(),
			Detail:    p.detail("stallCount", "bufferMs", "positionMs", "stream.delivery", "stream.bitrateKbps", "network.location"),
			Facts:     map[string]string{"network": p.str("network.location")},
			Correlate: []string{p.str("sessionId"), p.str("playId")}}
		o.Text = fmt.Sprintf("%s paused to buffer during %s", o.Subject.Name, titleName(o.Title))
		return o, true
	}},
	events.EventPlaybackConcurrencyExceeded: {threshold: 2, window: time.Hour, build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		o := Occurrence{Type: TypeStreamLimit, Subject: Subject{Kind: "server", ID: "streams", Name: "Stream limit"}, Device: p.device(), Viewer: p.viewer(), Title: p.title(),
			Detail: p.detail("limit", "activeStreams", "activeTranscodes"), Facts: map[string]string{"limit": p.str("limit")}}
		o.Text = fmt.Sprintf("A Play was refused because %s streams were already running", cmp.Or(p.str("activeStreams"), "the maximum"))
		return o, true
	}},
	events.EventPlaybackTranscodeFallback: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		if p.str("toHWAccel") != "" {
			return Occurrence{}, false
		}
		hw := cmp.Or(p.str("fromHWAccel"), "hardware")
		reason := p.str("reason")
		// RTX Video selects ordinary FFmpeg for this seek before launching a native encoder.
		if hw == "nvenc-ngx-vsr" && p.str("toEncoder") == "ffmpeg" &&
			reason == "RTX Video: fractional-rate seek trimming disables native keyframe scheduling; ordinary transcoder required" {
			return Occurrence{}, false
		}
		o := Occurrence{Type: TypeTranscodeFallback, Subject: Subject{Kind: "encoder", ID: hw, Name: hwName(hw)}, Device: p.device(), Viewer: p.viewer(), Title: p.title(),
			Detail: p.detail("fromHWAccel", "toEncoder", "reason", "activeTranscodes", "sourceVideo"), Facts: map[string]string{"reason": reason},
			Correlate: []string{p.str("sessionId"), p.str("playId")}}
		// The complete failing command and FFmpeg's error, already redacted
		// by the transcoder: a support bundle must confirm the cause alone.
		if v := p.str("ffmpegError"); v != "" {
			o.Detail["ffmpegError"] = clip(Scrub(v), 1000)
		}
		if v := p.str("ffmpegArgs"); v != "" {
			o.Detail["ffmpegArgs"] = clip(Scrub(v), 6000)
		}
		o.Text = fmt.Sprintf("Video conversion fell back from %s to the processor: %s", hwName(hw), cmp.Or(reason, "the graphics chip failed"))
		return o, true
	}},
	events.EventIndexerServiceOutage: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := indexerSubject(p)
		o := Occurrence{Type: TypeIndexerOutage, Subject: s, Detail: p.detail("kind", "consecutiveFailures", "error"),
			Facts: map[string]string{"error": p.str("error"), "paused": "true"}, Correlate: []string{s.Name, s.ID}}
		o.Text = fmt.Sprintf("%s stopped answering after %s failed requests", s.Name, cmp.Or(p.str("consecutiveFailures"), "several"))
		return o, true
	}},
	events.EventIndexerRequestFailed: {threshold: 5, window: 15 * time.Minute, build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := indexerSubject(p)
		o := Occurrence{Type: TypeIndexerOutage, Subject: s, Detail: p.detail("kind", "statusCode", "error", "latencyMs"),
			Facts: map[string]string{"error": p.str("error"), "status": p.str("statusCode"), "requestFailure": "true"}, Correlate: []string{s.Name, s.ID}}
		o.Text = fmt.Sprintf("A %s request to %s failed", cmp.Or(p.str("kind"), "search"), s.Name)
		return o, true
	}},
	events.EventIndexerBudgetExhausted: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := indexerSubject(p)
		o := Occurrence{Type: TypeIndexerBudget, Subject: s, Detail: p.detail("metric", "used", "limit", "resetsAt"),
			Facts: map[string]string{"metric": p.str("metric"), "limit": p.str("limit"), "resetsAt": p.str("resetsAt")}, Correlate: []string{s.Name}}
		o.Text = fmt.Sprintf("%s used its daily allowance of %s %s", s.Name, cmp.Or(p.str("limit"), "all"), metricName(p.str("metric")))
		return o, true
	}},
	events.EventProviderAuthRejected: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := providerSubject(p)
		o := Occurrence{Type: TypeProviderAuth, Subject: s, Detail: p.detail("kind", "statusCode", "error"), Facts: map[string]string{"kind": p.str("kind")}, Correlate: []string{s.Name, s.ID}}
		o.Text = fmt.Sprintf("%s rejected Ether's sign-in", s.Name)
		return o, true
	}},
	events.EventProviderServiceOutage: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := providerSubject(p)
		o := Occurrence{Type: TypeProviderOutage, Subject: s, Detail: p.detail("kind", "error", "backoffSec"), Facts: map[string]string{"kind": p.str("kind")}, Correlate: []string{s.Name, s.ID}}
		o.Text = fmt.Sprintf("%s stopped responding", s.Name)
		return o, true
	}},
	events.EventIndexerRateLimited: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := indexerSubject(p)
		until := ev.OccurredAt.Add(time.Duration(p.num("retryAfterMs")) * time.Millisecond)
		return rateLimitOccurrence(TypeIndexerRateLimited, s, until), true
	}},
	events.EventProviderQuotaExhausted: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := providerSubject(p)
		if p.str("metric") == "rate_limit" {
			// Account cooldowns are also recorded for unattended calls.
			// A Play blocked by a cooldown reports its impact separately.
			if ev.Correlation.PlayID == "" {
				return Occurrence{}, false
			}
			until, err := time.Parse(time.RFC3339, p.str("resetsAt"))
			if err != nil {
				return Occurrence{}, false
			}
			return rateLimitOccurrence(TypeProviderThrottled, s, until), true
		}
		o := Occurrence{Type: TypeProviderQuota, Subject: s, Detail: p.detail("kind", "metric", "used", "limit"), Facts: map[string]string{"kind": p.str("kind"), "metric": p.str("metric")}, Correlate: []string{s.Name}}
		o.Text = fmt.Sprintf("%s ran out of its allowance", s.Name)
		return o, true
	}},
	events.EventSourceThrottlePlayAffected: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s, kind := throttleSubject(p)
		playID := ev.Correlation.PlayID
		until, err := time.Parse(time.RFC3339Nano, p.str("retryAt"))
		if kind == "" || playID == "" || err != nil {
			return Occurrence{}, false
		}
		o := rateLimitOccurrence(kind, s, until)
		o.Play = true
		o.Text = throttlePlayText
		o.attemptID = kind + ":" + s.ID + ":" + playID
		o.Detail = map[string]string{"playId": playID}
		if titleID := ev.Correlation.TitleID; titleID != "" {
			o.Title = &TitleRef{Key: titleID, Title: cmp.Or(p.str("titleName"), "A title")}
		}
		if id := ev.Correlation.ViewerID; id != 0 {
			o.Viewer = &Ref{ID: strconv.FormatInt(id, 10), Name: cmp.Or(p.str("viewerName"), "A viewer")}
		}
		if id := ev.Correlation.DeviceID; id != "" {
			o.Device = &Ref{ID: id, Name: cmp.Or(p.str("deviceName"), "A device")}
		}
		return o, true
	}},
	events.EventProviderPlaybackTimeout: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		playID := ev.Correlation.PlayID
		if playID == "" {
			return Occurrence{}, false
		}
		s := providerSubject(p)
		o := Occurrence{Type: TypeProviderPlaybackTimeout, Subject: s, Play: true,
			Detail: map[string]string{"playId": playID}, Correlate: []string{s.ID, s.Name, playID}}
		if ev.Correlation.TitleID != "" {
			o.Title = &TitleRef{Key: ev.Correlation.TitleID, Title: cmp.Or(p.str("titleName"), ev.Correlation.TitleID)}
		}
		o.Text = fmt.Sprintf("%s took too long to respond during playback", s.Name)
		return o, true
	}},
	events.EventProviderConnectionsSaturated: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		if ev.Correlation.PlayID == "" || p.num("playbackWaitMs") < 5000 {
			return Occurrence{}, false
		}
		s := providerSubject(p)
		detail := p.detail("activeConnections", "maxConnections", "waitingReaders", "playbackWaitMs")
		detail["playId"] = ev.Correlation.PlayID
		o := Occurrence{Type: TypeProviderSaturated, Subject: s, Play: true, Detail: detail,
			attemptID: "provider-wait:" + s.ID + ":" + ev.Correlation.PlayID,
			Facts:     map[string]string{"max": p.str("maxConnections")}, Correlate: []string{s.Name, ev.Correlation.PlayID}}
		if ev.Correlation.TitleID != "" {
			o.Title = &TitleRef{Key: ev.Correlation.TitleID, Title: cmp.Or(p.str("titleName"), ev.Correlation.TitleID)}
		}
		if ev.Correlation.ViewerID != 0 {
			id := strconv.FormatInt(ev.Correlation.ViewerID, 10)
			o.Viewer = &Ref{ID: id, Name: cmp.Or(p.str("viewerName"), "Viewer "+id)}
		}
		if ev.Correlation.DeviceID != "" {
			o.Device = &Ref{ID: ev.Correlation.DeviceID, Name: cmp.Or(p.str("deviceName"), "A device")}
		}
		o.Text = fmt.Sprintf("A Play waited %s seconds for a connection to %s", trimFloat(strconv.FormatFloat(p.num("playbackWaitMs")/1000, 'f', 2, 64)), s.Name)
		return o, true
	}},
	events.EventProviderDebridFailed: {threshold: 3, window: time.Hour, build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		if p.str("providerId") == "" || p.str("accountFault") != "true" {
			return Occurrence{}, false
		}
		s := providerSubject(p)
		o := Occurrence{Type: TypeDebridFailed, Subject: s, Title: p.title(), Detail: p.detail("error", "titleKey"), Correlate: []string{s.Name, p.str("titleKey")}}
		o.Text = fmt.Sprintf("%s couldn't prepare %s", s.Name, titleName(o.Title))
		return o, true
	}},
	events.EventLiveTVInputLost: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := channelSubject(p)
		o := Occurrence{Type: TypeLiveInputLost, Subject: s, Detail: p.detail("sourceId", "transport", "reconnects", "error", "hasBackup"),
			Facts: map[string]string{"hasBackup": p.str("hasBackup")}, Correlate: []string{s.ID, s.Name, p.str("sourceId")}}
		o.Text = fmt.Sprintf("%s lost its signal", s.Name)
		return o, true
	}},
	events.EventLiveTVInputStalled: {threshold: 3, window: time.Hour, build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := channelSubject(p)
		o := Occurrence{Type: TypeLiveInputStalled, Subject: s, Detail: p.detail("sourceId", "transport", "dataAgeMs", "reconnects"), Correlate: []string{s.ID, s.Name}}
		o.Text = fmt.Sprintf("%s stopped sending video for a moment", s.Name)
		return o, true
	}},
	events.EventLiveTVSourceDegraded: {threshold: 2, window: time.Hour, build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := channelSubject(p)
		o := Occurrence{Type: TypeLiveInputStalled, Subject: s, Detail: p.detail("sourceId", "damagePerHour", "stallsPerHour", "maxKeyframeGapMs"), Correlate: []string{s.ID, s.Name}}
		o.Text = fmt.Sprintf("%s's picture is often damaged or freezing", s.Name)
		return o, true
	}},
	events.EventLiveTVProviderAuthFailed: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := Subject{Kind: "livetv-provider", ID: p.str("providerId"), Name: cmp.Or(p.str("providerName"), "TV provider")}
		o := Occurrence{Type: TypeLiveProviderAuth, Subject: s, Detail: p.detail("statusCode", "error"), Correlate: []string{s.ID, s.Name}}
		o.Text = fmt.Sprintf("%s rejected Ether's sign-in", s.Name)
		return o, true
	}},
	events.EventLiveTVProviderLimitReached: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := Subject{Kind: "livetv-provider", ID: p.str("providerId"), Name: cmp.Or(p.str("providerName"), "TV provider")}
		o := Occurrence{Type: TypeLiveProviderLimit, Subject: s, Detail: p.detail("activeConnections", "maxConnections", "channelId"),
			Facts: map[string]string{"max": p.str("maxConnections")}, Correlate: []string{s.ID, s.Name}}
		o.Text = fmt.Sprintf("%s allows %s channels at once, and all were in use", s.Name, cmp.Or(p.str("maxConnections"), "only so many"))
		return o, true
	}},
	events.EventLiveTVGuideFailed: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := Subject{Kind: "guide", ID: p.str("sourceId"), Name: cmp.Or(p.str("sourceName"), "TV guide")}
		o := Occurrence{Type: TypeLiveGuide, Subject: s, Detail: p.detail("error", "staleHours"), Facts: map[string]string{"staleHours": p.str("staleHours")}, Correlate: []string{s.ID, s.Name}}
		o.Text = fmt.Sprintf("The guide from %s couldn't be updated", s.Name)
		return o, true
	}},
	events.EventLibrarySyncFailed: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := Subject{Kind: "library", ID: p.str("libraryId"), Name: cmp.Or(p.str("libraryName"), "A library")}
		o := Occurrence{Type: TypeLibrarySync, Subject: s, Detail: p.detail("sourceKind", "error"), Correlate: []string{s.ID, s.Name}}
		o.Text = fmt.Sprintf("%s couldn't be updated", s.Name)
		return o, true
	}},
	events.EventPluginHealthDegraded: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		if p.num("consecutiveFailures") < 2 && p.str("status") != "disabled" {
			return Occurrence{}, false
		}
		s := pluginSubject(p)
		o := Occurrence{Type: TypePluginHealth, Subject: s, Detail: p.detail("status", "restarts", "consecutiveFailures", "lastError"), Facts: map[string]string{"unhealthy": "true"}, Correlate: []string{s.ID, s.Name}}
		o.Text = fmt.Sprintf("%s stopped working properly", s.Name)
		return o, true
	}},
	events.EventPluginJobFailed: {threshold: 2, window: 24 * time.Hour, build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := pluginSubject(p)
		o := Occurrence{Type: TypePluginHealth, Subject: s, Detail: p.detail("job", "kind", "error", "durationMs"), Facts: map[string]string{"job": cmp.Or(p.str("job"), p.str("kind"), "background")}, Correlate: []string{s.ID, s.Name}}
		o.Text = fmt.Sprintf("%s's task %q failed", s.Name, cmp.Or(p.str("job"), "background"))
		return o, true
	}},
	events.EventSystemBackupFailed: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		if p.str("kind") != "manual" && p.num("consecutiveFailures") < 2 {
			return Occurrence{}, false
		}
		s := Subject{Kind: "backup", ID: "backup", Name: "Backups"}
		o := Occurrence{Type: TypeBackupFailed, Subject: s, Detail: p.detail("kind", "error", "consecutiveFailures"), Correlate: []string{"backup"}}
		o.Text = "A backup couldn't be made"
		return o, true
	}},
	events.EventSystemDiskLow: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		vol := cmp.Or(p.str("volume"), p.str("path"), "disk")
		s := Subject{Kind: "disk", ID: vol, Name: cmp.Or(p.str("volume"), "The server's disk")}
		o := Occurrence{Type: TypeDiskLow, Subject: s, Detail: p.detail("volume", "path", "freeBytes", "totalBytes", "percentUsed", "cacheBlocked"), Facts: map[string]string{"percent": p.str("percentUsed"), "cacheBlocked": strconv.FormatBool(p.str("cacheBlocked") == "true")}}
		o.Text = problemHeadline(&record{Type: o.Type, Subject: s, Facts: o.Facts}).english
		return o, true
	}},
	events.EventClusterNodeLost: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := Subject{Kind: "node", ID: p.str("nodeId"), Name: cmp.Or(p.str("nodeName"), "A server")}
		o := Occurrence{Type: TypeNodeLost, Subject: s, Detail: p.detail("lastSeenMs", "roles", "memberCount"), Correlate: []string{s.ID, s.Name}}
		o.Text = fmt.Sprintf("%s stopped checking in", s.Name)
		return o, true
	}},
	events.EventClusterDatabaseUnavailable: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := Subject{Kind: "database", ID: "database", Name: "Shared database"}
		o := Occurrence{Type: TypeDatabase, Subject: s, Detail: p.detail("dialect", "error")}
		o.Text = "The shared database couldn't be reached"
		return o, true
	}},
	events.EventFlowsRunFailed: {threshold: 2, window: time.Hour, build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := Subject{Kind: "flow", ID: p.str("flowId"), Name: cmp.Or(p.str("flowName"), "A flow")}
		o := Occurrence{Type: TypeFlowFailed, Subject: s, Detail: p.detail("runId", "error", "consecutiveFailures"), Correlate: []string{p.str("runId"), s.ID}}
		o.Text = fmt.Sprintf("%s failed", s.Name)
		return o, true
	}},
	events.EventFlowsFlowAutoDisabled: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		s := Subject{Kind: "flow", ID: p.str("flowId"), Name: cmp.Or(p.str("flowName"), "A flow")}
		o := Occurrence{Type: TypeFlowFailed, Subject: s, Detail: p.detail("consecutiveFailures", "lastError"), Facts: map[string]string{"disabled": "true"}}
		o.Text = fmt.Sprintf("Ether turned off %s after it kept failing", s.Name)
		return o, true
	}},
	events.EventAuthLoginFailed: {threshold: 5, window: 10 * time.Minute, build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		user := p.str("username")
		s := Subject{Kind: "account", ID: cmp.Or(strings.ToLower(user), "unknown"), Name: cmp.Or(user, "Unknown account")}
		o := Occurrence{Type: TypeSignInFailures, Subject: s, Detail: p.detail("method", "reason", "client", "platform")}
		o.Text = fmt.Sprintf("A sign-in as %s failed: %s", s.Name, cmp.Or(p.str("reason"), "wrong details"))
		return o, true
	}},
	events.EventSystemServerCrashed: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		return crashOccurrence(p.str("exitReason"), p.str("version")), true
	}},
	events.EventSystemHealthChanged: {build: func(ev events.Envelope, p payload) (Occurrence, bool) {
		to := strings.ToLower(p.str("toStatus"))
		if to == "" || to == "ok" || to == "healthy" || to == "up" {
			return Occurrence{}, false
		}
		comp := cmp.Or(p.str("component"), "server")
		if strings.HasPrefix(comp, "disk:") {
			return Occurrence{}, false // The disk detector records the storage problem directly.
		}
		s := Subject{Kind: "component", ID: comp, Name: componentName(comp)}
		o := Occurrence{Type: TypeHealth, Subject: s, Detail: p.detail("component", "fromStatus", "toStatus", "summary"), Facts: map[string]string{"summary": p.str("summary")}}
		o.Text = healthTimelineText(s.Name, to, p.str("summary"))
		return o, true
	}},
}

// recoveries maps recovery events to the problems they resolve.
var recoveries = map[string]func(p payload) []Recovery{
	events.EventSourceThrottleRecovered: func(p payload) []Recovery {
		subject, kind := throttleSubject(p)
		if kind == "" {
			return nil
		}
		return []Recovery{{kind, subject.ID, throttleRecoveredText}}
	},
	events.EventIndexerServiceRecovered: func(p payload) []Recovery {
		id := indexerSubject(p).ID
		text := indexerSubject(p).Name + " is answering again"
		return []Recovery{{TypeIndexerOutage, id, text}, {TypeIndexerFailing, id, text}}
	},
	events.EventProviderServiceRecovered: func(p payload) []Recovery {
		id := providerSubject(p).ID
		text := providerSubject(p).Name + " is working again"
		return []Recovery{{TypeProviderOutage, id, text}, {TypeProviderAuth, id, text}, {TypeProviderQuota, id, text}, {TypeDebridFailed, id, text}, {TypeProviderSaturated, id, text}}
	},
	events.EventProviderDebridCached: func(p payload) []Recovery {
		subject := providerSubject(p)
		return []Recovery{{TypeDebridFailed, subject.ID, subject.Name + " prepared a title again"}}
	},
	events.EventLiveTVInputRecovered: func(p payload) []Recovery {
		s := channelSubject(p)
		text := s.Name + " has its signal back"
		return []Recovery{{TypeLiveInputLost, s.ID, text}, {TypeLiveInputStalled, s.ID, text}}
	},
	events.EventLiveTVGuideRefreshed: func(p payload) []Recovery {
		return []Recovery{{TypeLiveGuide, p.str("sourceId"), "The guide updated again"}}
	},
	events.EventLibrarySyncCompleted: func(p payload) []Recovery {
		return []Recovery{{TypeLibrarySync, p.str("libraryId"), cmp.Or(p.str("libraryName"), "The library") + " updated again"}}
	},
	events.EventPluginHealthRecovered: func(p payload) []Recovery {
		s := pluginSubject(p)
		return []Recovery{{TypePluginHealth, s.ID, s.Name + " is working again"}}
	},
	events.EventSystemBackupCompleted: func(p payload) []Recovery {
		return []Recovery{{TypeBackupFailed, "backup", "A backup finished"}}
	},
	events.EventCacheBudgetRecovered: func(p payload) []Recovery {
		return []Recovery{{TypeCacheFull, cmp.Or(p.str("cacheKind"), "cache"), "The cache has room again"}}
	},
	events.EventClusterNodeJoined: func(p payload) []Recovery {
		return []Recovery{{TypeNodeLost, p.str("nodeId"), cmp.Or(p.str("nodeName"), "The server") + " is back"}}
	},
	events.EventClusterDatabaseRecovered: func(p payload) []Recovery {
		return []Recovery{{TypeDatabase, "database", "The shared database is reachable again"}}
	},
	events.EventSystemHealthChanged: func(p payload) []Recovery {
		to := strings.ToLower(p.str("toStatus"))
		if to != "ok" && to != "healthy" && to != "up" {
			return nil
		}
		comp := cmp.Or(p.str("component"), "server")
		return []Recovery{{TypeHealth, comp, componentName(comp) + " is healthy again"}}
	},
}

func eventPatterns() []string {
	seen := map[string]bool{}
	var out []string
	for t := range rules {
		seen[t] = true
		out = append(out, t)
	}
	for t := range recoveries {
		if !seen[t] {
			out = append(out, t)
		}
	}
	return out
}

func crashOccurrence(reason, version string) Occurrence {
	detail := map[string]string{}
	if reason != "" {
		detail["exitReason"] = clip(reason, 300)
	}
	if version != "" {
		detail["version"] = version
	}
	return Occurrence{Type: TypeServerCrashed, Subject: Subject{Kind: "server", ID: "server", Name: "Ether"}, Detail: detail,
		Text: "Ether stopped unexpectedly and restarted"}
}

func deviceSubject(dev *Ref) Subject {
	if dev == nil {
		return Subject{Kind: "device", ID: "unknown", Name: "A device"}
	}
	return Subject{Kind: "device", ID: dev.ID, Name: dev.Name}
}

func indexerSubject(p payload) Subject {
	name := cmp.Or(p.str("indexerName"), p.str("indexerId"), "An indexer")
	return Subject{Kind: "indexer", ID: cmp.Or(p.str("indexerId"), name), Name: name}
}

func rateLimitOccurrence(kind string, subject Subject, until time.Time) Occurrence {
	at := throttleRetryTime(until)
	return Occurrence{
		Type: kind, Subject: subject, Text: subject.Name + " asked Ether to slow down until " + at,
		Facts: map[string]string{"retryTime": at, throttleRetryAt: until.UTC().Format(time.RFC3339Nano)},
	}
}

func providerSubject(p payload) Subject {
	id := p.str("providerId")
	return Subject{Kind: "provider", ID: cmp.Or(id, p.str("providerName")), Name: providerDisplayName(id, p.str("kind"), p.str("providerName"))}
}

func providerDisplayName(id, kind, name string) string {
	if name != "" && !strings.EqualFold(name, id) && !strings.EqualFold(name, kind) {
		return name
	}
	if info, ok := debrid.LookupKind(strings.ToLower(cmp.Or(kind, id))); ok {
		return info.Label
	}
	return cmp.Or(name, "A provider")
}

func throttleSubject(p payload) (Subject, string) {
	s := Subject{Kind: p.str("sourceKind"), ID: p.str("sourceId"), Name: p.str("sourceName")}
	switch s.Kind {
	case "provider":
		s.Name = providerDisplayName(s.ID, "", s.Name)
		return s, TypeProviderThrottled
	case "indexer":
		return s, TypeIndexerRateLimited
	default:
		return s, ""
	}
}

func channelSubject(p payload) Subject {
	name := cmp.Or(p.str("channelName"), "Channel "+p.str("channelId"))
	return Subject{Kind: "channel", ID: p.str("channelId"), Name: name}
}

func pluginSubject(p payload) Subject {
	return Subject{Kind: "plugin", ID: p.str("pluginId"), Name: cmp.Or(p.str("name"), p.str("pluginId"), "A plugin")}
}

func titleName(t *TitleRef) string {
	if t == nil || t.Title == "" {
		return "a title"
	}
	return t.Title
}

func hwName(hw string) string {
	switch strings.ToLower(hw) {
	case "videotoolbox":
		return "Apple graphics"
	case "nvenc", "cuda", "nvidia":
		return "NVIDIA graphics"
	case "qsv", "quicksync":
		return "Intel Quick Sync"
	case "vaapi":
		return "the graphics chip"
	case "amf":
		return "AMD graphics"
	}
	return "hardware video conversion"
}

func metricName(m string) string {
	if m == "grabs" {
		return "downloads"
	}
	return "searches"
}

func healthTimelineText(name, status, summary string) string {
	summary = strings.TrimSpace(summary)
	switch word := strings.ToLower(summary); word {
	case "":
		return name + " is " + status
	case status, "degraded", "down", "unknown":
		return name + " is " + word
	}
	first, size := utf8.DecodeRuneInString(summary)
	return string(unicode.ToUpper(first)) + summary[size:]
}

func componentName(c string) string {
	if c == "" {
		return "The server"
	}
	return strings.ToUpper(c[:1]) + strings.ReplaceAll(c[1:], "_", " ")
}

func trimFloat(s string) string {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return s
	}
	return strconv.Itoa(int(f + 0.5))
}
