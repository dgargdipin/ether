package frontend

import (
	"context"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// LiveTVProvider is the EPG provider identifier reported on Plex Live TV routes.
const LiveTVProvider = "tv.plex.providers.epg.xmltv:1"

const (
	MaxLiveGuideWindowChannels   = 128
	MaxLiveGuideWindowMinutes    = 180
	MaxLiveGuideWindowProgrammes = 20000
)

// LiveGroup is an ordered owner group descriptor ("Your groups"). Its ID survives renames.
type LiveGroup struct {
	ID   string
	Name string
}

// LiveTVGroups optionally exposes owner groups without changing channel identity.
type LiveTVGroups interface {
	Groups(context.Context, *core.User) ([]LiveGroup, error)
	GroupChannels(context.Context, *core.User, string) ([]LiveTVChannel, error)
}

// LiveChannelSelection reads a set of channel cards and the durable revisions
// that invalidate those cards during a long-lived screen stream.
type LiveChannelSelection interface {
	// A nil selection reads the lineup so the caller can project a named group.
	ReadChannelSelection(context.Context, *Viewer, []string) ([]LiveChannel, error)
	ChannelSelectionRevision(context.Context) (LiveChannelRevision, error)
}

type LiveChannelRevision struct {
	Policy, Lineup int64
	Hidden         bool
}

// LiveChannel contains public metadata, never provider URLs or credentials.
type LiveChannel struct {
	ArchiveDays                          int `json:"archiveDays,omitempty"`
	Groups                               []LiveGroup
	ID, Number, Name, Kind, Logo, Rating string
	Group                                string
	Favorite                             bool
	Images                               []Image
}
type LiveProgramme struct {
	ArchiveDays                     int
	Genres                          []string
	MediaType                       string
	ID, ChannelID                   string
	Start, End                      time.Time
	Item                            core.RatingKey
	Title, Summary, Rating, Artwork string
	ShowTitle, EpisodeTitle         string
	Season, Episode                 int
	Images                          []Image
}

const MaxLiveGuideExportChannels = 32

type LiveGuideQuery struct {
	// PerChannelLimit applies Limit separately to each of at most
	// MaxLiveGuideExportChannels selected channels.
	PerChannelLimit bool
	Channels        []string
	From, Until     time.Time
	Limit           int
	Device          core.Device
}

// LiveGuidePageQuery selects a page of one immutable guide window. Snapshot
// binds later pages to the same authorized source order; empty starts a visit.
type LiveGuidePageQuery struct {
	LiveGuideQuery
	Offset   int
	Snapshot string
}

type LiveGuidePage struct {
	Items    []LiveProgramme
	Snapshot string
	More     bool
}

// LiveGuidePager keeps metadata enrichment bounded to the requested page.
type LiveGuidePager interface {
	GuidePage(context.Context, *Viewer, LiveGuidePageQuery) (LiveGuidePage, error)
}

type LiveGuideWindowState string

const (
	LiveGuideWindowReady       LiveGuideWindowState = "ready"
	LiveGuideWindowUnavailable LiveGuideWindowState = "unavailable"
)

// LiveGuideWindowQuery requests complete programme overlap coverage for a
// bounded set of channels and time range without pagination.
type LiveGuideWindowQuery struct {
	Channels    []string
	From, Until time.Time
	Device      core.Device
}

type LiveGuideWindowChannel struct {
	ArchiveDays int
	ChannelID   string
	State       LiveGuideWindowState
	Programmes  []LiveProgramme
}

type LiveGuideWindow struct {
	From, Until time.Time
	Revision    string
	ValidUntil  time.Time
	Channels    []LiveGuideWindowChannel
}

type LiveGuideWindowTooDenseError struct {
	MaxChannels      int
	MaxWindowMinutes int
}

func (*LiveGuideWindowTooDenseError) Error() string {
	return "live guide window exceeds maximum programme density"
}

// LiveGuideWindowReader exposes an optional unpaginated bulk live-guide window.
type LiveGuideWindowReader interface {
	LiveGuideWindowAvailable() bool
	GuideWindowBatch(context.Context, *Viewer, LiveGuideWindowQuery) (LiveGuideWindow, error)
}

// LiveTVItem is the frontend boundary representation of a scheduled programme's item metadata.
type LiveTVItem struct {
	Key          RatingKey
	ShowKey      RatingKey
	Title        string
	EpisodeTitle string
	ShowTitle    string
	Summary      string
	Rating       string
	Thumb        string
	Art          string
	Genres       []string
	GUID         string
	ShowGUID     string
	MediaType    string
	Premiere     bool
	Live         bool
	Season       int
	Episode      int
	ReleasedMS   int64
}

// LiveTVChannel is the frontend boundary representation of a Live TV channel.
type LiveTVChannel struct {
	Health        string
	ID            string
	Number        string
	Name          string
	Kind          string
	Enabled       bool
	Logo          string
	LogoMatched   bool
	Rating        string
	SourceID      string
	GuideID       string
	GuideSourceID string
	Group         string
	Personal      bool
}

// LiveTVProgramme is the frontend boundary representation of a guide airing.
type LiveTVProgramme struct {
	ID        string
	ChannelID string
	Start     time.Time
	End       time.Time
	Lens      string
	Item      LiveTVItem
}

// LiveTVSessionInfo is the frontend boundary representation of an active Live TV tune session.
type LiveTVSessionInfo struct {
	ActiveSourceID   string                     `json:"activeSourceId,omitempty"`
	Provider         *core.LiveProvider         `json:"provider,omitempty"`
	PreviousProvider *core.LiveProviderIdentity `json:"previousProvider,omitempty"`
	ID               string
	SubscriptionID   int64
	ActivityID       string
	MediaInfo        *MediaInfo
	Channel          LiveTVChannel
	Programme        *LiveTVProgramme
	StartedAt        time.Time
}

// LiveTVTuneDiagnosis is a structured classification of a Live TV tune or playback error.
type LiveTVTuneDiagnosis struct {
	BlockedHost    string
	Code           string
	Stage          string
	UpstreamStatus int
	RetryAfter     time.Duration
	Message        string
	LogAttrs       []any
}

// LiveTV applies the same per-viewer access and safety policy across all frontends.
// Viewer must be from the authenticated session. GUID resolution never returns
// channels or programmes that the viewer is not permitted to see.
type LiveTV interface {
	// Enabled reports whether any channels exist, independent of viewer access.
	Enabled() bool
	Channels(context.Context, *core.Viewer) ([]LiveChannel, error)
	Guide(context.Context, *core.Viewer, LiveGuideQuery) ([]LiveProgramme, error)
	ResolveChannelGUID(context.Context, *core.Viewer, string) (LiveChannel, error)
	ResolveProgrammeGUID(context.Context, *core.Viewer, string, LiveGuideQuery) (LiveProgramme, error)

	VisibleTo(ctx context.Context, u *User) bool
	ServeXMLTV(w http.ResponseWriter, r *http.Request, u *User)
	Stop(ctx context.Context, id string, u *User) error
	ServeDASHPart(w http.ResponseWriter, r *http.Request, id string, u *User, rep, n int, init bool)
	ServePlaylist(w http.ResponseWriter, r *http.Request, id string, u *User)
	ServeRelaySegment(w http.ResponseWriter, r *http.Request, id string, n int, u *User)
	ServeResource(w http.ResponseWriter, r *http.Request, id, resource string, u *User)
	AllowedChannels(ctx context.Context, u *User) ([]LiveTVChannel, error)
	AllowedChannel(ctx context.Context, u *User, id string) (LiveTVChannel, error)
	Channel(ctx context.Context, id string) (LiveTVChannel, error)
	ChannelForViewer(ctx context.Context, u *User, id string) (LiveTVChannel, error)
	AllChannels(ctx context.Context) ([]LiveTVChannel, error)
	ChannelPermitted(ctx context.Context, u *User, id string) (bool, error)
	PermittedChannels(ctx context.Context, u *User, ids []string) (map[string]LiveTVChannel, error)
	LineupChangedFor(u *User) time.Time
	GuideForChannels(ctx context.Context, u *User, from, until time.Time, channelIDs []string) ([]LiveTVProgramme, error)
	GuideWindow(ctx context.Context, u *User, from, until time.Time) ([]LiveTVProgramme, error)
	GuideChannelLogo(ctx context.Context, c LiveTVChannel) string
	GuideChannelLogos(ctx context.Context, channels []LiveTVChannel) map[string]string
	TuneWithSession(ctx context.Context, u *User, id string, caps ClientCaps, sessionID string) (LiveTVSessionInfo, error)
	Sessions(ctx context.Context, u *User) []LiveTVSessionInfo
	Session(ctx context.Context, id string, u *User) (LiveTVSessionInfo, error)
	ServeDASH(w http.ResponseWriter, r *http.Request, id string, u *User) error
	ServeHTTP(w http.ResponseWriter, r *http.Request, id string, u *User) error
	ViewingSessions() []*PlaySession
	NoteClientActivity()
	AuthenticateMediaGrant(r *http.Request, active func(context.Context, int64) *User) (*User, bool)
	LogoKey() []byte
}

// LiveTVLogoContext optionally binds a channel or guide logo fetch to the
// exact configured source origin that supplied that URL.
type LiveTVLogoContext interface {
	ChannelLogoContext(context.Context, LiveTVChannel, string, bool) context.Context
}

var (
	diagnoseLiveTVFunc   func(stage string, err error) LiveTVTuneDiagnosis
	virtualDASHErrorFunc func(err error) (string, error, bool)
	showcaseLogoFunc     func(c LiveTVChannel) (string, []byte, bool)
)

// RegisterLiveTVHelpers wires host Live TV diagnostic and logo helpers for frontends.
func RegisterLiveTVHelpers(
	diagnose func(stage string, err error) LiveTVTuneDiagnosis,
	virtualDASH func(err error) (string, error, bool),
	showcaseLogo func(c LiveTVChannel) (string, []byte, bool),
) {
	diagnoseLiveTVFunc = diagnose
	virtualDASHErrorFunc = virtualDASH
	showcaseLogoFunc = showcaseLogo
}

// DiagnoseLiveTV classifies a Live TV tune or guide error.
func DiagnoseLiveTV(stage string, err error, languages ...string) LiveTVTuneDiagnosis {
	if diagnoseLiveTVFunc != nil {
		detail := diagnoseLiveTVFunc(stage, err)
		if detail.Code == "plugin_network_denied" {
			detail.Message = LiveTVNetworkDeniedMessage(detail.BlockedHost, languages...)
		}
		return detail
	}
	if err != nil {
		return LiveTVTuneDiagnosis{Code: "livetv_unavailable", Stage: stage, Message: err.Error()}
	}
	return LiveTVTuneDiagnosis{Stage: stage}
}

// VirtualDASHError unpacks a virtual channel DASH error.
func VirtualDASHError(err error) (message string, cause error, ok bool) {
	if virtualDASHErrorFunc != nil {
		return virtualDASHErrorFunc(err)
	}
	return "", nil, false
}

// ShowcaseLogo returns the repository path and PNG bytes for a showcase channel.
func ShowcaseLogo(c LiveTVChannel) (repoPath string, png []byte, ok bool) {
	if showcaseLogoFunc != nil {
		return showcaseLogoFunc(c)
	}
	return "", nil, false
}

// LiveTVSearch is an optional indexed, policy-filtered search across visible groups.
// Results are bounded, use the ordinary Live TV IDs, and are not a total count.
type LiveTVSearch interface {
	SearchLiveTV(context.Context, *core.Viewer, string, int) (LiveSearchResults, error)
}
type LiveSearchResults struct {
	Partial           bool // Preparation is in progress; counts are never authoritative.
	Channels          []LiveTVChannel
	Programmes        []LiveTVProgramme
	ProgrammeChannels []LiveTVChannel
}

// LiveTVDiscoveryPolicy rechecks a bounded cached shelf against current viewer,
// channel, group visibility and programme safety policy.
type LiveTVDiscoveryPolicy interface {
	FilterDiscovery(context.Context, *User, []LiveTVProgramme) ([]LiveTVProgramme, []LiveTVChannel, error)
}
