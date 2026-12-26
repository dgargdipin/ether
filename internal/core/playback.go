package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// ---------------------------------------------------------------------------
// Transcoder (internal/transcode)

type HLSResume struct {
	FirstSegment int
	Generation   uint64
}

// HLSRamp freezes private HLS planning across config changes and replacement.
// Version 0 is legacy; version 1 with Segments 0 explicitly selects steady HLS.
// All fields are values so admission/request copies retain an immutable snapshot.
type HLSRamp struct {
	Version  int
	Segments int
	Duration time.Duration
}

// ArchiveRangeOpener opens the sequential loopback input at a session-relative
// offset. Release closes its upstream connection once the encoder is done.
type ArchiveRangeOpener func(context.Context, time.Duration) (ArchiveRangeInput, error)

type ArchiveRangeInput struct {
	URL     string
	Trim    time.Duration
	Release func()
}

// VelaOpeningPolicy is trusted admission data for a single VOD start.
type VelaOpeningPolicy struct {
	SustainableKbps     int
	RouteKbps           int
	SourceRouteKbps     int // Runtime rendition warming only.
	EpisodeOffset       time.Duration
	SeedHeight          int
	MaxWidth, MaxHeight int
	Uncertain           bool
	ObserveDelivery     func(int)
}

// VelaOpeningDecision describes the opening policy in playback decision logs.
type VelaOpeningDecision struct {
	RouteKbps int
	Reason    string
}

func (p VelaOpeningPolicy) Fits(peakKbps int) bool {
	return (p.SustainableKbps <= 0 || peakKbps <= p.SustainableKbps) &&
		(p.RouteKbps <= 0 || int64(peakKbps)*6 <= int64(p.RouteKbps)*5)
}

type HLSRequest struct {
	// PreviousHLS is the exact local producer that a lazy seek will replace.
	// It stays readable until the caller publishes the new plan.
	PreviousHLS HLSSession `json:"-"`

	// ReplaySource is the authorized source file revision for local opening reuse.
	ReplaySource string `json:"-"`

	// OpeningSourceBufferedUntil is the known source read-ahead at startup.
	OpeningSourceBufferedUntil time.Duration `json:"-"`

	// WaitForEncoder gives interactive starts a bounded wait at the local encoder.
	// EncoderViewer identifies a viewer in owner-only capacity diagnostics.
	WaitForEncoder bool   `json:"-"`
	EncoderViewer  string `json:"-"`

	// ShortMedia marks an extra such as a trailer for restart activity.
	ShortMedia bool `json:"-"`

	// ActivitySourceID links local encoder demand to its owning play.
	ActivitySourceID string `json:"-"`
	// ShortMediaActivity describes standalone clips without a playback source.
	// The caller supplies an immutable snapshot from the authenticated start.
	ShortMediaActivity *PlaySession `json:"-"`
	// MediaOwnerAlive checks the local playback binding for this encoder.
	// Distributed outputs use the cluster route and its retirement fence.
	MediaOwnerAlive func() bool `json:"-"`

	// PlaybackStartedAt is when the playback session behind this stream
	// started, for local startup timing logs only.
	PlaybackStartedAt time.Time        `json:"-"`
	CopyRecovery      *HLSCopyDelivery `json:"-"`

	// PMSDASH selects the single-video PMS manifest and five-second grid for Plex TV apps.
	PMSDASH bool
	// JoinAudioFragments writes each DASH audio segment as a single fragment,
	// for players that stop reading a segment partway through its fragments.
	JoinAudioFragments bool `json:",omitempty"`
	// QualityPinned preserves the viewer's chosen video quality during encoder selection.
	QualityPinned bool `json:",omitempty"`
	// FixedVelaRung is the selected track in a manual Vela presentation.
	FixedVelaRung string `json:"-"`
	// TryUnmeasuredSoftware allows an encode at the requested quality before
	// there is a speed sample for its software route.
	TryUnmeasuredSoftware bool `json:",omitempty"`
	// DASHOriginalQuality keeps an original-quality copy on its negotiated video track.
	DASHOriginalQuality bool

	// MediaGeneration is a trusted presentation namespace retained across encoder
	// recovery. A new playback start must use a fresh value; empty mints one.
	MediaGeneration string `json:",omitempty"`

	// AdaptiveHLS lets the player choose variants on the authored timeline.
	VelaOpening         *VelaOpeningPolicy `json:"-"`
	AdaptiveHLS         bool
	VelaRungSwitch      bool   `json:",omitempty"` // use Vela speed admission and foreground/spare rendition switching
	AdaptiveEncodeTop   bool   // use an encoded top when a copied clock cannot be verified
	AdaptiveUnavailable string // plan-time reason the HLS output must stay single-variant
	AdaptiveMaxKbps     int    // peak delivery cap, including audio and mux overhead

	// QualityRungs explicitly requests the lazy, policy-filtered file-session ladder.
	QualityRungs    bool
	QualityRungIDs  []string
	QualityVariants []QualityVariant `json:"-"`
	// SDRFallbackRungID names the quality rung an HDR master also lists as
	// its VIDEO-RANGE=SDR alternative, for players on an SDR output.
	SDRFallbackRungID string

	// LazyStart defers the first encoder until the client selects a rendition.
	LazyStart bool
	// StartupSegments delays the first media response until this many leading
	// segments are ready. Zero and one preserve immediate first-segment delivery.
	StartupSegments int
	// IndexedCopyOpening requests shorter leading segments in native Matroska
	// HLS. The encoder still serves each segment as soon as it is ready.
	IndexedCopyOpening int
	// LadderVideoCodecs restricts optional encoded rungs when non-nil.
	// An empty list permits only the primary decision.
	LadderVideoCodecs []string
	Diagnostics       bool
	// Continuous disables ramps and governor changes that introduce discontinuities.
	Continuous bool
	// StableTSOpening keeps one decoder configuration and clock per rendition
	// when the client has not negotiated format changes inside a TS playlist.
	StableTSOpening bool `json:"-"`
	// FirstSegmentAt is the title time a full-timeline (StartOffset zero)
	// client seeks to first, such as a Jellyfin resume point. The encoder
	// starts at that segment instead of at zero. Zero starts at the beginning.
	FirstSegmentAt time.Duration `json:",omitempty"`
	// RestartPosition warms an already published HLS timeline at the viewer's
	// source position without changing the segment grid or playlist origin.
	RestartPosition time.Duration `json:"-"`
	RestartSegment  *int          `json:"-"`
	Ramp            HLSRamp       `json:",omitzero"`
	Resume          *HLSResume    `json:",omitempty"`
	// RecoveryStart is trusted composition only; nil preserves legacy behavior.
	RecoveryStart *RecoveryStart `json:",omitempty"`

	// ManifestSessionID is a trusted host-assigned public session identifier used
	// only for DASH representation URL rendering. Empty retains SessionID. It
	// never changes encoder registry identity, source scope or retirement ownership.
	ManifestSessionID string
	// MultiviewGroup scopes live tile transcode accounting so all tiles in one
	// multiview group share a single transcode slot against MaxTranscodes.
	MultiviewGroup string `json:",omitempty"`

	// SlateText is trusted server-generated copy for a looping silent card.
	// It is never decoded from client requests. Info.Duration bounds the slot.
	SlateText []string `json:"-"`
	// SoftSubtitleStream, when set, asks the encoder to expose this embedded
	// text stream as ASS alongside its ordinary media output.
	SoftSubtitleStream *int
	// TextSubtitleStreams tees embedded text tracks from the HLS video input.
	TextSubtitleStreams []int `json:",omitempty"`
	// TextSubtitleSource is the host-verified file revision for durable cue windows.
	TextSubtitleSource string `json:",omitempty"`
	// SeekableTextSubtitles lets rendition requests extract windows ahead of video.
	SeekableTextSubtitles bool `json:"-"`
	// RequireIndependentProof emits HLS independence tags only when the
	// session can guarantee every advertised segment is independently decodable.
	// Zero preserves the legacy playlist contract for existing callers.
	RequireIndependentProof bool
	SessionID               string
	// ReleaseID identifies the initial source in manifest diagnostics.
	ReleaseID string
	InputURL  string // ffmpeg input; Ether serves sources on loopback HTTP with range support
	// LiveInput permits playlist demuxers for owner-configured live sources.
	// Ordinary resolved media must leave this false, even if duration is unknown.
	LiveInput bool
	// OwnedRelay enables in-process opening diagnostics for the Live TV relay.
	OwnedRelay bool `json:"-"`
	// RelayCopyChunks allows a private fMP4 copy cut to be read while it is written.
	RelayCopyChunks bool `json:"-"`
	// RelayCutEncode starts a low-latency encode on the retained copy output.
	RelayCutEncode bool `json:"-"`
	// LiveKeyframeInput identifies a trusted relay input aligned to a video keyframe.
	LiveKeyframeInput bool `json:"-"`
	// LiveKeyframeOpening opts an owned MPEG-TS relay into short initial cuts at keyframes.
	LiveKeyframeOpening bool `json:"-"`
	// ArchiveInput reads a finite provider range from a sequential HTTP
	// response. ArchiveTrim discards the provider's rounded leading time.
	ArchiveInput     bool               `json:"-"`
	ArchiveTrim      time.Duration      `json:"-"`
	OpenArchiveRange ArchiveRangeOpener `json:"-"`
	// MeasuredArchive publishes a growing playlist for eligible archive
	// remuxes. The caller can seek beyond its prefix by opening a new range.
	MeasuredArchive bool `json:"-"`
	// NoVideoTranscode enforces the owner's per-viewer "no video transcoding"
	// policy on this session (never re-encode video; LiveInput is unaffected).
	NoVideoTranscode bool `json:",omitempty"`
	// LiveFromBacklog starts a live HLS input at the first segment its
	// playlist lists (Live TV's relay trims that playlist to the channel's
	// stability reserve), so the backlog primes the reserve instead of the
	// demuxer's default three segments from the live edge.
	LiveFromBacklog bool
	// LiveEndOnEOF publishes the final live segments and ends the playlist
	// on a clean encoder exit, letting an owned relay splice the next input.
	LiveEndOnEOF bool `json:"-"`
	// CopyTimestamps preserves source timestamps for HTTP Matroska output.
	CopyTimestamps bool
	// InputHeaders are optional HTTP headers ffmpeg must send when reading
	// InputURL (e.g. for resolved trailer URLs). Transcoders that cannot
	// send headers ignore them; most resolved URLs need none (additive).
	InputHeaders map[string]string
	// InputLease is trusted host composition only, never decoded from wire
	// requests. A caller retains an unclaimed lease if admission fails early.
	InputLease  EncoderInputLease `json:"-"`
	Info        MediaInfo
	Decision    Decision
	StartOffset time.Duration
	// ResumeHint warms one speculative Matroska copy seek without moving the playlist origin.
	ResumeHint time.Duration `json:",omitempty"`
	// SegmentDuration defaults to 4s when zero (5s for DASH).
	SegmentDuration time.Duration
	// Protocol is ProtocolHLS (default when empty), ProtocolDASH, or
	// ProtocolHTTP (Plex for Mac / Desktop's chunked Matroska stream;
	// the constant lives with the other "http" protocol name in debrid.go).
	// A DASH session also implements DASHSession; an HTTP session also
	// implements HTTPSession. Transcoder.Session returns either as an
	// HLSSession, so type-assert to reach the protocol methods.
	Protocol string
}

// Streaming protocols of HLSRequest.Protocol.
const (
	ProtocolHLS  = "hls"
	ProtocolDASH = "dash"
)

// DASHSession is a running ffmpeg remux or transcode producing MPEG-DASH:
// a static, full-length MPD with separate video and audio representations
// of fMP4 segments addressed by number ($Number$, from 0). Its HLSSession
// methods map onto the first representation; ServePlaylist writes the MPD.
type DASHSession interface {
	HLSSession
	// ServeManifest writes the MPD.
	ServeManifest(w http.ResponseWriter, r *http.Request)
	// ServeInit writes the initialization segment of a representation.
	ServeInit(w http.ResponseWriter, r *http.Request, rep int)
	// ServeMedia writes media segment n of a representation, waiting for
	// ffmpeg and restarting it at the right offset when a seek jumps ahead.
	ServeMedia(w http.ResponseWriter, r *http.Request, rep, n int)
}

// HTTPSession is a running ffmpeg remux or transcode writing one
// streamable Matroska to the client (Plex for Mac protocol=http).
// ServeHTTP writes the chunked body; a later start with offset is a
// new StartHLS of the same session id.
type HTTPSession interface {
	HLSSession
	ServeHTTP(w http.ResponseWriter, r *http.Request)
}

// HLSSession is one running ffmpeg remux or transcode producing HLS (or
// DASH; see DASHSession).
type HLSSession interface {
	ID() string
	// ServePlaylist writes the media playlist (index.m3u8).
	ServePlaylist(w http.ResponseWriter, r *http.Request)
	// ServeSegment writes segment n, waiting for ffmpeg to produce it and
	// restarting ffmpeg at the right offset when a seek jumps ahead.
	ServeSegment(w http.ResponseWriter, r *http.Request, n int)
	// SwapInput restarts the session on a new input at the given position
	// (mid-stream failover). Segment numbering continues.
	SwapInput(ctx context.Context, inputURL string, info MediaInfo, at time.Duration) error
	LastAccess() time.Time
	Close() error
}

type Transcoder interface {
	Probe(ctx context.Context, inputURL string) (*MediaInfo, error)
	Decide(info MediaInfo, caps ClientCaps, opts DecideOptions) Decision
	// StartHLS starts an HLS session, a DASH session (a DASHSession)
	// when req.Protocol is ProtocolDASH, or an HTTP Matroska session
	// (an HTTPSession) when req.Protocol is ProtocolHTTP.
	StartHLS(ctx context.Context, req HLSRequest) (HLSSession, error)
	Session(id string) (HLSSession, bool)
	Stop(id string)
	HWAccel() HWAccel
}

// SubtitleExtractor is optionally implemented by transcoders that can write
// an embedded text subtitle stream as WebVTT, so a track picked mid-playback
// can be served from the transcode session without a restart. Image
// subtitles (PGS/VobSub) return an error.
type SubtitleExtractor interface {
	ExtractSubtitle(ctx context.Context, inputURL string, streamIndex int, codec string, w io.Writer) error
}

// AudioProcessing carries playback-only overrides. Nil toggles use the stored rules.
type AudioProcessing struct {
	NightMode *bool
	Dialogue  *bool
	// PlexBoostDialog is Plex's Boost Dialog switch; the owner maps it to
	// dialogue, night mode or both.
	PlexBoostDialog *bool
	Loudness        *bool
	VolumePercent   int
	Measurement     *Loudness
}

// RequestsFilters reports an explicit request to process the audio.
func (p AudioProcessing) RequestsFilters() bool {
	return (p.NightMode != nil && *p.NightMode) || (p.Dialogue != nil && *p.Dialogue) ||
		(p.PlexBoostDialog != nil && *p.PlexBoostDialog) || (p.Loudness != nil && *p.Loudness) ||
		(p.VolumePercent > 0 && p.VolumePercent != 100)
}

// DecideOptions are per-request choices from the Plex decision request.
type DecideOptions struct {
	// QualityPinned preserves the per-play quality during encoder selection.
	QualityPinned bool `json:",omitempty"`
	// UserSelectedQuality marks a client request known to come from its quality menu.
	UserSelectedQuality bool `json:",omitempty"`
	// AllowStreamSizeLimit carries the quality intent of an Infuse preset
	// to later playlist requests that supply explicit dimensions.
	AllowStreamSizeLimit bool `json:",omitempty"`
	// EncodeMaxWidth and EncodeMaxHeight bound an already necessary video
	// encode. They leave the original and video copy eligible.
	EncodeMaxWidth  int `json:",omitempty"`
	EncodeMaxHeight int `json:",omitempty"`
	// ScreenMaxHeight limits the output of an already necessary video encode.
	ScreenMaxHeight int
	// ToneMap limits apply only to HDR-to-SDR video conversion, never direct
	// playback or copy-only remux. Zero preserves the existing output budget.
	ToneMapMaxHeight, ToneMapMaxBitrateKbps int
	// SDRViewport bounds HDR sources for a client that declared SDR output.
	// The frontend leaves these zero for HDR output.
	SDRViewportMaxWidth  int `json:",omitempty"`
	SDRViewportMaxHeight int `json:",omitempty"`
	// DisableVideoTranscode prevents optional enhancement from promoting direct playback.
	DisableVideoTranscode bool
	// DisableDolbyVisionConversion retries an output profile that rejected an 8.1 remux.
	DisableDolbyVisionConversion bool
	// BudgetedDolbyVisionEncode qualifies the Main10 path for a delivery-budget step down.
	BudgetedDolbyVisionEncode bool `json:",omitempty"`

	// PreferMP4InterleaveRemux allows a copy-only remux for a streamed MP4 with distant tracks.
	PreferMP4InterleaveRemux bool `json:",omitempty"`

	DirectPlay   bool // client allows direct play
	DirectStream bool // client allows remux
	// PreferHLSCopyContainer selects an explicitly requested HLS container
	// over direct play when both video and audio can be copied.
	PreferHLSCopyContainer string `json:",omitempty"`
	// ServerHLS records when Ether chooses HLS instead of the allowed original delivery.
	ServerHLS       bool            `json:",omitempty"`
	MaxBitrateKbps  int             // client-requested cap (maxVideoBitrate)
	MaxHeight       int             // from videoResolution
	MaxWidth        int             // explicit output width ceiling
	AudioStream     int             // selected stream index, -1 default
	SubtitleStream  int             // -1 none
	AudioFilters    []string        // trusted owner/viewer audio processing; forces audio encoding
	AudioProcessing AudioProcessing `json:",omitzero"`
	// PreserveLosslessAudio skips optional audio encoding when conversion is off.
	PreserveLosslessAudio bool
	ForceAudioEncode      bool // a copied track failed the negotiated output profile
	BurnSubtitles         bool
	// BurnTextSubtitles lets BurnSubtitles burn a text track too. Set for
	// a client that draws no soft text track in this playback (Plex Web
	// asking to burn an ASS track). Additive.
	BurnTextSubtitles bool
	// Protocol is the conversion protocol the client asked for (hls, dash,
	// http). Empty keeps the HLS target. Additive.
	Protocol string
	// HTTPContainer selects a progressive mux when conversion is required.
	HTTPContainer string
}

// ---------------------------------------------------------------------------
// Playback orchestration (internal/playback)

// PlaySession binds a user, a title and a client to a resolved, open source.
// AudioFallbackTracks supplies automatic defaults for an opened original-audio
// release. The indices are absolute stream indices, with -1 for no match.
type AudioFallbackTracks struct{ Audio, Subtitle int }

// PlaybackSourceDisplay carries safe labels when the open source cannot travel
// with a session snapshot, such as across cluster nodes.
type PlaybackSourceDisplay struct {
	ReleaseID    string `json:"releaseId,omitempty"`
	ReleaseName  string `json:"releaseName,omitempty"`
	SourceOrigin string `json:"sourceOrigin,omitempty"`
	// SourceKind is nil when unobserved and points to "" for other transports.
	SourceKind *string `json:"sourceKind,omitempty"`
}

type PlaybackArchive struct {
	ChannelID, ProgrammeID string
	Start, End             time.Time
}

type PlaySession struct {
	// StartupMediaServed reports source media or a complete encoded media segment.
	StartupMediaServed bool `json:"-"`
	// VelaLive contains accepted player telemetry for the Plex projection.
	VelaLive   *VelaLivePlayback `json:"-"`
	LiveGenres string            `json:"-"` // Normalized guide genres when the channel was tuned.
	// InputFailure is the last source or encoder failure that interrupted this play.
	InputFailure string `json:"-"`
	// DeliveredOutput describes the most recent output that served media.
	DeliveredOutput *PlayDelivery `json:"-"`
	// Archive identifies a finite Live TV airing or an explicit archive range.
	Archive        *PlaybackArchive `json:"-"`
	AttemptOutcome AttemptOutcome   `json:"attemptOutcome,omitzero"`
	// ActivitySourceID tells the owner projection which play owns encoder demand.
	ActivitySourceID string `json:"-"`

	// VersionPick identifies an explicitly selected version for play history.
	VersionPick string `json:"-"`

	PlaybackSource *PlaybackSourceDisplay `json:"playbackSource,omitempty"`
	AudioFallback  *AudioFallbackTracks   `json:"-"`

	// OriginalRevision is the revision a replanned native file URL must name.
	OriginalRevision string `json:"-"`

	// DirectRestartAt is the replacement source's media time for a remux
	// restart when the player does not supply its own position.
	DirectRestartAt time.Duration `json:"-"`

	// RestartBitrateKbps bounds a new delivery decision after a direct-play stall.
	RestartBitrateKbps int `json:"-"`
	// ReplacementRestartHeight bounds a newly negotiated software encode.
	ReplacementRestartHeight int `json:"-"`
	// RestartAudioStream identifies the matching track in a replacement file.
	RestartAudioStream *int `json:"-"`

	Encoder *EncoderStatus `json:"encoder,omitempty"`
	// TranscodeNodeID identifies the cluster node performing transcoding for
	// this play (empty for direct play or standalone servers).
	TranscodeNodeID string `json:"transcodeNodeId,omitempty"`
	PlaybackGroup   string `json:"playbackGroup,omitempty"`
	// DeliveryEncoderIDs associate local Live TV encoders with their viewer.
	DeliveryEncoderIDs []string `json:"-"`
	// PreparedOnly marks a source reserved for planning but not opened by a
	// frontend. Cluster snapshots carry it for owner Activity.
	PreparedOnly bool `json:"preparedOnly,omitempty"`
	// IndependentRead separates file reads and disc navigation from ordinary
	// playback when a device prepares another source for the same title.
	IndependentRead bool `json:"independentRead,omitempty"`
	ID              string
	UserID          int64
	ClientID        string
	Key             RatingKey
	Resolution      *Resolution
	Source          MediaSource // swaps on failover; read through Playback.Source
	Info            MediaInfo
	StartedAt       time.Time

	// SourceGeneration identifies the exact local source snapshot.
	SourceGeneration int `json:"-"`

	// Status for the admin dashboard and /status/sessions, filled on the
	// snapshots Playback returns.
	TitleName        string       // "Movie (2024)" or "Show - S01E02 - Episode"
	LiveChannel      *LiveChannel `json:"liveChannel,omitempty"` // selected channel, including when programme metadata is available
	Username         string       // user display name
	Client           ClientCaps   // the client's product, device and limits
	DecisionReason   string       `json:"decisionReason,omitempty"`
	QualityFallback  string       `json:"qualityFallback,omitempty"`
	Decision         DecisionKind // directplay once bytes go straight to the client; "" until known
	DeliveryDecision *Decision    `json:"deliveryDecision,omitempty"` // negotiated output and track selection
	// DecisionVideoCopy and DecisionAudioCopy say whether the current
	// decision copies each stream (additive): a remux with
	// DecisionAudioCopy false is transcoding only the audio.
	DecisionVideoCopy    bool               `json:"decisionVideoCopy,omitempty"`
	DecisionAudioCopy    bool               `json:"decisionAudioCopy,omitempty"`
	ObservedAudioEffects AudioEffects       `json:"-"` // accumulated client reports for History
	AudioShaping         *AudioShapingState `json:"audioShaping,omitempty"`
	AudioEffects         AudioEffects       `json:"audioEffects,omitempty"`
	BytesServed          int64              // media bytes written to client responses
	// SourceRedirected reports that the player was sent to the source's own URL
	// and that hand-off has not failed before playback. Its media never passes
	// through this server, so BytesServed stays zero while it plays.
	SourceRedirected bool `json:"sourceRedirected,omitempty"`
	// Pending redirects need a playing report that advances the playhead.
	SourceRedirectPending bool `json:"sourceRedirectPending,omitempty"`
	// An abandoned redirect supplies no evidence for a relay that replaced it.
	SourceRedirectAbandoned bool  `json:"sourceRedirectAbandoned,omitempty"`
	SpeedBps                int64 // recent delivery rate, bytes per second
	// BufferedBytes is contiguous media downloaded ahead of the reader; zero
	// when the source cannot report it. BufferedUntil is the absolute media
	// time that read-ahead reaches, zero when unknown.
	BufferedBytes int64
	BufferedUntil time.Duration
	LastActive    time.Time
	// Liveness is the session's evaluated state under the shared liveness rule
	// (playing, paused, away, starting, idle, stopped).
	Liveness SessionLivenessState `json:"liveness,omitempty"`
	// ViewerState is the last client timeline state: playing, paused, or stopped.
	ViewerState string `json:"viewerState,omitempty"`
	// PausedAt is when the client paused; zero unless ViewerState is paused.
	PausedAt time.Time `json:"pausedAt,omitzero"`
	// LastActionAt is when the viewer last acted through player controls or advanced playback.
	LastActionAt time.Time `json:"lastActionAt,omitzero"`
	// ViewOffset is the client's last reported playhead in milliseconds.
	// Nil means no timeline has arrived; source bytes do not imply progress.
	ViewOffset *int64 `json:"viewOffset,omitempty"`
	// PlaybackInfoRead is a file GET tied to a recent explicit PlaybackInfo
	// request on the same binding. It is evidence of an attempt, not progress.
	PlaybackInfoRead bool `json:"-"`
	// Watched is how long the viewer watched this session, from its own
	// timeline reports: the playhead's advance between reports while
	// playing. PlayedTo is the furthest position it reported while playing
	// (additive).
	Watched  time.Duration `json:"watched,omitempty"`
	PlayedTo time.Duration `json:"playedTo,omitempty"`
	// OutputWatched is confirmed playhead advance on the current delivery.
	OutputWatched time.Duration `json:"-"`
	// OutputConfirmedAt is when this delivery first reached StartupSuccessProgress.
	OutputConfirmedAt time.Time `json:"-"`
	Failovers         int       // mid-stream release swaps so far
	// StartupDeliveryInterrupted records source trouble during the attempt.
	StartupDeliveryInterrupted bool `json:"-"`
	// Origin names where the current release streams from: "Usenet" or the
	// debrid service, such as "Real-Debrid" (additive).
	Origin        string `json:"origin,omitempty"`
	SourceIndexer string `json:"sourceIndexer,omitempty"`
	// SourceServedBytes is the source data this session's reads obtained,
	// each article once, and SourceCachedBytes the part of it that came from
	// the cache rather than from Origin: stored earlier, or fetched for
	// another viewer of the same file (core.SessionSourceReporter; additive).
	SourceServedBytes int64 `json:"sourceServedBytes,omitempty"`
	SourceCachedBytes int64 `json:"sourceCachedBytes,omitempty"`
	// UsenetSlot is populated by the cluster registry for admission on peers.
	UsenetSlot *bool `json:"usenetSlot,omitempty"`
	// DownFailovers counts speed-driven swaps to a lower-bitrate release
	// (a subset of Failovers) (additive).
	DownFailovers int `json:"downFailovers,omitempty"`
	// RequiresRemux is set when a direct-play failover could not splice or
	// find an exact-size replacement: the next decision/start for this
	// session must be a zero-encode remux (additive).
	RequiresRemux bool `json:"requiresRemux,omitempty"`
	// Node is the cluster node serving a session reported by another node
	// (empty for this node's own sessions and on a standalone server).
	Node string `json:"node,omitempty"`
	// Experience is this play's viewer-experience accounting: start time
	// and mid-play buffering (additive). Nil for a source no play request
	// or client timeline has reached.
	Experience *PlayExperience `json:"experience,omitempty"`
	// SegmentStart is where the requested episode begins inside a combined
	// multi-episode file ("S01E01-E02" played for its second episode):
	// server-started streams add it to the client's episode-relative
	// position. Zero for a file holding only the requested episode, and
	// recomputed on every snapshot so a failover to another release
	// re-derives it (additive).
	SegmentStart time.Duration `json:"segmentStart,omitempty"`
}

// StartupSuccessProgress is the confirmed playhead advance needed for a startup success.
const StartupSuccessProgress = 3 * time.Second

// SoftwareEncodeReason describes why delivered video was encoded on the CPU.
type SoftwareEncodeReason string

const (
	SoftwareEncodeUnavailable SoftwareEncodeReason = "unavailable"
	SoftwareEncodeFormat      SoftwareEncodeReason = "format"
	SoftwareEncodeBusy        SoftwareEncodeReason = "busy"
	SoftwareEncodeFailed      SoftwareEncodeReason = "failed"
	SoftwareEncodeSpeed       SoftwareEncodeReason = "speed"
)

type PlayDelivery struct {
	SoftwareEncodeReason SoftwareEncodeReason
	Decision             DecisionKind
	AudioCopy            bool
	Processor            string
	Height               int
}

// ProbedChapterCount identifies source chapter facts, including a probed
// file with zero chapters. Estimates and live programmes have no file count.
func (p *PlaySession) ProbedChapterCount() *int {
	if p.LiveChannel != nil || p.Info.Estimated || p.Info.Video() == nil || (!p.Info.ChaptersProbed && len(p.Info.Chapters) == 0) {
		return nil
	}
	count := len(p.Info.Chapters)
	return &count
}

// LiveChannel identifies a live session's selected channel independently of its programme.
type LiveChannel struct {
	ID               string                `json:"id,omitempty"`
	Name             string                `json:"name,omitempty"`
	Number           string                `json:"number,omitempty"`
	Provider         *LiveProvider         `json:"provider,omitempty"`
	PreviousProvider *LiveProviderIdentity `json:"previousProvider,omitempty"`
}

// LiveProviderIdentity contains only display-safe metadata from the serving input.
type LiveProviderIdentity struct {
	SourceName  string `json:"sourceName"`
	LoginID     string `json:"loginId,omitempty"`
	LoginLabel  string `json:"loginLabel,omitempty"`
	LoginNumber int    `json:"loginNumber,omitempty"`
}

type LiveProvider struct {
	LiveProviderIdentity
	LoginSlot  int  `json:"loginSlot,omitempty"`
	LoginLimit int  `json:"loginLimit,omitempty"`
	LocalInUse *int `json:"localInUse,omitempty"`
}

// RedirectConfirmed reports that a redirect was followed by advancing playback.
func (s PlaySession) RedirectConfirmed() bool {
	return s.SourceRedirected && !s.SourceRedirectPending
}

// MediaDelivered reports whether this session delivered media to the player.
func (s PlaySession) MediaDelivered() bool {
	return MediaDelivered(s.BytesServed, s.RedirectConfirmed())
}

// StartupMediaDelivered reports delivery that can rule out a startup failure.
func (s PlaySession) StartupMediaDelivered() bool {
	return s.StartupMediaServed || s.RedirectConfirmed()
}

// ConfirmMediaRedirect uses the bound source to confirm an advancing report.
// A stale snapshot cannot confirm a redirect that has already fallen back.
func ConfirmMediaRedirect(playback Playback, id string, position time.Duration, state string) bool {
	confirmer, ok := playback.(interface {
		ConfirmMediaRedirect(string, time.Duration, string) bool
	})
	return ok && confirmer.ConfirmMediaRedirect(id, position, state)
}

// MediaDelivered reports evidence of delivery through Ether or at the source.
func MediaDelivered(bytes int64, redirectConfirmed bool) bool {
	return bytes > 0 || redirectConfirmed
}

// SourceReleaseID identifies the selected release when one is available.
func (s *PlaySession) SourceReleaseID() string {
	if s == nil {
		return ""
	}
	if s.Resolution != nil {
		return s.Resolution.Release.ID
	}
	if s.PlaybackSource != nil {
		return s.PlaybackSource.ReleaseID
	}
	return ""
}

// SourcePosition translates a client's episode-relative position into the
// source file's timeline, past any earlier episodes a combined file holds
// before the requested one (SegmentStart). Server-started streams start at
// the translated position; client-reported positions stay episode-relative.
func (s *PlaySession) SourcePosition(client time.Duration) time.Duration {
	if s == nil {
		return client
	}
	return client + s.SegmentStart
}

type playbackProbeKey struct{}

type plexDecisionKey struct{}

// WithPlexDecision marks source negotiation before a Plex client asks for delivery.
func WithPlexDecision(ctx context.Context, head bool) context.Context {
	return context.WithValue(ctx, plexDecisionKey{}, head)
}

func PlexDecision(ctx context.Context) bool {
	_, ok := ctx.Value(plexDecisionKey{}).(bool)
	return ok
}

func PlexDecisionHEAD(ctx context.Context) bool {
	return ctx.Value(plexDecisionKey{}) == true
}

type plexDecisionHistoryKey struct{}

// WithPlexDecisionHistory gives a prepared source ownership of its resolver
// history. The source can publish it when a player actually starts delivery.
func WithPlexDecisionHistory(ctx context.Context, retain func(func())) context.Context {
	return context.WithValue(ctx, plexDecisionHistoryKey{}, retain)
}

// RetainPlexDecisionHistory reports whether persistence belongs to the
// prepared source. Decision-only lookups without a source have no play history.
func RetainPlexDecisionHistory(ctx context.Context, publish func()) bool {
	if !PlexDecision(ctx) {
		return false
	}
	if retain, ok := ctx.Value(plexDecisionHistoryKey{}).(func(func())); ok {
		retain(publish)
	}
	return true
}

// WithPlaybackProbe identifies a metadata-only request for attempt accounting.
func WithPlaybackProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, playbackProbeKey{}, true)
}

func IsPlaybackProbe(ctx context.Context) bool {
	return ctx.Value(playbackProbeKey{}) == true
}

type awaitedProbeKey struct{}

// WithAwaitedProbe marks a probe open whose result a viewer who pressed Play
// is waiting for. NZBProbeOpener then never reads behind background work.
func WithAwaitedProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, awaitedProbeKey{}, true)
}

func IsAwaitedProbe(ctx context.Context) bool {
	return ctx.Value(awaitedProbeKey{}) == true
}

type playbackDeliveryKey struct{}

// WithPlaybackDelivery identifies a media fetch that can start playback.
func WithPlaybackDelivery(ctx context.Context) context.Context {
	return context.WithValue(ctx, playbackDeliveryKey{}, true)
}

// IsPlaybackDelivery reports whether the request fetches media for playback.
func IsPlaybackDelivery(ctx context.Context) bool {
	return ctx.Value(playbackDeliveryKey{}) == true
}

// AppStoppedWaiting describes a Play that ended before the app got a picture.
const AppStoppedWaiting = "The app stopped waiting"

// ErrPlaybackAlreadyStopped records a stream request received after playback stopped.
var ErrPlaybackAlreadyStopped = errors.New("Playback had already stopped when the app asked for the stream")

const PlaybackAlreadyStoppedCode = "playback_already_stopped"

// PlayExperience measures what the viewer saw (additive).
type PlayExperience struct {
	// AttemptMS records the elapsed request time for a failed pre-session attempt.
	AttemptMS *int64 `json:"attemptMs,omitempty"`
	// Requested is set once a play request (decision, start, part or
	// stream open) or a client timeline reached the source.
	Requested bool `json:"requested"`
	// PausedOpen records a client opening at a paused position before its
	// first picture. A later playing or buffering report resumes the attempt.
	PausedOpen bool `json:"pausedOpen,omitempty"`
	// Pictured is set once the client showed a picture; StartTime is the
	// time from the play request to it, negative when unknown.
	Pictured  bool          `json:"pictured"`
	StartTime time.Duration `json:"startTime"`
	// RequestedAt and PicturedAt are the instants behind StartTime (zero
	// when unknown), so a history row spanning several sessions can
	// measure from its first request to its first picture.
	RequestedAt time.Time `json:"requestedAt,omitzero"`
	PicturedAt  time.Time `json:"picturedAt,omitzero"`
	// NewPlayAt is set when the viewer pressed Play again on this session
	// after an attempt that never showed a picture. RequestedAt then dates
	// from this Play; earlier requests belong to the abandoned attempt.
	NewPlayAt time.Time `json:"newPlayAt,omitzero"`
	// StartPaused is the reported pause time preceding the first picture.
	StartPaused time.Duration `json:"startPaused,omitempty"`
	// StartFailure is the reported reason an attempt failed before its first picture.
	StartFailure string `json:"startFailure,omitempty"`
	// StartupStalled records playing reports that stayed at the starting position.
	StartupStalled bool `json:"startupStalled,omitempty"`
	// BufferEvents counts mid-play stalls after the first picture; Buffering
	// is their total length (startup excluded).
	BufferEvents int           `json:"bufferEvents"`
	Buffering    time.Duration `json:"buffering"`
}

// EncoderStatus describes the currently running output process, not the
// original playback negotiation. Times are media timestamps or wall-clock
// instants as indicated by their field names.
type EncoderStatus struct {
	RecoveryReason string         `json:"recoveryReason,omitempty"`
	PlayerPosition *time.Duration `json:"playerPosition,omitempty"`
	Runway         *time.Duration `json:"runway,omitempty"`
	Decision       Decision       `json:"decision"`
	// OutputBitrateKbps includes the active encoder's video target and audio.
	OutputBitrateKbps int `json:"-"`
	OutputHeight      int `json:"-"`
	// Rung is the ABR rung the active run encodes ("" or "base" for the
	// session's primary decision).
	Rung               string        `json:"rung,omitempty"`
	Processor          string        `json:"processor"`
	Filters            string        `json:"filters"`
	Phase              string        `json:"phase"`
	Reason             string        `json:"reason,omitempty"`
	StartedAt          time.Time     `json:"startedAt"`
	UpdatedAt          time.Time     `json:"updatedAt"`
	Speed              float64       `json:"speed"`
	OutputTime         time.Duration `json:"outputTime"`
	ReadyUntil         time.Duration `json:"readyUntil"`
	MinOffsetAvailable time.Duration `json:"minOffsetAvailable,omitempty"`
	HWDecoder          string        `json:"hwDecoder,omitempty"`
	HWEncoder          string        `json:"hwEncoder,omitempty"`

	SoftwareEncodeReason SoftwareEncodeReason `json:"-"`
}

// PlaybackAttemptRecorder records a refusal before the caller opens a session.
type PlaybackAttemptRecorder interface {
	NotePlaybackAttempt(*User, *Title, ClientCaps, time.Time, error)
}

// ClientOpeningBudgetPlayback reports the measured delivery budget, in kbps,
// for a session's viewer, device and address, or 0 when nothing is measured.
type ClientOpeningBudgetPlayback interface {
	ClientOpeningBudgetKbps(*PlaySession) int
}

type Playback interface {
	// Estimate is the virtual media info shown before a title is resolved.
	Estimate(ctx context.Context, t *Title, caps ClientCaps) MediaInfo
	// Prepare resolves and opens a source for the user and client, enforcing
	// stream limits. Reuses an existing session for the same user/client/key.
	Prepare(ctx context.Context, user *User, key RatingKey, caps ClientCaps) (*PlaySession, error)
	Session(id string) (*PlaySession, bool)
	// SessionFor finds the live session of a client for a title.
	SessionFor(userID int64, clientID string, key RatingKey) (*PlaySession, bool)
	// ServeRange serves the session's current source with HTTP range
	// support, failing over to the next release when articles are missing.
	ServeRange(w http.ResponseWriter, r *http.Request, sessionID string)
	// InputURL is a loopback URL ffmpeg can read the session's source from.
	InputURL(sessionID string) string
	// Failover swaps the session to the next candidate release, keeping the
	// timestamp. Returns the new media info.
	Failover(ctx context.Context, sessionID string, at time.Duration) (*PlaySession, error)
	Stop(sessionID string)
	Sessions() []*PlaySession
}

// DirectDeliverer is implemented by a Playback that can name the provider URL
// a direct play of one of its sessions may be redirected to (additive). A
// runtime without it — a remote cluster playback, a fixture — always relays.
type DirectDeliverer interface {
	// DirectDelivery reports the provider URL this session's file can be
	// fetched from directly, and records the read as a direct play of a live
	// session, the way a relayed range read would.
	DirectDelivery(sessionID string) (link DirectSourceLink, ok bool)
}

// MediaRedirector decides whether an authorized original-file GET can leave Ether.
type MediaRedirector interface {
	MediaRedirect(ctx context.Context, sessionID string, remote bool, preview bool, byteRange string) (DirectSourceLink, bool)
	RedirectFailed(sessionID string) bool
}

// NoteMediaRelay records an endpoint or client constraint without making a
// redirect attempt. Remote runtimes may omit this optional diagnostic.
func NoteMediaRelay(playback Playback, sessionID, reason string) {
	if recorder, ok := playback.(interface{ NoteMediaRelay(string, string) }); ok {
		recorder.NoteMediaRelay(sessionID, reason)
	}
}

// SurfaceScopedPlayback separates client identifiers by their authenticated
// protocol surface, even when different clients supply identical IDs.
type SurfaceScopedPlayback interface {
	PrepareSurface(ctx context.Context, user *User, key RatingKey, caps ClientCaps, releaseID string, exact bool) (*PlaySession, error)
	SessionForSurface(surface string, userID int64, clientID string, key RatingKey, releaseID string, exact bool) (*PlaySession, bool)
	MarkSurfaceOpened(id string) bool
	MarkSurfacePrepared(id string) bool
}

// PlaybackRevisionPin keeps an opened generation from silently failing over
// while a client consumes metadata bound to its source revision.
type PlaybackRevisionPin interface {
	PinSourceRevision(ctx context.Context, id, revision string) error
	UnpinSourceRevision(id string)
}

// SourceBinding says why an exact session is held on its release, which
// decides whether that release may still be replaced when it fails.
type SourceBinding uint8

const (
	// SourceBindingUnspecified keeps the exact selection locked.
	SourceBindingUnspecified SourceBinding = iota
	// SourceBindingExplicit is a version the viewer picked. Active encoder
	// playback can recover an unreadable source with an equivalent release.
	// Otherwise permanent read failures end it with ErrVersionUnreadable.
	SourceBindingExplicit
	// SourceBindingRemembered resumes the release this viewer last played.
	// It is replaced only when it is proven unreadable.
	SourceBindingRemembered
	// SourceBindingAuto is the release a client was handed as its Auto or
	// default entry. It fails over like any automatic session.
	SourceBindingAuto
)

// ErrVersionUnreadable ends playback of a picked version whose release is
// provably unreadable (corrupt or missing data on every provider).
var ErrVersionUnreadable = fmt.Errorf("this version can't be played: the file is incomplete on your provider: %w", ErrReleaseRejected)

// ErrOriginalLost means all eligible debrid accounts confirmed that the
// same file cannot be recovered. Expired links and transient failures do not
// establish loss.
var ErrOriginalLost = fmt.Errorf("provider no longer has the original: %w", ErrSourceUnavailable)

// OriginalRecovery replaces the current original after confirmed loss. Admit
// scores a probed candidate between zero (incompatible) and one (best fit).
// Direct range requests must name the new revision after replacement.
type OriginalRecovery interface {
	ReplaceLostOriginal(ctx context.Context, id, revision string, position time.Duration, explicit bool, admit func(*PlaySession) float64) (*PlaySession, time.Duration, error)
}

type originalRangeKey struct{}

type OriginalRange struct {
	Revision string
	Lost     func()
}

func WithOriginalRange(ctx context.Context, request OriginalRange) context.Context {
	return context.WithValue(ctx, originalRangeKey{}, request)
}

func OriginalRangeFrom(ctx context.Context) OriginalRange {
	request, _ := ctx.Value(originalRangeKey{}).(OriginalRange)
	return request
}

// SourceBinder records why an exact playback session holds its release.
type SourceBinder interface {
	BindSource(id string, binding SourceBinding)
}

// PlaybackSourceObservation contains scalar facts from one opened source
// generation. Empty Revision means its identity cannot be established safely;
// nil HDR and empty codec/zero height remain unknown.
type PlaybackSourceObservation struct {
	Revision, ReleaseID string
	VideoCodec          string
	Height              int
	HDR                 *bool
}

// PlaybackSourceHistory contains persisted source facts without raw release
// identifiers. A digest can only be matched against authorized candidates.
type PlaybackSourceHistory struct {
	Revision, ReleaseDigest, VideoCodec string
	Height                              int
	HDR                                 *bool
}

// PlaybackSourceSnapshot copies immutable facts validated at source open/probe
// for the current generation. It performs no filesystem I/O and is not fresh
// authorization or a claim that a local path has remained unchanged.
type PlaybackSourceSnapshot interface {
	CurrentSource(context.Context, string) (PlaybackSourceObservation, error)
}

// PlaybackSelectionFence validates an observed selection against the exact
// current source. fn must be short and must not read media or call a provider.
// The source fence is acquired before any manual-intent database writer in fn.
type PlaybackSelectionFence interface {
	WithSourceSelection(context.Context, string, string, func(MediaInfo) error) error
}

type sourceDecisionKey struct{}

// SourceDecision evaluates a candidate before its source identity is published.
// The estimate may lack full track evidence, so the chooser checks again on open.
type SourceDecision struct {
	Options DecideOptions
	Decide  func(MediaInfo, *Resolution) Decision
	// CheckVideoCopy admits probed candidates against the actual delivery
	// request when video encoding is unavailable.
	CheckVideoCopy func(context.Context, *PlaySession) error
	// Compatibility uses the same delivery negotiation at the resolver's
	// chosen source limits, independent of output presets.
	Compatibility func(MediaInfo, *Resolution, ClientCaps) Decision
	// VideoCompatible checks declared decoder restrictions that apply to
	// both native and remuxed video, using media metadata alone.
	VideoCompatible func(MediaInfo, ClientCaps) bool
	// DirectPlayCheck evaluates a frontend's original-file path. An unchecked
	// result leaves normal delivery negotiation in charge. A checked result
	// either admits the file as-is or gives the reason the app cannot play it.
	DirectPlayCheck func(MediaInfo, Release, ClientCaps) (reason string, checked bool)
}

// WithSourceDecision carries the playback request's output permissions
// into source selection, before the source revision is published.
func WithSourceDecision(ctx context.Context, selection SourceDecision) context.Context {
	return context.WithValue(ctx, sourceDecisionKey{}, selection)
}

func PlaybackSourceDecision(ctx context.Context) (SourceDecision, bool) {
	selection, ok := ctx.Value(sourceDecisionKey{}).(SourceDecision)
	return selection, ok
}

type clientConversionDisabledKey struct{}

// WithClientConversionDisabled records the request's conversion restriction
// independently of server and viewer policy, including during preparation.
func WithClientConversionDisabled(ctx context.Context) context.Context {
	return context.WithValue(ctx, clientConversionDisabledKey{}, true)
}

func ClientConversionDisabled(ctx context.Context) bool {
	return ctx.Value(clientConversionDisabledKey{}) == true
}
