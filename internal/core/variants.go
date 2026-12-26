package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// VersionAvailability classifies how quickly a version can start playback
// without spending any indexer or provider searches.
type VersionAvailability string

const (
	VersionInstant     VersionAvailability = "instant"
	VersionCached      VersionAvailability = "cached"
	VersionFetch       VersionAvailability = "fetch"
	VersionUnavailable VersionAvailability = "unavailable"
)

// VersionProfile is the quality/source signature stored for a viewer's
// show-level episode version preference (e.g. "4K DV" or "1080p Remux").
type VersionProfile struct {
	Height       int    `json:"height,omitempty"`
	DynamicRange string `json:"dynamicRange,omitempty"` // "dv", "hdr10", "hdr10+", "hlg", "sdr"
	SourceClass  string `json:"sourceClass,omitempty"`  // "remux", "disc", "web", "other"
}

// ViewerChoiceSummary describes a viewer's remembered version choice for a
// title or its show, projected for frontends.
type ViewerChoiceSummary struct {
	Scope     string         `json:"scope"` // "title" or "show"
	Active    bool           `json:"active"`
	Label     string         `json:"label"`
	Profile   VersionProfile `json:"profile,omitempty"`
	Selector  string         `json:"selector,omitempty"`
	ReleaseID string         `json:"releaseId,omitempty"`
}

// ReleaseVariant is one playable version of a title, offered in the Plex
// "Play Version" picker: a distinct candidate release, by quality tier or
// edition (cut).
type ReleaseVariant struct {
	DiscFormat          string              `json:"-"`
	AutoSelectionReason AutoSelectionReason `json:"autoSelectionReason,omitempty"`
	// ID is the stable menu identity; configured slots keep it while the
	// concrete Release changes. Frontends encode it in Media/Part ids.
	ID string `json:"id"`
	// Label is the viewer-facing name, e.g. "4K Dolby Vision Remux" or
	// "1080p WEB-DL (High Compatibility)".
	Label string `json:"label"`
	// FixedLabel keeps a configured menu name when release facts are refreshed.
	FixedLabel bool `json:"fixedLabel,omitempty"`
	// Edition is the cut, e.g. "Director's Cut", "Extended", "IMAX"; empty
	// for the theatrical/unspecified cut.
	Edition string `json:"edition,omitempty"`
	// MenuEdition labels a concrete choice in a menu with multiple cuts.
	MenuEdition string `json:"-"`
	// EditionSlot marks the highest-ranked copy reserved for an edition.
	EditionSlot bool `json:"-"`
	// Auto marks the resolver's own pick for this client ("Best for Device").
	Auto bool `json:"auto,omitempty"`
	// AboveProfileLimit marks a higher version offered for manual selection.
	AboveProfileLimit bool `json:"aboveProfileLimit,omitempty"`
	// Remembered marks a variant backed by the viewer's remembered choice.
	Remembered bool `json:"remembered,omitempty"`
	// Pinned marks a variant backed by the owner's pin for this title.
	Pinned bool `json:"pinned,omitempty"`
	// AlwaysListed marks an exact release the owner or the viewer chose for
	// this title: the owner's pin, the viewer's remembered pick or the
	// release being resumed. A bounded version list always lists it.
	AlwaysListed bool `json:"-"`
	// MenuRank, on an exact-release choice, is the release's place (1-based)
	// in a positional (Plex) menu's stable order over the title's release
	// set: facts of the release's descriptor and the viewer's profile only,
	// never its readiness or history. Zero means the release is not part of
	// that set (a remembered or resumed release the search no longer lists).
	MenuRank int `json:"-"`
	// MenuKnown, on an exact-release choice, reports that the title's
	// release set was fully known (its search had completed) when the
	// choices were ranked. A positional menu lists the choices that depend
	// on that set only then, so a cold read never puts a row where a warm
	// read lists another.
	MenuKnown bool `json:"-"`
	// MenuRanked marks a choice from a source that ranks its choices for a
	// positional menu (the resolver): only choices with a MenuRank, and the
	// always-listed ones once the set is known, are listed. A source that
	// does not rank (a plugin's versions) is listed in its own order.
	MenuRanked bool `json:"-"`
	// PartRelease, on a positional (Plex) menu's configured row, is the
	// release the row's Media and Part ids are keyed by when a readier copy
	// of the same file has since taken the row's place. The ids keep naming
	// the file they were first issued for.
	PartRelease string `json:"-"`
	// Availability reports local/cached/fetch/unavailable readiness without
	// searching indexers or opening remote sources.
	Availability VersionAvailability `json:"availability,omitempty"`
	// AvailabilityNote is an optional human-readable note for Availability.
	AvailabilityNote string  `json:"availabilityNote,omitempty"`
	Release          Release `json:"release"`
	// Info is the expected media info, estimated from the release name until
	// the release has been probed.
	Info MediaInfo `json:"info"`
	// DisplayFacts are filename-derived display hints for an unprobed
	// variant, set from the representative release's parsed name tokens.
	// They distinguish picker rows; they are never compatibility evidence.
	DisplayFacts *VersionDisplayFacts `json:"-"`
	// SourceEstimate preserves the original offer for playback admission.
	SourceEstimate *MediaInfo `json:"-"`
	// CachedDisplayBitrateKbps carries the source-backed rate for a lightweight
	// Plex slot that retains its placeholder release identity.
	CachedDisplayBitrateKbps int `json:"-"`
	// PreferredAudioStream is the viewer's selected stream index for these facts.
	PreferredAudioStream *int `json:"-"`
	// PreferredSubtitleStream is the viewer's selected stream index, or -1 for Off.
	PreferredSubtitleStream *int `json:"-"`
}

// PlaybackFacts returns the original offer facts when an external probe
// was added for display.
func (v ReleaseVariant) PlaybackFacts() MediaInfo {
	if v.Info.ExternalProbe {
		if v.SourceEstimate != nil {
			return *v.SourceEstimate
		}
		return MediaInfo{Estimated: true}
	}
	return v.Info
}

// VersionDisplayFacts are the parsed-from-name facts a picker may show for
// an unprobed variant. Size is set only when a single file is known.
// Source/Channels/Atmos/Group/DynamicRange are display-only filename
// evidence: DynamicRange is an explicit token (SDR, HDR10, HDR10+, HLG, DV,
// or empty when the name says none) — blank never means SDR, and none of
// these fields may feed admission or ranking.
type VersionDisplayFacts struct {
	Height       int
	VideoCodec   string
	AudioCodec   string
	HDR10        bool
	DolbyVision  bool
	Container    string
	Size         int64
	Source       string
	Channels     string
	Atmos        bool
	Group        string
	DynamicRange string
	IsPack       bool
	PackSize     int64
}

// DisplayBitrateKbps uses the known rate first, then estimates it from the
// bytes and runtime of a single version. Zero means the rate is unknown.
func (v ReleaseVariant) DisplayBitrateKbps(runtime time.Duration) int {
	if v.Info.BitrateKbps > 0 && !v.Info.SyntheticBitrate {
		return v.Info.BitrateKbps
	}
	duration := v.Info.Duration
	if duration <= 0 || v.Info.DurationEstimated {
		duration = runtime
	}
	if duration <= 0 {
		return 0
	}
	size := v.Info.FileSize
	if size <= 0 && !v.Info.Estimated {
		size = v.Info.Size
	}
	if size <= 0 && !v.Release.Info.FullSeason && len(v.Release.Info.Episodes) <= 1 &&
		len(v.Release.Info.AbsoluteEpisodes) <= 1 && v.Release.KnownFileCount() <= 1 && (v.Release.Target == nil || v.Release.Target.PackID == "") {
		size = v.Release.Size
	}
	if size <= 0 {
		return 0
	}
	return max(1, int(float64(size)*8/duration.Seconds()/1000))
}

// DisplayMedia projects the facts available for a version without publishing
// the planning defaults used to negotiate playback before admission.
func (v ReleaseVariant) DisplayMedia(runtime time.Duration) MediaInfo {
	info := v.Info
	info.BitrateKbps = v.DisplayBitrateKbps(runtime)
	if info.SyntheticBitrate || info.SyntheticVideoCodec {
		info.Streams = slices.Clone(info.Streams)
		for i := range info.Streams {
			st := &info.Streams[i]
			if info.SyntheticBitrate && st.Type == "video" {
				st.BitrateKbps = 0
			}
			if info.SyntheticVideoCodec && st.Type == "video" {
				st.Codec, st.Profile = "", ""
			}
		}
	}
	info.SyntheticBitrate, info.SyntheticVideoCodec = false, false
	return info
}

// MaxVariants caps both version-menu modes, including Auto. The resolver
// and Plex front end share this bound for tier/cut selection and balanced
// alternatives across resolutions.
const MaxVariants = 9

// MaxSameQualityAlternatives is the maximum value of the owner’s alternatives setting.
const MaxSameQualityAlternatives = 5

// VariantResolver lists distinct candidate releases of a title for a client,
// best first, without health-checking every one of them. Implemented by
// internal/resolver.
type VariantResolver interface {
	Variants(ctx context.Context, req ResolveRequest, max int) ([]ReleaseVariant, error)
}

// VariantPlayback is implemented by playback managers that can prepare a
// session on a specific release (the viewer picked a version). The release
// is health-checked like any other; when it is unavailable the manager falls
// back to the normal choice for the client.
type VariantPlayback interface {
	PrepareVariant(ctx context.Context, user *User, key RatingKey, caps ClientCaps, releaseID string) (*PlaySession, error)
}

// ExactVariantPlayback never substitutes a different release, including
// during later failover. The requested release may instead become unavailable.
type ExactVariantPlayback interface {
	PrepareExactVariant(ctx context.Context, user *User, key RatingKey, caps ClientCaps, releaseID string) (*PlaySession, error)
}

// CachedVariantPlayback fills offered versions with facts from an earlier
// probe of the same source, without probing.
type CachedVariantPlayback interface {
	WithCachedVariantInfo(ctx context.Context, user *User, title *Title, variants []ReleaseVariant) []ReleaseVariant
}

// DecisionTrace is the privacy-safe shape of the latest resolution for a
// title: ceilings, who chose, and a bounded candidate list. It has no
// username, address, or stream URL. Release names are the file names the
// resolver ranked.
type DecisionTrace struct {
	QualityFallback    string
	Profile            string
	ProfileMaxHeight   int
	ClientMaxHeight    int
	EffectiveMaxHeight int
	AllowHDR           bool
	AllowDolbyVision   bool
	Chooser            string
	ChosenVersion      string
	Candidates         []DecisionCandidate
}

// DecisionCandidate is one ranked or rejected release in a DecisionTrace.
type DecisionCandidate struct {
	ReleaseID     string
	Name          string
	Height        int
	Size          int64
	Score         float64
	Rejected      bool
	Reason        string
	Healthy       bool
	HealthChecked bool
}

// DecisionTraceSource is the latest resolution for a title. Plex reads it
// for the support capture and stays outside the resolver package.
type DecisionTraceSource interface {
	LatestDecision(key RatingKey) (DecisionTrace, bool)
}

// VersionSelectorPrefix identifies a configured menu choice rather than a
// concrete release. Only the resolver interprets or authorizes its payload.
const VersionSelectorPrefix = "ether-slot:v1:"

// KindAutoVersionID is the synthetic Auto slot identity of a plugin kind
// item's version menu (index 0). Its payload matches the canonical Auto
// selector ({"k":"auto"}), so Auto-slot checks recognize it uniformly across
// resolver, playback and frontends. Picked, Vela omits versionId.
const KindAutoVersionID = VersionSelectorPrefix + "eyJrIjoiYXV0byJ9"

// IsAutoVersionSelector reports whether selector denotes Auto (empty or an
// encoded {"k":"auto"} configured version slot).
func IsAutoVersionSelector(selector string) bool {
	if selector == "" || selector == KindAutoVersionID {
		return true
	}
	if !strings.HasPrefix(selector, VersionSelectorPrefix) || len(selector) > 256 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(selector, VersionSelectorPrefix))
	if err != nil {
		return false
	}
	var slot struct {
		Kind string `json:"k"`
	}
	return json.Unmarshal(raw, &slot) == nil && slot.Kind == "auto"
}

// IsExplicitVersionSlotSelector reports whether selector denotes a non-Auto
// configured version slot (as opposed to Auto or a legacy concrete release ID).
func IsExplicitVersionSlotSelector(selector string) bool {
	return strings.HasPrefix(selector, VersionSelectorPrefix) && !IsAutoVersionSelector(selector)
}

// VersionSlotPickerFacts describes a configured slot for display only.
// Only the resolver authorizes a selector for playback.
func VersionSlotPickerFacts(selector string) (alternative bool, source string) {
	if !strings.HasPrefix(selector, VersionSelectorPrefix) || len(selector) > 256 {
		return false, ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(selector, VersionSelectorPrefix))
	if err != nil {
		return false, ""
	}
	var slot struct {
		Kind    string `json:"k"`
		Ordinal int    `json:"n"`
		Source  string `json:"s"`
	}
	if json.Unmarshal(raw, &slot) != nil {
		return false, ""
	}
	return slot.Kind == "alternative" || slot.Kind == "distinct" || slot.Kind == "tier" && slot.Ordinal > 0,
		slot.Source
}

// VersionSlotLanguage returns the audio language a per-language version
// slot was offered for, as encoded in its selector, or "" for Auto,
// other slots and concrete release IDs. Reading it never authorizes
// the slot; only the resolver does that. Playback uses it to default
// to the chosen language's audio track.
func VersionSlotLanguage(selector string) string {
	if !strings.HasPrefix(selector, VersionSelectorPrefix) || len(selector) > 256 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(selector, VersionSelectorPrefix))
	if err != nil {
		return ""
	}
	var slot struct {
		Kind     string `json:"k"`
		Language string `json:"l"`
	}
	if json.Unmarshal(raw, &slot) != nil || slot.Kind != "language" {
		return ""
	}
	return strings.TrimSpace(slot.Language)
}

// VersionIneligibilityCode identifies a terminal delivery refusal for the
// selected release under the current client and server capabilities.
type VersionIneligibilityCode string

const (
	VersionVideoTranscodingDisabled VersionIneligibilityCode = "video_transcoding_disabled"
	VersionToneMapCapacity          VersionIneligibilityCode = "encoder_tonemap_capacity"
	VersionEncoderUnavailable       VersionIneligibilityCode = "encoder_unavailable"
	VersionNoCompatiblePath         VersionIneligibilityCode = "no_compatible_path"
)

type VersionIneligibleError struct {
	Code  VersionIneligibilityCode
	Cause error
}

func (e *VersionIneligibleError) Error() string        { return string(e.Code) }
func (e *VersionIneligibleError) Unwrap() error        { return e.Cause }
func (e *VersionIneligibleError) Is(target error) bool { return target == ErrVersionUnavailable }
