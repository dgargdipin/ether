package playback

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/logredact"
)

const maxOwnerErrorRunes = 512

// TimelineEvent is one structured playback lifecycle milestone emitted for
// durable per-play timeline storage.
type TimelineEvent struct {
	// Context is used by the observer to capture accounting at emission time.
	Context   context.Context
	SessionID string
	At        time.Time
	Kind      string
	Level     string
	Message   string
	Detail    string
	Failing   bool
}

type missingUsenetCheck struct {
	releaseID string
	elapsed   time.Duration
}

type missingUsenetChecks struct {
	mu     sync.Mutex
	checks []missingUsenetCheck
}

func (c *missingUsenetChecks) note(releaseID string, elapsed time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checks = append(c.checks, missingUsenetCheck{releaseID, elapsed})
}

func (m *Manager) recordMissingUsenetCheck(ctx context.Context, s *session, elapsed time.Duration) {
	m.recordTimelineContext(ctx, s, TimelineEvent{
		Kind: "usenet_check_missing", Level: "warn",
		Message: "Usenet source was missing parts",
		Detail:  fmt.Sprint(elapsed.Milliseconds()),
	})
}

// AppStoppedWaiting is the owner reason for a Play the app cancelled
// before the picture came up.
const AppStoppedWaiting = core.AppStoppedWaiting

func (m *Manager) recordProviderRefusal(ctx context.Context, s *session, err error) bool {
	name, retry := debrid.ProviderMediaRefusal(err)
	if retry.IsZero() {
		return false
	}
	m.recordTimelineContext(ctx, s, TimelineEvent{
		Kind: "provider_connection_refused", Level: "warn", Failing: true,
		Message: OwnerError(err),
		Detail:  retry.UTC().Format(time.RFC3339) + "|" + logredact.String(name),
	})
	return true
}

// OwnerError formats err as an owner-facing failure cause for stats, console
// drawers, and notifications, scrubbed through logredact.String. Viewer-facing
// protocol responses continue to classify errors via sentinel wrapping.
func OwnerError(err error) string {
	if err == nil {
		return ""
	}
	var picked *core.PickedVersionError
	if errors.As(err, &picked) && picked.Cause != nil {
		err = picked.Cause
	}
	if errors.Is(err, core.ErrLocalRootOffline) {
		return core.LocalRootOfflineMessage
	}
	if name, retry := debrid.ProviderMediaRefusal(err); !retry.IsZero() {
		return logredact.String(fmt.Sprintf("%s is refusing connections from this server; Ether will retry at %s", name, retry.Local().Format(time.RFC1123)))
	}
	var cooldown core.EarliestSourceCooldown
	cooldown.Add(err)
	if failure := cooldown.Failure(); failure != nil {
		return logredact.String(failure.Error())
	}
	var noMatch *core.NoProfileReleaseError
	if errors.As(err, &noMatch) {
		err = noMatch
	}
	if errors.Is(err, context.Canceled) && cancellationOnly(err) {
		return AppStoppedWaiting
	}
	s := strings.TrimSpace(err.Error())
	s = stripInternalErrorPrefixes(s)
	if formatted, ok := formatReleasesFailedError(s); ok {
		s = formatted
	} else {
		s = stripRedundantTrailingSentinel(s)
	}
	s = strings.TrimSpace(logredact.String(s))
	if s == "" {
		return "playback failed"
	}
	r := []rune(s)
	if len(r) > maxOwnerErrorRunes {
		return string(r[:maxOwnerErrorRunes-1]) + "…"
	}
	return s
}

func cancellationOnly(err error) bool {
	switch cause := err.(type) {
	case interface{ Unwrap() []error }:
		for _, child := range cause.Unwrap() {
			if !cancellationOnly(child) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return cancellationOnly(cause.Unwrap())
	default:
		return err == context.Canceled
	}
}

func stripInternalErrorPrefixes(s string) string {
	prefixes := []string{
		"playback: failover: ",
		"playback: ",
		core.ErrNotAvailable.Error() + ": ",
		"media not available: ",
	}
	for {
		trimmed := s
		for _, prefix := range prefixes {
			if strings.HasPrefix(trimmed, prefix) {
				trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
			}
		}
		if trimmed == s {
			return s
		}
		s = trimmed
	}
}

var redundantSentinels = []string{
	": " + core.ErrSourceUnavailable.Error(),
	": " + core.ErrDebridAuth.Error(),
	": " + context.DeadlineExceeded.Error(),
	": " + core.ErrNotAvailable.Error(),
}

func stripRedundantTrailingSentinel(s string) string {
	if !strings.Contains(s, "(last failure: ") && !strings.Contains(s, "(last: ") {
		return s
	}
	for _, suf := range redundantSentinels {
		if strings.HasSuffix(s, suf) {
			return strings.TrimSpace(strings.TrimSuffix(s, suf))
		}
	}
	return s
}

func formatReleasesFailedError(s string) (string, bool) {
	i := 0
	for i < len(s) && unicode.IsDigit(rune(s[i])) {
		i++
	}
	if i == 0 {
		return "", false
	}
	const marker = " releases failed"
	if !strings.HasPrefix(s[i:], marker) {
		return "", false
	}
	count := s[:i]
	rest := strings.TrimSpace(s[i+len(marker):])
	var detail string
	switch {
	case strings.HasPrefix(rest, "(last: "):
		rest = strings.TrimPrefix(rest, "(last: ")
		for _, suf := range redundantSentinels {
			if strings.HasSuffix(rest, ")"+suf) {
				rest = strings.TrimSuffix(rest, ")"+suf)
				detail = rest
				break
			}
		}
		if detail == "" {
			detail = strings.TrimSuffix(rest, ")")
		}
	case strings.HasPrefix(rest, ": "):
		detail = strings.TrimPrefix(rest, ": ")
	default:
		detail = rest
	}
	detail = stripInternalErrorPrefixes(strings.TrimSpace(detail))
	if detail == "" {
		return fmt.Sprintf("every release failed (%s tried)", count), true
	}
	return fmt.Sprintf("every release failed (%s tried): %s", count, detail), true
}

func versionCopyTimelineEvent() TimelineEvent {
	return TimelineEvent{
		Kind: "version_copy", Level: "info",
		Message: "Picked copy unavailable; playing another copy of the same version",
	}
}

func (m *Manager) recordTimeline(s *session, ev TimelineEvent) {
	m.recordTimelineContext(context.Background(), s, ev)
}

func (m *Manager) recordTimelineContext(ctx context.Context, s *session, ev TimelineEvent) {
	if m == nil || m.deps.Timeline == nil || s == nil || !s.timelineEnabled || s.id == "" || s.ident.decisionHead || core.PlexDecisionHEAD(ctx) {
		return
	}
	if s.decisionPending.Load() {
		s.decisionMu.Lock()
		if s.decisionPending.Load() {
			if ev.At.IsZero() {
				ev.At = m.now()
			}
			ev.Context = nil
			const maxDecisionTimeline = 128
			if len(s.decisionTimeline) < maxDecisionTimeline {
				s.decisionTimeline = append(s.decisionTimeline, ev)
			} else {
				// Preserve the opening milestones as well as the most recent ones.
				copy(s.decisionTimeline[maxDecisionTimeline/2:], s.decisionTimeline[maxDecisionTimeline/2+1:])
				s.decisionTimeline[maxDecisionTimeline-1] = ev
			}
			s.decisionMu.Unlock()
			return
		}
		s.decisionMu.Unlock()
	}
	if core.PlexDecision(ctx) && ev.Kind != "error" && ev.Kind != "stop" {
		if ev.At.IsZero() {
			ev.At = m.now()
		}
		ev.Context = nil
		s.decisionLogs.Add(func(deliveryCtx context.Context, playID string) {
			m.recordTimelineByID(deliveryCtx, playID, ev)
		})
		return
	}
	m.recordTimelineByID(ctx, s.id, ev)
}

// RetainDecisionLogs associates a successful decision response with the source
// generation it negotiated. The client-supplied encoder ID is only a log field.
func (m *Manager) RetainDecisionLogs(decided *core.PlaySession, logs *core.PlexDecisionLogs) {
	if decided == nil || logs == nil {
		return
	}
	s := m.lookup(decided.ID)
	if s == nil || s.ident.decisionHead {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed && s.cur != nil && s.cur.n == decided.SourceGeneration {
		s.decisionLogs.Add(logs.Take()...)
	}
}

func (s *session) retainDecisionHistory(publish func()) {
	s.decisionMu.Lock()
	if s.decisionPending.Load() {
		const maxDecisionHistory = 32
		if len(s.decisionHistory) < maxDecisionHistory {
			s.decisionHistory = append(s.decisionHistory, publish)
		}
		s.decisionMu.Unlock()
		return
	}
	s.decisionMu.Unlock()
	publish()
}

// publishDecisionPreparation moves opening milestones into actual play history
// once the source is used. Use the delivery or failure context for SQL accounting.
func (m *Manager) publishDecisionPreparation(ctx context.Context, s *session) bool {
	if !s.decisionPending.Load() {
		return false
	}
	s.decisionMu.Lock()
	defer s.decisionMu.Unlock()
	if !s.decisionPending.Load() {
		return false
	}
	for _, ev := range s.decisionTimeline {
		m.recordTimelineByID(ctx, s.id, ev)
	}
	for _, publish := range s.decisionHistory {
		publish()
	}
	s.decisionTimeline, s.decisionHistory = nil, nil
	s.decisionPending.Store(false)
	return true
}

func (m *Manager) activateDecisionSource(ctx context.Context, s *session) {
	if !s.ident.decisionHead && m.publishDecisionPreparation(ctx, s) {
		if g := s.current(); g != nil {
			m.recordPreparedSource(ctx, s, g)
		}
		m.reg.pokeContext(ctx)
		m.emitEventContext(ctx, "start", s, nil)
	}
}

func (m *Manager) recordTimelineByID(ctx context.Context, sessionID string, ev TimelineEvent) {
	if m == nil || m.deps.Timeline == nil || sessionID == "" {
		return
	}
	ev.Context = ctx
	ev.SessionID = sessionID
	if ev.At.IsZero() {
		ev.At = m.now()
	}
	m.deps.Timeline(ev)
}

// NotePlaybackMediaRequest captures only the first authorized media route for
// a source. Subsequent ranges and HLS segments do not fill the timeline.
func (m *Manager) NotePlaybackMediaRequest(id, trace string) {
	s := m.lookup(id)
	if s == nil || !s.timelineEnabled || trace == "" {
		return
	}
	s.mu.Lock()
	seen := s.firstMediaRequestSeen
	s.firstMediaRequestSeen = true
	s.mu.Unlock()
	if !seen {
		m.recordTimeline(s, TimelineEvent{Kind: "media_request", Level: "info", Message: "Media request", Detail: trace})
	}
}

func timelineStartDetail(ctx context.Context, caps core.ClientCaps, prefer string) string {
	var parts []string
	dev := strings.TrimSpace(caps.DeviceName)
	if dev == "" {
		dev = strings.TrimSpace(caps.Device)
	}
	prod := strings.TrimSpace(caps.Product)
	plat := strings.TrimSpace(caps.Platform)
	switch {
	case prod != "" && dev != "" && !strings.EqualFold(prod, dev):
		parts = append(parts, prod+" on "+dev)
	case prod != "":
		parts = append(parts, prod)
	case dev != "":
		parts = append(parts, dev)
	}
	if plat != "" && !strings.EqualFold(plat, dev) && !strings.EqualFold(plat, prod) {
		parts = append(parts, plat)
	}
	if caps.Protocol != "" {
		parts = append(parts, string(caps.Protocol))
	}
	if caps.MaxBitrateKbps > 0 && !caps.DefaultRemoteBitrate {
		parts = append(parts, fmt.Sprintf("cap %.1f Mbps", float64(caps.MaxBitrateKbps)/1000))
	}
	if prefer != "" {
		parts = append(parts, "picked version")
	}
	if trace := core.PlaybackRequestTrace(ctx); trace != "" {
		parts = append(parts, trace)
	}
	return strings.Join(parts, " · ")
}

func timelineCandidateDetail(r core.Release, alternates int) string {
	var parts []string
	if r.Protocol != "" {
		parts = append(parts, r.Protocol)
	}
	if r.Size > 0 {
		parts = append(parts, formatTimelineBytes(r.Size))
	}
	if alternates > 0 {
		parts = append(parts, fmt.Sprintf("%d alternates", alternates))
	}
	return strings.Join(parts, " · ")
}

func timelineOpenedDetail(info core.MediaInfo, r core.Release, size int64) string {
	var parts []string
	if v := info.Video(); v != nil {
		res := ""
		if v.Height > 0 {
			res = fmt.Sprintf("%dp", v.Height)
		}
		codec := strings.ToUpper(strings.TrimSpace(v.Codec))
		switch {
		case res != "" && codec != "":
			parts = append(parts, res+" "+codec)
		case res != "":
			parts = append(parts, res)
		case codec != "":
			parts = append(parts, codec)
		}
	}
	if info.Container != "" {
		parts = append(parts, info.Container)
	}
	if size <= 0 {
		size = r.Size
	}
	if size > 0 {
		parts = append(parts, formatTimelineBytes(size))
	}
	return strings.Join(parts, " · ")
}

func timelineDecisionSummary(d core.Decision) string {
	switch d.Kind {
	case core.DecisionDirectPlay:
		return "Delivery: Direct play"
	case core.DecisionRemux:
		if !d.AudioCopy {
			return "Delivery: Direct stream (audio transcode)"
		}
		return "Delivery: Direct stream (remux)"
	case core.DecisionTranscode:
		var q []string
		if d.MaxHeight > 0 {
			q = append(q, fmt.Sprintf("%dp", d.MaxHeight))
		}
		if d.BitrateKbps > 0 {
			q = append(q, fmt.Sprintf("%.1f Mbps", float64(d.BitrateKbps)/1000))
		}
		if len(q) > 0 {
			return "Delivery: Transcode (" + strings.Join(q, " · ") + ")"
		}
		return "Delivery: Transcode"
	default:
		return "Delivery: " + string(d.Kind)
	}
}

func timelineDecisionWhy(d core.Decision) string {
	reason := strings.TrimSpace(d.Reason)
	if reason != "" {
		return reason
	}
	switch d.Kind {
	case core.DecisionDirectPlay:
		return "Compatible container and streams"
	case core.DecisionRemux:
		if !d.AudioCopy {
			return "Video stream copied; audio transcoded for client compatibility"
		}
		return "Streams copied into a compatible container"
	case core.DecisionTranscode:
		return "Video encoded to fit client capabilities or quality cap"
	default:
		return ""
	}
}

// NoteVelaOpening records the admitted first representation in the play timeline.
func (m *Manager) NoteVelaOpening(id string, r core.HLSRung, reason string) {
	s := m.lookup(id)
	if s == nil || !s.timelineEnabled {
		return
	}
	kind := "opening_transcode"
	if r.VideoCopy {
		kind = "opening_copy"
	}
	detail := fmt.Sprintf("%dp · %.1f Mbps", r.Height, float64(r.Bandwidth)/1_000_000)
	m.recordTimeline(s, TimelineEvent{Kind: kind, Level: "info", Message: reason, Detail: detail})
}

func (m *Manager) noteDecisionTimeline(ctx context.Context, s *session, d core.Decision) {
	if s == nil || !s.timelineEnabled || d.Kind == "" {
		return
	}
	s.mu.Lock()
	prevDecided := s.timelineDecided
	prevKind := s.timelineDecision
	prevReason := s.timelineReason
	prevBitrate := s.timelineBitrate
	prevHeight := s.timelineHeight

	s.timelineDecided = true
	s.timelineDecision = d.Kind
	s.timelineReason = d.Reason
	if d.BitrateKbps > 0 {
		s.timelineBitrate = d.BitrateKbps
	}
	if d.MaxHeight > 0 {
		s.timelineHeight = d.MaxHeight
	}
	s.mu.Unlock()

	if !prevDecided {
		m.recordTimelineContext(ctx, s, TimelineEvent{
			Kind:    "decision",
			Level:   "info",
			Message: timelineDecisionSummary(d),
			Detail:  timelineDecisionWhy(d),
		})
		m.emitStreamDecision(s, "", d)
		return
	}
	bitrateChanged := prevBitrate > 0 && d.BitrateKbps > 0 && prevBitrate != d.BitrateKbps
	heightChanged := prevHeight > 0 && d.MaxHeight > 0 && prevHeight != d.MaxHeight
	if bitrateChanged || heightChanged {
		var parts []string
		if d.MaxHeight > 0 {
			parts = append(parts, fmt.Sprintf("%dp", d.MaxHeight))
		}
		if d.BitrateKbps > 0 {
			parts = append(parts, fmt.Sprintf("%.1f Mbps", float64(d.BitrateKbps)/1000))
		}
		msg := "Quality switched"
		if len(parts) > 0 {
			msg = "Quality switched to " + strings.Join(parts, " · ")
		}
		m.recordTimelineContext(ctx, s, TimelineEvent{
			Kind:    "quality",
			Level:   "info",
			Message: msg,
			Detail:  timelineDecisionWhy(d),
		})
		m.emitStreamQualityChanged(s, prevHeight, d.MaxHeight, prevBitrate, d.BitrateKbps, d.Reason)
		if prevKind != d.Kind || prevReason != d.Reason {
			m.emitStreamDecision(s, prevKind, d)
		}
		return
	}
	if prevKind != d.Kind || prevReason != d.Reason {
		m.recordTimelineContext(ctx, s, TimelineEvent{
			Kind:    "decision",
			Level:   "info",
			Message: timelineDecisionSummary(d),
			Detail:  timelineDecisionWhy(d),
		})
		m.emitStreamDecision(s, prevKind, d)
	}
}

func (m *Manager) noteTimelineStall(s *session, now time.Time) {
	if s == nil || !s.timelineEnabled || s.caps.BroadcastBitrateKbps > 0 {
		return
	}
	s.mu.Lock()
	stalls := s.exp.stallCount(now)
	if s.caps.NoPlaybackTelemetry || stalls <= s.timelineStalls {
		s.mu.Unlock()
		return
	}
	s.timelineStalls = stalls
	pos := s.viewerPosition
	closed := s.closed
	viewerState := s.viewerState
	s.mu.Unlock()
	if closed || viewerState == "paused" || viewerState == "stopped" {
		return
	}
	detail := ""
	if pos > 0 {
		detail = "at " + pos.Round(time.Second).String()
	}
	m.recordTimeline(s, TimelineEvent{
		At:      now,
		Kind:    "stall",
		Level:   "warn",
		Failing: true,
		Message: fmt.Sprintf("Playback stalled (rebuffer #%d)", stalls),
		Detail:  detail,
	})
	m.emitStreamStalled(s, stalls, pos)
}

func timelineStopEvent(s *session, now time.Time) (TimelineEvent, bool) {
	if s == nil || !s.timelineEnabled {
		return TimelineEvent{}, false
	}
	s.mu.Lock()
	bytes := s.mediaBytes.Load()
	delivered := s.mediaDeliveredLocked()
	preparedOnly := s.preparedOnly
	failure := s.exp.failure
	hasViewerPos := !s.viewerAt.IsZero()
	viewerPos := s.viewerPosition
	watched := s.viewerState == "playing" || s.exp.reported
	s.mu.Unlock()
	if preparedOnly && !delivered && failure == "" && !watched {
		return TimelineEvent{}, false
	}
	var details []string
	if hasViewerPos && viewerPos > 0 {
		details = append(details, "position "+viewerPos.Round(time.Second).String())
	}
	if bytes > 0 {
		details = append(details, formatTimelineBytes(bytes)+" served")
	}
	msg := "Playback stopped"
	if failure != "" && !delivered {
		msg = "Session closed after failed start"
	}
	return TimelineEvent{
		At:      now,
		Kind:    "stop",
		Level:   "info",
		Message: msg,
		Detail:  strings.Join(details, " · "),
	}, true
}

func formatTimelineBytes(n int64) string {
	const (
		mib = 1 << 20
		gib = 1 << 30
	)
	switch {
	case n >= gib:
		return fmt.Sprintf("%.1f GiB", float64(n)/float64(gib))
	case n >= mib:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(mib))
	case n >= 1<<10:
		return fmt.Sprintf("%d KiB", n>>10)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

const readyWhileCheckingReason = "This release was ready while other checks were still running."

func timelineReleaseName(r core.Release) string {
	name := strings.TrimSpace(r.Name)
	if strings.EqualFold(name, strings.TrimSpace(r.Indexer)) {
		return ""
	}
	return logredact.String(name)
}

func (m *Manager) recordSourceSelection(ctx context.Context, s *session, g *generation, profile core.QualityProfile, tried []string) {
	if g.res == nil {
		return
	}
	info := g.infoSnapshot()
	v := info.Video()
	videoRange := "SDR"
	switch {
	case v == nil:
		videoRange = ""
	case v.DolbyVision:
		videoRange = "Dolby Vision"
	case v.ColorTransfer == "smpte2084":
		videoRange = "HDR10"
	case v.ColorTransfer == "arib-std-b67":
		videoRange = "HLG"
	}
	if v != nil && info.Estimated {
		videoRange = "unknown range"
		switch {
		case g.res.Release.Info.DolbyVision:
			videoRange = "Dolby Vision (release label)"
		case g.res.Release.Info.HDR10:
			videoRange = "HDR (release label)"
		case g.res.Release.Info.Height > 0:
			videoRange = "SDR (release label)"
		}
	}
	reason := g.res.SelectionDetail
	if reason == "" {
		reason = g.res.QualityFallback
	}
	if reason == "" {
		switch {
		case !isAutoVersionSelector(s.prefer) && g.res.MatchesVersion(s.prefer):
			reason = "the version you picked"
		case m.hasAuthoritativeAutoChoice(ctx, s, g.releaseID()):
			reason = "a saved viewer or owner choice"
		case len(tried) > 0:
			reason = "an earlier source failed to open or pass playback checks"
		case !profile.AllowHDR && !profile.AllowDolbyVision:
			reason = "the active quality profile uses SDR"
		case !s.caps.HDR10 && !s.caps.DolbyVision:
			reason = "the device declared no HDR or Dolby Vision support"
		case g.res.AutoSelectionReason == core.AutoResumeSource:
			reason = "the remembered source was still usable"
		default:
			reason = "an available source matched Auto's playback requirements"
		}
	}
	if name := timelineReleaseName(g.res.Release); name != "" {
		m.recordTimelineContext(ctx, s, TimelineEvent{
			Kind: "picked_release", Level: "info", Message: "Release picked", Detail: name,
		})
	}
	if videoRange == "" {
		return
	}
	m.recordTimelineContext(ctx, s, TimelineEvent{
		Kind: "source_selection", Level: "info",
		Message: "Selected " + videoRange + " source", Detail: reason,
	})
}

func (m *Manager) noteUsenetThroughput(s *session, ev core.UsenetThroughputEvent) {
	if ev.Ineffective {
		before, after := ev.DeliveredBefore/1e6, ev.Delivered/1e6
		m.recordTimeline(s, TimelineEvent{
			Kind: "usenet_backup_ineffective", Level: "info",
			Message: fmt.Sprintf("Backup providers didn't help (shared bottleneck): %.1f MB/s before, %.1f MB/s after", before, after),
			Detail:  fmt.Sprintf("%.1f|%.1f", before, after),
		})
		return
	}
	kind, message := "usenet_backup_added", "Primary provider was too slow. Added backup providers."
	if ev.Recovered {
		kind, message = "usenet_primary_recovered", "Returned to the primary provider."
	}
	m.recordTimeline(s, TimelineEvent{
		Kind: kind, Level: "info", Message: message,
		Detail: fmt.Sprintf("%.1f|%.1f", ev.Delivered/1e6, ev.Needed/1e6),
	})
}
