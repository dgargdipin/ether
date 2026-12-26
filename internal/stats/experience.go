package stats

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// Activity › Experience: what each viewer actually saw. Aggregation reads
// one bounded window of stats_plays; nothing runs on a playback path.

const (
	measuredSinceKind = "experience-measured-since"
	// experienceRowCap bounds one window read (a household's plays in 30
	// days are far fewer).
	experienceRowCap = 20000
	// abandonWindow: a play left within it counts as abandoned.
	abandonWindow  = 2 * time.Minute
	maxReleaseName = 300
)

// playMeasure is the experience columns of one play record.
type playMeasure struct {
	played, pictured, startFailed int
	unmeasured                    bool
	ttffMS                        int64
	bufferEvents                  int
	bufferMS                      int64
	sourceKbps                    int
	uhd, hdr, remote              int
	release                       string
	reasonKind, reasonDetail      string
	startFailure                  string
}

func measure(p *core.PlaySession, release string) playMeasure {
	q := playMeasure{unmeasured: p.Client.NoPlaybackTelemetry, ttffMS: -1, remote: store.BoolInt(p.Client.Remote)}
	if e := p.Experience; e != nil {
		q.played = store.BoolInt(e.Requested && e.AttemptMS == nil)
		q.pictured = store.BoolInt(e.Pictured)
		if e.Pictured && e.StartTime >= 0 {
			q.ttffMS = e.StartTime.Milliseconds()
		}
		if e.StartFailure != "" {
			q.startFailed, q.startFailure = 1, e.StartFailure
		}
		q.bufferEvents, q.bufferMS = e.BufferEvents, e.Buffering.Milliseconds()
	}
	if len(release) > maxReleaseName {
		release = textclip.Bytes(release, maxReleaseName)
	}
	q.release = release
	q.sourceKbps = p.Info.BitrateKbps
	if q.sourceKbps <= 0 && p.Info.Size > 0 && p.Info.Duration > 0 {
		q.sourceKbps = int(float64(p.Info.Size) * 8 / 1000 / p.Info.Duration.Seconds())
	}
	if p.Decision == core.DecisionRemux || p.Decision == core.DecisionTranscode {
		q.reasonKind, q.reasonDetail = classifySessionReason(p)
	}
	if q.sourceKbps <= 0 {
		return q
	}
	videoCopy := p.Decision == core.DecisionDirectPlay || p.DecisionVideoCopy
	if v := p.Info.Video(); v != nil && videoCopy {
		q.uhd = store.BoolInt(v.Height >= 1600 || v.Width >= 3200)
		q.hdr = store.BoolInt(v.DolbyVision || v.ColorTransfer == "smpte2084" || v.ColorTransfer == "arib-std-b67")
	}
	return q
}

// classifyReason turns a transcode decision's explanation into a stable
// kind and its subject (a codec, container or limit) for translated copy.
// The decision text lists its causes after the action, comma separated.
func classifyReason(reason string) (kind, detail string) {
	return classifyConversionReason(reason, false)
}

func classifySessionReason(p *core.PlaySession) (kind, detail string) {
	if p.DeliveryDecision != nil && p.DeliveryDecision.StartupAVC {
		return "startup_recovery", ""
	}
	if p.DecisionVideoCopy && !p.DecisionAudioCopy {
		return classifyConversionReason(p.DecisionReason, true)
	}
	return classifyReason(p.DecisionReason)
}

func classifyTimelineReason(message, reason string) (kind, detail string) {
	return classifyConversionReason(reason, message == "Delivery: Direct stream (audio transcode)")
}

func classifyConversionReason(reason string, audioOnly bool) (kind, detail string) {
	if reason == core.StartupRecoveryReason || strings.HasPrefix(reason, core.StartupRecoveryReason+". ") {
		return "startup_recovery", ""
	}
	if !audioOnly && strings.Contains(reason, core.MP4InterleaveRemuxReason) {
		return "mp4_interleave", ""
	}
	parts := strings.Split(reason, "; ")
	causes := strings.Split(strings.Join(parts[1:], ", "), ", ")
	// A copied HDR10 base layer can be mentioned before the audio codec
	// that actually forced encoding. Read only audio causes for that output.
	if !audioOnly {
		videoCopied, audioEncoded := false, false
		for _, why := range causes {
			videoCopied = videoCopied || strings.HasPrefix(why, "video ") && strings.HasSuffix(why, " copied")
			audioEncoded = audioEncoded || strings.HasPrefix(why, "audio ") &&
				(strings.Contains(why, " -> ") || strings.HasPrefix(why, "audio converted to "))
		}
		audioOnly = videoCopied && audioEncoded
	}
	if len(parts) < 2 && !audioOnly {
		return "", ""
	}
	hls := false
	for _, why := range causes {
		if audioOnly && !strings.HasPrefix(why, "audio ") && !strings.HasPrefix(why, "audio.") {
			continue
		}
		f := strings.Fields(why)
		word := func(i int) string {
			if i < len(f) {
				return f[i]
			}
			return ""
		}
		switch {
		case strings.HasPrefix(why, "audio codec "):
			return "audio_codec", word(2)
		case strings.HasPrefix(why, "audio ") && strings.Contains(why, " -> "):
			return "audio_codec", word(1)
		case strings.HasPrefix(why, "audio converted to "):
			return "audio_limit", ""
		case why == "audio must be encoded to match the output profile":
			return "client_setting", ""
		case why == "Ether chose HLS delivery":
			hls = true
		case strings.HasPrefix(why, "audio processing"):
			return "audio_processing", ""
		case strings.HasPrefix(why, "audio."):
			return "audio_limit", strings.TrimPrefix(word(0), "audio.")
		case strings.HasPrefix(why, "video codec "):
			return "video_codec", word(2)
		case strings.HasPrefix(why, "video profile ") || strings.HasPrefix(why, "video level "):
			return "video_profile", word(2)
		case strings.HasPrefix(why, "bitrate "):
			return "bitrate", ""
		case strings.HasPrefix(why, "burning in ") && strings.HasSuffix(why, " subtitles"):
			return "subtitles", word(2)
		case strings.HasSuffix(why, "subtitles must be burned in"):
			return "subtitles", word(0)
		case strings.HasPrefix(why, "container "):
			return "container", word(1)
		case strings.HasPrefix(why, "client lacks"), strings.Contains(why, "Dolby Vision"), strings.HasPrefix(why, "tone-mapping "):
			return "hdr", ""
		case strings.HasSuffix(why, "not allowed by client"):
			return "client_setting", ""
		case len(f) >= 3 && f[1] == "exceeds" && strings.HasSuffix(f[0], "p"):
			return "resolution", strings.TrimSuffix(word(2), "p")
		}
	}
	if audioOnly {
		return "audio_codec", ""
	}
	if hls {
		return "server_delivery", ""
	}
	return "other", ""
}

// ExperienceMetrics summarises one viewer's (or the household's) plays.
type ExperienceMetrics struct {
	Plays               int              `json:"plays"`
	MeasuredPlays       int              `json:"measuredPlays"`
	StartMedianMS       *int64           `json:"startMedianMs"`
	StartP90MS          *int64           `json:"startP90Ms"`
	BufferEventsPerHour *float64         `json:"bufferEventsPerHour"`
	BufferMS            int64            `json:"bufferMs"`
	MeasuredWatchedMS   int64            `json:"measuredWatchedMs"`
	PreSessionFailures  int              `json:"preSessionFailures"`
	FailedStarts        int              `json:"failedStarts"`
	FailedReasons       []ReasonCount    `json:"failedReasons"`
	Decisions           DecisionCounts   `json:"decisions"`
	TopTranscodeReason  *TranscodeReason `json:"topTranscodeReason"`
	SourceKbps          *int             `json:"sourceKbps"`
	DeliveredKbps       *int             `json:"deliveredKbps"`
	UHDPct              *float64         `json:"uhdPct"`
	HDRPct              *float64         `json:"hdrPct"`
	Switches            int              `json:"switches"`
	DownSwitches        int              `json:"downSwitches"`
	Finished            int              `json:"finished"`
	Abandoned           int              `json:"abandoned"`
	RemotePct           *float64         `json:"remotePct"`
	WatchedMS           int64            `json:"watchedMs"`
	// TopDevice is the device with the most plays, as recorded.
	TopDevice *DeviceCount `json:"topDevice"`
}
type DeviceCount struct {
	Name  string `json:"name"`
	Plays int    `json:"plays"`
}
type ReasonCount struct {
	Reason string `json:"reason"`
	Count  int    `json:"count"`
}
type DecisionCounts struct {
	DirectPlay int `json:"directplay"`
	Remux      int `json:"copy"`
	Transcode  int `json:"transcode"`
}
type TranscodeReason struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
	Count  int    `json:"count"`
}

// ExperiencePlay is one recorded play with its experience.
type ExperiencePlay struct {
	ID                string `json:"id"`
	UserID            int64  `json:"userId"`
	Username          string `json:"-"`
	Title             string `json:"title"`
	ChannelID         string `json:"channelId,omitempty"`
	ChannelName       string `json:"channelName,omitempty"`
	ChannelNumber     string `json:"channelNumber,omitempty"`
	Device            string `json:"device"`
	Platform          string `json:"platform"`
	Started           int64  `json:"started"`
	Ended             int64  `json:"-"`
	Measured          bool   `json:"measured"`
	StartMS           *int64 `json:"startMs"`
	BufferEvents      *int   `json:"bufferEvents"`
	BufferMS          *int64 `json:"bufferMs"`
	Failed            bool   `json:"failed"`
	Error             string `json:"error"`
	Decision          string `json:"decision"`
	DeliveryKind      string `json:"deliveryKind"`
	TranscodeNodeID   string `json:"transcodeNodeId,omitempty"`
	TranscodeNodeName string `json:"transcodeNodeName,omitempty"`
	ReasonKind        string `json:"reasonKind"`
	ReasonDetail      string `json:"reasonDetail"`
	QualityFallback   string `json:"qualityFallback,omitempty"`
	Origin            string `json:"origin"`
	AttemptMS         *int64 `json:"attemptMs,omitempty"`
	SourceIndexer     string `json:"sourceIndexer,omitempty"`
	Release           string `json:"release"`
	Remote            bool   `json:"remote"`
	WatchedMS         int64  `json:"watchedMs"`
	DurationMS        int64  `json:"durationMs"`
	Switches          int    `json:"switches"`
	Completed         bool   `json:"-"`

	downSwitches, sourceKbps, deliveredKbps int // delivered: bytes over watched time
	uhd, hdr, pictured                      bool
}

type ExperienceViewerRow struct {
	UserID   int64             `json:"userId"`
	Username string            `json:"username"`
	Metrics  ExperienceMetrics `json:"metrics"`
}
type ExperienceOverview struct {
	Days          int                   `json:"days"`
	Since         int64                 `json:"since"`
	MeasuredSince int64                 `json:"measuredSince"`
	Household     ExperienceMetrics     `json:"household"`
	Viewers       []ExperienceViewerRow `json:"viewers"`
}
type ExperienceDay struct {
	Day                 string   `json:"day"`
	Plays               int      `json:"plays"`
	StartMedianMS       *int64   `json:"startMedianMs"`
	BufferEventsPerHour *float64 `json:"bufferEventsPerHour"`
}

// ExperienceCause is the most likely cause of a viewer's experience, picked
// by simple rules; the console words it.
type ExperienceCause struct {
	Kind         string   `json:"kind"`
	Reason       string   `json:"reason,omitempty"`
	Count        int      `json:"count,omitempty"`
	RemotePct    float64  `json:"remotePct,omitempty"`
	SourceKbps   int      `json:"sourceKbps,omitempty"`
	Device       string   `json:"device,omitempty"`
	ReasonKind   string   `json:"reasonKind,omitempty"`
	ReasonDetail string   `json:"reasonDetail,omitempty"`
	Share        float64  `json:"share,omitempty"`
	Switches     int      `json:"switches,omitempty"`
	Plays        int      `json:"plays,omitempty"`
	MedianMS     int64    `json:"medianMs,omitempty"`
	PerHour      *float64 `json:"perHour,omitempty"`
}
type ExperienceViewer struct {
	UserID        int64             `json:"userId"`
	Username      string            `json:"username"`
	Days          int               `json:"days"`
	Since         int64             `json:"since"`
	MeasuredSince int64             `json:"measuredSince"`
	Metrics       ExperienceMetrics `json:"metrics"`
	Trend         []ExperienceDay   `json:"trend"`
	Plays         []ExperiencePlay  `json:"plays"`
	Cause         ExperienceCause   `json:"cause"`
}

// Older rows, pre-session attempts, and clients that don't report timelines
// have no start measurement. A measured zero is valid.
const experienceMeasured = `(attempt_ms IS NULL AND measured=1 AND played=1)`
const measuredStartMS = `CASE WHEN ` + experienceMeasured + ` AND pictured=1 AND ttff_ms>=0 THEN ttff_ms END`

var experienceColumns = `id,user_id,username,title,channel_id,channel_name,channel_number,platform,device,decision,started,ended,bytes,watched_ms,duration_ms,completed,failovers,error,` + experienceMeasured + `,pictured,` + measuredStartMS + `,` + experienceFailedStart + `,buffer_events,buffer_ms,down_failovers,source_kbps,uhd,hdr,remote,origin,release_name,reason_kind,reason_detail,quality_fallback,source_indexer,attempt_ms` + `,` + deliveryKind + `,transcode_node_id`

// realPlay includes delivered media and measured session starts.
const realPlay = `(attempt_ms IS NULL AND (` + confirmedDelivery + ` OR ` + advancedPlayback + ` OR ` + failedStart + ` OR (measured=1 AND played=1)))`

// detailPlay admits both diagnostic attempts and recorded History failures.
const detailPlay = `(` + realPlay + ` OR attempt_ms IS NOT NULL OR error<>'')`

func (s *Service) experienceRowsFilter(ctx context.Context, where, filter string, limit int, args ...any) ([]ExperiencePlay, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+experienceColumns+` FROM stats_plays WHERE `+where+` AND `+filter+` ORDER BY started DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ExperiencePlay{}
	for rows.Next() {
		var p ExperiencePlay
		var pictured, events, uhd, hdr, remote int
		var bufferMS, bytes int64
		if err := rows.Scan(&p.ID, &p.UserID, &p.Username, &p.Title, &p.ChannelID, &p.ChannelName, &p.ChannelNumber, &p.Platform, &p.Device, &p.Decision, &p.Started, &p.Ended, &bytes, &p.WatchedMS, &p.DurationMS, &p.Completed, &p.Switches, &p.Error,
			&p.Measured, &pictured, &p.StartMS, &p.Failed, &events, &bufferMS, &p.downSwitches, &p.sourceKbps, &uhd, &hdr, &remote, &p.Origin, &p.Release, &p.ReasonKind, &p.ReasonDetail, &p.QualityFallback, &p.SourceIndexer, &p.AttemptMS, &p.DeliveryKind, &p.TranscodeNodeID); err != nil {
			return nil, err
		}
		p.Error = clampTimelineText(p.Error)
		p.TranscodeNodeName = s.resolveNodeName(p.TranscodeNodeID)
		p.uhd, p.hdr, p.Remote = uhd == 1, hdr == 1, remote == 1
		if bytes > 0 && p.WatchedMS >= abandonWindow.Milliseconds() {
			// Delivered bitrate is the viewing's bytes over its watched
			// time; short plays are left out because read-ahead dominates.
			p.deliveredKbps = int(bytes * 8 / p.WatchedMS)
		}
		p.pictured = p.AttemptMS == nil && !p.Failed && (!p.Measured || pictured == 1)
		if p.Measured {
			p.BufferEvents, p.BufferMS = &events, &bufferMS
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Service) measuredSince(ctx context.Context) int64 {
	var at int64
	_ = s.db.QueryRowContext(ctx, `SELECT at FROM stats_snapshots WHERE kind=?`, measuredSinceKind).Scan(&at)
	return at
}

func percentile(sorted []int64, p float64) *int64 {
	if len(sorted) == 0 {
		return nil
	}
	i := int(float64(len(sorted))*p+0.999999) - 1 // nearest rank
	v := sorted[min(max(i, 0), len(sorted)-1)]
	return &v
}

func pct(part, whole int64) *float64 {
	if whole <= 0 {
		return nil
	}
	v := float64(part) * 100 / float64(whole)
	return &v
}

func perHour(events int, watchedMS int64) *float64 {
	if watchedMS < time.Minute.Milliseconds() {
		return nil
	}
	v := float64(events) * 3600000 / float64(watchedMS)
	return &v
}

func metrics(plays []ExperiencePlay) ExperienceMetrics {
	m := ExperienceMetrics{FailedReasons: []ReasonCount{}}
	var starts []int64
	var events int
	var watched, sourceW, sourceSum, deliveredW, deliveredSum, uhdW, hdrW, mediaW, remoteW, measuredW int64
	failed := map[string]int{}
	reasons := map[[2]string]int{}
	devices := map[string]int{}
	for _, p := range plays {
		if p.Failed {
			m.FailedStarts++
			failed[p.Error]++
		}
		if p.AttemptMS != nil {
			if p.Failed {
				m.PreSessionFailures++
			}
			continue
		}
		m.Plays++
		if device := cmp.Or(p.Device, p.Platform); device != "" {
			devices[device]++
		}
		switch p.DeliveryKind {
		case "direct-play":
			m.Decisions.DirectPlay++
		case "direct-stream":
			m.Decisions.Remux++
		case "audio-transcode", "transcode":
			m.Decisions.Transcode++
			if p.ReasonKind != "" {
				reasons[[2]string{p.ReasonKind, p.ReasonDetail}]++
			}
		}
		m.Switches += p.Switches
		m.DownSwitches += p.downSwitches
		watched += p.WatchedMS
		if p.Completed {
			m.Finished++
		} else if p.Ended > 0 && !p.Failed && p.ChannelID == "" && (p.Origin != "Catch-up" || p.WatchedMS > 0) && p.WatchedMS < abandonWindow.Milliseconds() {
			m.Abandoned++
		}
		if p.sourceKbps > 0 && p.WatchedMS > 0 {
			sourceW += p.WatchedMS
			sourceSum += int64(p.sourceKbps) * p.WatchedMS
			mediaW += p.WatchedMS
			if p.uhd {
				uhdW += p.WatchedMS
			}
			if p.hdr {
				hdrW += p.WatchedMS
			}
		}
		if p.deliveredKbps > 0 && p.WatchedMS > 0 {
			deliveredW += p.WatchedMS
			deliveredSum += int64(p.deliveredKbps) * p.WatchedMS
		}
		if !p.Measured {
			continue
		}
		m.MeasuredPlays++
		measuredW += p.WatchedMS
		if p.Remote {
			remoteW += p.WatchedMS
		}
		if p.StartMS != nil {
			starts = append(starts, *p.StartMS)
		}
		if p.pictured {
			m.MeasuredWatchedMS += p.WatchedMS
			events += *p.BufferEvents
			m.BufferMS += *p.BufferMS
		}
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i] < starts[j] })
	m.StartMedianMS, m.StartP90MS = percentile(starts, 0.5), percentile(starts, 0.9)
	m.BufferEventsPerHour = perHour(events, m.MeasuredWatchedMS)
	if sourceW > 0 {
		v := int(sourceSum / sourceW)
		m.SourceKbps = &v
	}
	if deliveredW > 0 {
		v := int(deliveredSum / deliveredW)
		m.DeliveredKbps = &v
	}
	m.UHDPct, m.HDRPct = pct(uhdW, mediaW), pct(hdrW, mediaW)
	m.RemotePct = pct(remoteW, measuredW)
	m.WatchedMS = watched
	for name, n := range devices {
		if top := m.TopDevice; top == nil || n > top.Plays || (n == top.Plays && name < top.Name) {
			m.TopDevice = &DeviceCount{Name: name, Plays: n}
		}
	}
	for reason, n := range failed {
		m.FailedReasons = append(m.FailedReasons, ReasonCount{reason, n})
	}
	sort.Slice(m.FailedReasons, func(i, j int) bool {
		a, b := m.FailedReasons[i], m.FailedReasons[j]
		return a.Count > b.Count || (a.Count == b.Count && a.Reason < b.Reason)
	})
	m.FailedReasons = m.FailedReasons[:min(3, len(m.FailedReasons))]
	for k, n := range reasons {
		top := m.TopTranscodeReason
		if top == nil || n > top.Count || (n == top.Count && k[0]+k[1] < top.Kind+top.Detail) {
			m.TopTranscodeReason = &TranscodeReason{Kind: k[0], Detail: k[1], Count: n}
		}
	}
	return m
}

// badness orders viewers worst first: failed starts, then slow starts,
// then buffering, each against the console's targets.
func badness(m ExperienceMetrics) float64 {
	score := 0.0
	if starts := m.MeasuredPlays + m.PreSessionFailures; starts > 0 {
		score += 100 * float64(m.FailedStarts) / float64(starts)
	}
	if m.StartMedianMS != nil {
		score += float64(*m.StartMedianMS) / 1000
	}
	if m.BufferEventsPerHour != nil {
		score += 5 * *m.BufferEventsPerHour
	}
	return score
}

func experienceDays(r *http.Request) int {
	if r.URL.Query().Get("days") == "30" {
		return 30
	}
	return 7
}

// Read diagnostics with their own limit so they never displace plays in a window.
func (s *Service) experienceWindow(ctx context.Context, limit int, where string, args ...any) ([]ExperiencePlay, error) {
	plays, err := s.experienceRowsFilter(ctx, where, realPlay, limit, args...)
	if err != nil {
		return nil, err
	}
	attempts, err := s.experienceRowsFilter(ctx, where, `attempt_ms IS NOT NULL`, limit, args...)
	if err != nil {
		return nil, err
	}
	if len(plays) == limit && len(plays) > 0 {
		// The play window was truncated: count only attempts inside the span
		// the plays cover, so failure rates compare like with like.
		oldest := plays[len(plays)-1].Started
		kept := attempts[:0]
		for _, a := range attempts {
			if a.Started >= oldest {
				kept = append(kept, a)
			}
		}
		attempts = kept
	}
	outcomes := append(plays, attempts...)
	sort.SliceStable(outcomes, func(i, j int) bool { return outcomes[i].Started > outcomes[j].Started })
	return outcomes, nil
}

// Experience returns the household and per-viewer experience for the last
// days (7 or 30).
func (s *Service) Experience(ctx context.Context, days int) (ExperienceOverview, error) {
	since := s.opts.Now().UTC().AddDate(0, 0, -days)
	out := ExperienceOverview{Days: days, Since: since.Unix(), MeasuredSince: s.measuredSince(ctx), Viewers: []ExperienceViewerRow{}}
	plays, err := s.experienceWindow(ctx, experienceRowCap, `started>=?`, since.Unix())
	if err != nil {
		return out, err
	}
	out.Household = metrics(plays)
	by := map[int64][]ExperiencePlay{}
	names := map[int64]string{}
	for _, p := range plays {
		by[p.UserID] = append(by[p.UserID], p)
		if names[p.UserID] == "" {
			names[p.UserID] = p.Username // newest first
		}
	}
	for id, list := range by {
		out.Viewers = append(out.Viewers, ExperienceViewerRow{UserID: id, Username: names[id], Metrics: metrics(list)})
	}
	sort.Slice(out.Viewers, func(i, j int) bool {
		a, b := badness(out.Viewers[i].Metrics), badness(out.Viewers[j].Metrics)
		return a > b || (a == b && out.Viewers[i].UserID < out.Viewers[j].UserID)
	})
	return out, nil
}

// ExperienceForViewer returns one viewer's metrics, daily trend, last 20
// plays and the most likely cause of a poor experience.
func (s *Service) ExperienceForViewer(ctx context.Context, user int64, days int) (ExperienceViewer, error) {
	now := s.opts.Now().UTC()
	since := now.AddDate(0, 0, -days)
	out := ExperienceViewer{UserID: user, Days: days, Since: since.Unix(), MeasuredSince: s.measuredSince(ctx), Trend: []ExperienceDay{}}
	plays, err := s.experienceWindow(ctx, experienceRowCap, `user_id=? AND started>=?`, user, since.Unix())
	if err != nil {
		return out, err
	}
	out.Metrics = metrics(plays)
	// Include terminal admissions while leaving background observations in diagnostics.
	recent, err := s.experienceRowsFilter(ctx, `user_id=?`,
		`(`+realPlay+` OR (start_failed=1 AND (attempt_ms IS NULL OR id LIKE '`+refusalRowPrefix+`%')))`, 20, user)
	if err != nil {
		return out, err
	}
	out.Plays = recent
	if len(recent) > 0 {
		out.Username = recent[0].Username
	} else if len(plays) > 0 {
		out.Username = plays[0].Username
	}
	byDay := map[string][]ExperiencePlay{}
	for _, p := range plays {
		d := time.Unix(p.Started, 0).UTC().Format("2006-01-02")
		byDay[d] = append(byDay[d], p)
	}
	first := time.Date(since.Year(), since.Month(), since.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
	for d := first; !d.After(now); d = d.AddDate(0, 0, 1) {
		label := d.Format("2006-01-02")
		m := metrics(byDay[label])
		out.Trend = append(out.Trend, ExperienceDay{Day: label, Plays: m.Plays, StartMedianMS: m.StartMedianMS, BufferEventsPerHour: m.BufferEventsPerHour})
	}
	out.Cause = cause(out.Metrics, plays)
	return out, nil
}

// Thresholds behind the cause sentence and the console's colour cues.
const (
	goodStartMS       = 5000
	goodBufferPerHour = 1.0
	highAwayKbps      = 15000
)

func cause(m ExperienceMetrics, plays []ExperiencePlay) ExperienceCause {
	if m.FailedStarts >= 2 && m.FailedStarts*5 >= m.MeasuredPlays+m.PreSessionFailures {
		c := ExperienceCause{Kind: "failed_starts", Count: m.FailedStarts}
		if len(m.FailedReasons) > 0 {
			c.Reason = m.FailedReasons[0].Reason
		}
		return c
	}
	if m.Plays == 0 {
		return ExperienceCause{Kind: "not_enough_data"}
	}
	var linkPlays int
	for _, p := range plays {
		if strings.HasPrefix(p.QualityFallback, core.ClientLinkQualityPrefix) {
			linkPlays++
		}
	}
	if linkPlays > 0 {
		c := ExperienceCause{Kind: "away_bitrate", Count: linkPlays}
		if m.RemotePct != nil {
			c.RemotePct = *m.RemotePct
		}
		if m.SourceKbps != nil {
			c.SourceKbps = *m.SourceKbps
		}
		return c
	}
	slow := m.StartMedianMS != nil && *m.StartMedianMS > goodStartMS
	buffering := m.BufferEventsPerHour != nil && *m.BufferEventsPerHour >= goodBufferPerHour
	if (slow || buffering || m.DownSwitches > 0) && m.RemotePct != nil && *m.RemotePct >= 50 && m.SourceKbps != nil && *m.SourceKbps >= highAwayKbps {
		return ExperienceCause{Kind: "away_bitrate", RemotePct: *m.RemotePct, SourceKbps: *m.SourceKbps}
	}
	if m.Switches >= 2 && m.Switches*10 >= m.Plays*3 {
		return ExperienceCause{Kind: "source_switches", Switches: m.Switches, Plays: m.Plays}
	}
	if m.MeasuredPlays == 0 {
		// Older plays carry no start time or buffering: nothing to judge.
		return ExperienceCause{Kind: "not_enough_data"}
	}
	transcodes := func() *ExperienceCause {
		if m.Decisions.Transcode*2 < m.Plays {
			return nil
		}
		type key struct{ device, kind, detail string }
		groups := map[key]int{}
		var best key
		for _, p := range plays {
			if (p.DeliveryKind != "transcode" && p.DeliveryKind != "audio-transcode") || p.ReasonKind == "" {
				continue
			}
			device := p.Device
			if device == "" {
				device = p.Platform
			}
			k := key{device, p.ReasonKind, p.ReasonDetail}
			groups[k]++
			if groups[k] > groups[best] || (groups[k] == groups[best] && k.device+k.kind+k.detail < best.device+best.kind+best.detail) {
				best = k
			}
		}
		n := groups[best]
		if n < 2 || n*2 < m.Decisions.Transcode {
			return nil
		}
		return &ExperienceCause{Kind: "transcode_device", Device: best.device, ReasonKind: best.kind, ReasonDetail: best.detail, Share: float64(n) * 100 / float64(m.Plays)}
	}
	if slow || buffering {
		if c := transcodes(); c != nil {
			return *c
		}
		if slow {
			return ExperienceCause{Kind: "slow_starts", MedianMS: *m.StartMedianMS}
		}
		return ExperienceCause{Kind: "buffering", PerHour: m.BufferEventsPerHour}
	}
	if c := transcodes(); c != nil {
		return *c
	}
	return ExperienceCause{Kind: "none"}
}

// ExperienceHandler serves Activity › Experience; mount it behind owner
// authentication with /experience stripped.
func (s *Service) ExperienceHandler() http.Handler {
	m := &route.Mux{}
	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.Experience(r.Context(), experienceDays(r))
		if err != nil {
			fail(w, 500, "Experience unavailable")
			return
		}
		reply(w, 200, v)
	})
	m.HandleFunc("GET /viewers/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			fail(w, 400, "Invalid viewer")
			return
		}
		v, err := s.ExperienceForViewer(r.Context(), id, experienceDays(r))
		if err != nil {
			fail(w, 500, "Experience unavailable")
			return
		}
		reply(w, 200, v)
	})
	return m
}

// PlayByID returns one recorded or live play with its experience fields merged
// into the History play's; nil when unknown. A live session whose id was
// coalesced into an earlier viewing row (or has not yet written a row) resolves
// directly through the in-memory viewing/session lookup without scanning history.
func (s *Service) PlayByID(ctx context.Context, id string) (map[string]any, error) {
	now := s.opts.Now().UTC()
	live, isLive := s.liveSession(id)
	s.vmu.Lock()
	lv, hasViewing := s.viewings.lookup(id, live, now)
	s.vmu.Unlock()

	rowID := id
	if hasViewing && lv.row != "" {
		rowID = lv.row
	}
	exp, err := s.experienceRowsFilter(ctx, `id=?`, detailPlay, 1, rowID)
	if err != nil {
		return nil, err
	}
	if len(exp) == 0 {
		if isLive && live != nil {
			return s.livePlayDetail(id, live, lv, hasViewing, now), nil
		}
		return nil, nil
	}
	var p Play
	var outcome string
	err = s.db.QueryRowContext(ctx, `SELECT id,user_id,rating_key,username,title,channel_id,channel_name,channel_number,live_source_name,live_login_label,live_login_number,platform,device,decision,client_protocol,started,updated,ended,bytes,watched_ms,duration_ms,completed,failovers,error,client_ip,`+historyFailedStart+`,`+deliveryKind+`,attempt_outcome,transcode_node_id FROM stats_plays WHERE id=?`, rowID).
		Scan(&p.ID, &p.UserID, &p.Key, &p.Username, &p.Title, &p.ChannelID, &p.ChannelName, &p.ChannelNumber, &p.LiveSourceName, &p.LiveLoginLabel, &p.LiveLoginNumber, &p.Platform, &p.Device, &p.Decision, &p.ClientProtocol, &p.Started, &p.Updated, &p.Ended, &p.Bytes, &p.WatchedMS, &p.DurationMS, &p.Completed, &p.Failovers, &p.Error, &p.IP, &p.FailedStart, &p.DeliveryKind, &outcome, &p.TranscodeNodeID)
	if err != nil {
		return nil, err
	}
	p.Error = clampTimelineText(p.Error)
	p.AttemptOutcome = decodeAttemptOutcome(outcome)
	p.TranscodeNodeName = s.resolveNodeName(p.TranscodeNodeID)
	out := map[string]any{}
	for _, v := range []any{p, exp[0]} {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &out); err != nil {
			return nil, err
		}
	}
	var sourceKbps, uhd, hdr int
	var release string
	var chapterCount *int
	var releaseID string
	err = s.db.QueryRowContext(ctx, `SELECT source_kbps,uhd,hdr,release_name,chapter_count,release_id FROM stats_plays WHERE id=?`, rowID).Scan(&sourceKbps, &uhd, &hdr, &release, &chapterCount, &releaseID)
	if err != nil {
		return nil, err
	}
	out["id"] = id
	if p.FailedStart {
		out["failed"] = true
	}
	out["sourceKbps"], out["uhd"], out["hdr"], out["releaseName"] = sourceKbps, uhd != 0, hdr != 0, release
	out["chapterCount"] = chapterCount
	out["releaseId"] = releaseID
	out["ttffMs"] = exp[0].StartMS
	out["avgBitrateKbps"] = playDetailBitrate(p.Bytes, sourceKbps)
	var ipStr string
	if p.IP != nil {
		ipStr = *p.IP
	}
	out["networkReason"] = s.localityReason(ipStr, exp[0].Remote)
	// Older history classified only the first clause of the decision.
	if (p.Decision == string(core.DecisionRemux) || p.Decision == string(core.DecisionTranscode)) &&
		(exp[0].ReasonKind == "" || exp[0].ReasonKind == "other" || exp[0].ReasonKind == "hdr") {
		var message, reason string
		err := s.db.QueryRowContext(ctx, `SELECT message, detail FROM stats_play_timeline
			WHERE play_id=? AND entry_type='event' AND kind IN ('decision', 'quality')
			ORDER BY at_ms DESC, seq DESC LIMIT 1`, rowID).Scan(&message, &reason)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if kind, detail := classifyTimelineReason(message, reason); kind != "" && kind != "other" &&
			(exp[0].ReasonKind != "hdr" || strings.HasPrefix(kind, "audio_")) {
			out["reasonKind"], out["reasonDetail"] = kind, detail
		}
	}
	if isLive && live != nil {
		s.overlayLivePlay(out, live, lv, hasViewing, p.Bytes, p.Failovers, p.WatchedMS, now)
	}
	return out, nil
}

// Delivered bytes can include read-ahead and retries, while watched time only
// counts credited playback. Without a delivered media duration, use the
// release's average bitrate when media was actually transferred.
func playDetailBitrate(bytes int64, sourceKbps int) float64 {
	if bytes <= 0 || sourceKbps <= 0 {
		return 0
	}
	return float64(sourceKbps)
}

func liveRelease(p *core.PlaySession) string {
	if p == nil {
		return ""
	}
	r := frontend.PlayingReleaseName(p)
	if p.Resolution == nil && p.PlaybackSource != nil {
		r = p.PlaybackSource.ReleaseName
	}
	if len(r) > maxReleaseName {
		r = r[:maxReleaseName]
	}
	return r
}

func liveOrigin(p *core.PlaySession) string {
	if p.Resolution != nil && p.LiveChannel == nil {
		return frontend.PlayingSourceOrigin(p)
	}
	return p.Origin
}

func (s *Service) localityReason(ip string, remote bool) string {
	if s.opts.LocalityReason != nil {
		return s.opts.LocalityReason(ip, remote)
	}
	return clientnet.LocalityReason(ip, remote)
}

func (s *Service) livePlayDetail(id string, live *core.PlaySession, lv liveViewing, hasViewing bool, now time.Time) map[string]any {
	rel := liveRelease(live)
	q := measure(live, rel)
	started := live.StartedAt
	if hasViewing && !lv.started.IsZero() {
		started = lv.started
	}
	if started.IsZero() {
		started = now
	}
	bytes := live.BytesServed
	watchedMS := max(liveWatchedMS(*live, now), vodWatchedMS(*live))
	failovers := live.Failovers
	exp := live.Experience
	if hasViewing {
		bytes = max(bytes, lv.totals.bytes)
		watchedMS = max(watchedMS, lv.totals.watchedMS)
		failovers = max(failovers, lv.totals.failovers)
		if lv.exp != nil {
			exp = lv.exp
		}
	}
	var ip any
	if live.Client.ClientIP != "" {
		ip = live.Client.ClientIP
	}
	measured := exp != nil && exp.Requested
	var startMS, bufferMS any
	var bufferEvents any
	if measured {
		bufferEvents = exp.BufferEvents
		ms := exp.Buffering.Milliseconds()
		bufferMS = ms
		if exp.Pictured && exp.StartTime >= 0 {
			ttff := exp.StartTime.Milliseconds()
			startMS = ttff
		}
	}
	ratingKey := int64(live.Key)
	durationMS := live.Info.Duration.Milliseconds()
	if live.LiveChannel != nil {
		ratingKey = 0
		durationMS = 0
	}
	avgBitrateKbps := playDetailBitrate(bytes, q.sourceKbps)
	out := map[string]any{
		"id":             id,
		"userId":         live.UserID,
		"ratingKey":      ratingKey,
		"username":       live.Username,
		"title":          live.TitleName,
		"platform":       live.Client.Platform,
		"device":         cmp.Or(live.Client.DeviceName, live.Client.Device),
		"decision":       string(live.Decision),
		"deliveryKind":   sessionDeliveryKind(live),
		"started":        started.Unix(),
		"updated":        now.Unix(),
		"ended":          int64(0),
		"bytes":          bytes,
		"watchedMs":      watchedMS,
		"durationMs":     durationMS,
		"completed":      false,
		"failovers":      failovers,
		"switches":       failovers,
		"error":          "",
		"ip":             ip,
		"networkReason":  s.localityReason(live.Client.ClientIP, live.Client.Remote),
		"measured":       measured,
		"startMs":        startMS,
		"ttffMs":         startMS,
		"bufferEvents":   bufferEvents,
		"bufferMs":       bufferMS,
		"failed":         false,
		"reasonKind":     q.reasonKind,
		"reasonDetail":   q.reasonDetail,
		"origin":         liveOrigin(live),
		"release":        rel,
		"releaseName":    rel,
		"releaseId":      live.SourceReleaseID(),
		"remote":         live.Client.Remote,
		"sourceKbps":     q.sourceKbps,
		"chapterCount":   live.ProbedChapterCount(),
		"avgBitrateKbps": avgBitrateKbps,
		"uhd":            q.uhd != 0,
		"hdr":            q.hdr != 0,
	}
	if live.LiveChannel != nil {
		if cid := cmp.Or(live.LiveChannel.ID, live.LiveChannel.Name); cid != "" {
			out["channelId"] = cid
		}
		if cname := cmp.Or(live.LiveChannel.Name, live.TitleName); cname != "" {
			out["channelName"] = cname
		}
		if live.LiveChannel.Number != "" {
			out["channelNumber"] = live.LiveChannel.Number
		}
		if provider := live.LiveChannel.Provider; provider != nil {
			out["liveSourceName"] = provider.SourceName
			out["liveLoginLabel"] = provider.LoginLabel
			out["liveLoginNumber"] = provider.LoginNumber
		}
	}
	if live.QualityFallback != "" {
		out["qualityFallback"] = live.QualityFallback
	}
	if tcNode := s.effectiveTranscodeNodeID(live); tcNode != "" {
		out["transcodeNodeId"] = tcNode
		out["transcodeNodeName"] = s.resolveNodeName(tcNode)
	}
	return out
}

func (s *Service) overlayLivePlay(out map[string]any, live *core.PlaySession, lv liveViewing, hasViewing bool, dbBytes int64, dbFailovers int, watchedMS int64, now time.Time) {
	out["chapterCount"] = live.ProbedChapterCount()
	out["ended"] = int64(0)
	out["updated"] = now.Unix()
	bytes := max(dbBytes, live.BytesServed)
	watchedMS = max(watchedMS, liveWatchedMS(*live, now), vodWatchedMS(*live))
	failovers := max(dbFailovers, live.Failovers)
	exp := live.Experience
	if hasViewing {
		bytes = max(bytes, lv.totals.bytes)
		watchedMS = max(watchedMS, lv.totals.watchedMS)
		failovers = max(failovers, lv.totals.failovers)
		if lv.exp != nil {
			exp = lv.exp
		}
	}
	out["bytes"] = bytes
	out["watchedMs"] = watchedMS
	out["failovers"] = failovers
	out["switches"] = failovers
	if sourceKbps := measure(live, "").sourceKbps; sourceKbps > 0 {
		out["sourceKbps"] = sourceKbps
	}
	sourceKbps, _ := out["sourceKbps"].(int)
	out["avgBitrateKbps"] = playDetailBitrate(bytes, sourceKbps)
	if live.LiveChannel != nil {
		if cid := cmp.Or(live.LiveChannel.ID, live.LiveChannel.Name); cid != "" {
			out["channelId"] = cid
		}
		if cname := cmp.Or(live.LiveChannel.Name, live.TitleName); cname != "" {
			out["channelName"] = cname
		}
		if live.LiveChannel.Number != "" {
			out["channelNumber"] = live.LiveChannel.Number
		}
		if provider := live.LiveChannel.Provider; provider != nil {
			out["liveSourceName"] = provider.SourceName
			out["liveLoginLabel"] = provider.LoginLabel
			out["liveLoginNumber"] = provider.LoginNumber
		}
	}
	if live.Decision != "" {
		out["decision"] = string(live.Decision)
		out["deliveryKind"] = sessionDeliveryKind(live)
		if live.Decision == core.DecisionRemux || live.Decision == core.DecisionTranscode {
			kind, detail := classifySessionReason(live)
			out["reasonKind"], out["reasonDetail"] = kind, detail
		} else {
			out["reasonKind"], out["reasonDetail"] = "", ""
		}
	}
	if live.QualityFallback != "" {
		out["qualityFallback"] = live.QualityFallback
	}
	if tcNode := s.effectiveTranscodeNodeID(live); tcNode != "" {
		out["transcodeNodeId"] = tcNode
		out["transcodeNodeName"] = s.resolveNodeName(tcNode)
	}
	if live.Resolution != nil {
		rel := liveRelease(live)
		out["release"], out["releaseName"] = rel, rel
		out["releaseId"] = live.SourceReleaseID()
	}
	if origin := liveOrigin(live); origin != "" || live.Resolution != nil {
		out["origin"] = origin
	}
	ipStr, _ := out["ip"].(string)
	if live.Client.ClientIP != "" {
		ipStr = live.Client.ClientIP
		out["ip"] = ipStr
	}
	out["remote"] = live.Client.Remote
	out["networkReason"] = s.localityReason(ipStr, live.Client.Remote)
	if device := cmp.Or(live.Client.DeviceName, live.Client.Device); device != "" {
		out["device"] = device
	}
	if live.Client.Platform != "" {
		out["platform"] = live.Client.Platform
	}
	if exp != nil && exp.Requested {
		out["measured"] = true
		out["failed"] = false
		out["bufferEvents"] = exp.BufferEvents
		out["bufferMs"] = exp.Buffering.Milliseconds()
		if exp.Pictured && exp.StartTime >= 0 {
			ttff := exp.StartTime.Milliseconds()
			out["startMs"], out["ttffMs"] = ttff, ttff
		}
	}
}
