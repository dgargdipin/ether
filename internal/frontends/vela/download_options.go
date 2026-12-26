package vela

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type downloadOption struct {
	ID           string `json:"qualityId"`
	Mode         string `json:"mode"`
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
	VideoBitrate int    `json:"videoBitrate,omitempty"`
	VideoCodec   string `json:"videoCodec,omitempty"`
	AudioCodec   string `json:"audioCodec,omitempty"`
	DynamicRange string `json:"dynamicRange,omitempty"`
	Container    string `json:"container,omitempty"`
	Estimate     int64  `json:"estimatedBytes,omitempty"`

	recipe frontend.PreparedDownloadVariant
}

type downloadOptions struct {
	TitleID      string           `json:"titleId"`
	VersionID    string           `json:"versionId"`
	Availability string           `json:"availability"`
	Options      []downloadOption `json:"options"`

	title    frontend.Title
	caps     frontend.ClientCaps
	offline  *frontend.OriginalPlaybackCapabilities
	release  string
	declared client
}

func (i *instance) preparedAvailable(v *frontend.Viewer) bool {
	return i.prepared != nil && i.prepared.Available() && i.preparedPolicyAllows(v)
}

func (i *instance) preparedPolicyAllows(v *frontend.Viewer) bool {
	cfg := i.host.HostConfig()
	if cfg.Downloads.NoTranscode || cfg.Transcode.VideoTranscodingOff() || !cfg.OperatorPolicy().Allows(frontend.OperatorDownloads) {
		return false
	}
	if p, ok := i.host.ViewerPolicy.(frontend.VideoTranscodingPolicy); ok && p.VideoTranscodingDisabled(v) {
		return false
	}
	if p, ok := i.host.ViewerPolicy.(frontend.DownloadLimitPolicy); ok && p.DownloadAllowance(v).NoTranscode {
		return false
	}
	return true
}

func (i *instance) downloadQualityLimits(v *frontend.Viewer, caps frontend.ClientCaps) frontend.ClientCaps {
	cfg := i.host.HostConfig()
	caps.MaxHeight = lowerDownloadHeight(caps.MaxHeight, cfg.Downloads.MaxHeight)
	if p, ok := i.host.ViewerPolicy.(frontend.DownloadLimitPolicy); ok {
		caps.MaxHeight = lowerDownloadHeight(caps.MaxHeight, p.DownloadAllowance(v).MaxHeight)
	}
	if p, ok := i.host.ViewerPolicy.(frontend.BitrateAccessPolicy); ok {
		caps.MaxBitrateKbps = lowerDownloadHeight(caps.MaxBitrateKbps, p.BitrateLimit(v))
	}
	if caps.Remote {
		caps.MaxBitrateKbps = lowerDownloadHeight(caps.MaxBitrateKbps, cfg.Transcode.RemoteMaxBitrateKbps)
	}
	return caps
}

func (i *instance) downloadError(w http.ResponseWriter, r *http.Request, status int, class, code string, after int) {
	downloadProblem(w, status, class, code, preparedDownloadMessage(code, requestDevice(r).Language), after)
}

func (i *instance) downloadOptionsRoute(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil {
		i.downloadError(w, r, 401, "authentication", "authentication_failed", 0)
		return
	}
	if options, ok := i.projectDownloadOptions(w, r, v, r.URL.Query().Get("versionId")); ok {
		send(w, 200, options)
	}
}

func (i *instance) projectDownloadOptions(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, version string) (downloadOptions, bool) {
	var out downloadOptions
	k, err := key(r)
	if err != nil {
		i.downloadError(w, r, 404, "not-found", "not_found", 0)
		return out, false
	}
	if _, ok := i.downloadPolicy(v); !ok || !i.host.HostConfig().OperatorPolicy().Allows(frontend.OperatorDownloads) {
		i.downloadError(w, r, 403, "policy", "download_not_allowed", 0)
		return out, false
	}
	dev := requestDevice(r)
	out.declared = i.negotiatedClientFor(r, dev)
	out.declared.Device.ID = dev.ID
	out.offline = out.declared.OriginalPlayback
	if dev.ID == "" || !out.offline.Valid() {
		i.downloadError(w, r, 422, "request", "capabilities_unknown", 0)
		return out, false
	}
	decl, err := i.clientCapabilities(r, v, out.declared)
	if err != nil {
		fail(w, err, r)
		return out, false
	}
	out.caps = decl.Client
	if out.caps.DefaultRemoteBitrate {
		out.caps.MaxBitrateKbps, out.caps.DefaultRemoteBitrate = 0, false
	}
	var allowance frontend.DownloadAllowance
	if p, ok := i.host.ViewerPolicy.(frontend.DownloadLimitPolicy); ok {
		allowance = p.DownloadAllowance(v)
	}
	cfg := i.host.HostConfig().Downloads
	out.caps.MaxHeight = lowerDownloadHeight(out.caps.MaxHeight, decl.Quality.MaxHeight)
	out.caps = i.downloadQualityLimits(v, out.caps)
	ctx := frontend.WithLocalResponse(frontend.WithColdDetail(r.Context(), k))
	detail, err := i.downloadItem(ctx, frontend.ItemRequest{Viewer: v, Device: dev, Key: k})
	if err != nil || detail.Title.Key != k || detail.Unavailable != nil ||
		detail.Title.IsFutureRelease(i.serverNow()) || detail.CanPlay != nil && !*detail.CanPlay ||
		(k.Kind() != frontend.KindMovie && k.Kind() != frontend.KindEpisode && !k.IsPluginKey() && !k.IsLocalFileKey()) {
		i.downloadError(w, r, 404, "not-found", "not_found", 0)
		return out, false
	}
	out.title = detail.Title
	out.TitleID, out.VersionID, out.Availability = ids.RatingKeyGUID(k), version, "source_details_needed"
	out.Options = []downloadOption{}
	scope := frontend.VersionScope{Viewer: v, Device: dev, Protocol: "vela", Caps: decl.Client}
	selector := ""
	if version != "" {
		if stored, ok := i.host.VersionHandles.(frontend.StoredVersionLookup); ok {
			target, err := stored.LookupStoredVersion(ctx, scope, version)
			if errors.Is(err, frontend.ErrVersionNotStored) {
				if listed, ok := i.host.VersionHandles.(frontend.ListedVersionHandles); ok {
					target, err = listed.ResolveListed(frontend.WithQuietIdentity(ctx), scope, k, version)
				}
			}
			if err != nil || target.Item != k {
				i.downloadError(w, r, 409, "source", "quality_changed", 0)
				return out, false
			}
			selector = target.Release
		} else {
			i.downloadError(w, r, 409, "source", "quality_changed", 0)
			return out, false
		}
	}
	if p, ok := i.host.ViewerPolicy.(frontend.PlaybackConfirmationPolicy); ok {
		if _, err := p.ConfirmPlayback(ctx, v, out.caps.Remote, i.serverNow()); err != nil {
			i.downloadError(w, r, 403, "policy", "download_not_allowed", 0)
			return out, false
		}
	}
	policy, err := i.viewerPolicyWire(r, v, dev, nil)
	if err != nil {
		i.downloadError(w, r, 503, "capacity", "resource_capacity", 5)
		return out, false
	}
	req := frontend.ResolveRequest{Title: &out.title, User: v, Client: out.caps}
	var variants []frontend.ReleaseVariant
	if facts, ok := i.host.Editions.(interface {
		DownloadVersionFacts(context.Context, frontend.ResolveRequest) ([]frontend.ReleaseVariant, error)
	}); ok {
		variants, _ = facts.DownloadVersionFacts(ctx, req)
	} else if editions, ok := i.host.Editions.(frontend.VersionSlots); ok {
		variants, _ = editions.VersionSlots(ctx, req, frontend.MaxVariants, false)
	}
	var selected *frontend.ReleaseVariant
	for index := range variants {
		row := &variants[index]
		if row.Auto && (selector == "" || frontend.IsAutoVersionSelector(selector)) ||
			selector != "" && (selector == variantSelectorID(*row) || selector == row.Release.ID) {
			selected = row
			break
		}
	}
	if selected == nil && selector == "" && len(variants) == 1 {
		selected = &variants[0]
	}
	if selected == nil {
		return out, true
	}
	if version == "" {
		sel := variantSelectorID(*selected)
		out.VersionID = i.issueVersionHandles(ctx, scope, k, []frontend.ReleaseVariant{*selected})[sel]
	}
	out.release = selected.Release.ID
	info := selected.Info
	video := info.Video()
	if video == nil || info.Estimated || out.VersionID == "" || out.release == "" || frontend.IsAutoVersionSelector(out.release) {
		return out, true
	}
	bitrate := info.BitrateKbps
	if bitrate <= 0 && info.Size > 0 && info.Duration > 0 {
		bitrate = int(float64(info.Size) * 8 / info.Duration.Seconds() / 1000)
	}
	if out.offline.Supports(info, -1) && (out.caps.MaxHeight <= 0 || video.Height > 0 && video.Height <= out.caps.MaxHeight) &&
		(out.caps.MaxBitrateKbps <= 0 || bitrate > 0 && bitrate <= out.caps.MaxBitrateKbps) {
		out.Options = append(out.Options, downloadOption{ID: "original", Mode: "original", Estimate: info.Size})
	}
	if i.preparedAvailable(v) {
		identityCaps := out.caps
		identityCaps.ClientIP = ""
		for _, q := range i.prepared.Variants(info, out.caps, out.offline) {
			// Sign the recipe and the effective policy rather than storing
			// offers in process memory. App and server restarts can reread it.
			mac := hmac.New(sha256.New, i.nonceKey)
			_, _ = mac.Write([]byte(hashJSON([]any{v.ID, policy["policyRevision"], dev.ID, k, out.VersionID, out.release, q.Rung, cfg, allowance, decl.Quality.SelectionKey, identityCaps, out.offline})))
			option := downloadOption{
				ID: hex.EncodeToString(mac.Sum(nil)), Mode: "convert", Width: q.Rung.Width,
				Height: q.Rung.Height, VideoBitrate: q.Rung.VideoBitrate, VideoCodec: q.Rung.Codec,
				AudioCodec: q.Decision.AudioCodec, DynamicRange: q.Rung.DynamicRange, Container: "mp4", recipe: q,
			}
			if info.Duration > 0 {
				option.Estimate = int64(float64(q.Rung.AverageBandwidth) * info.Duration.Seconds() / 8)
			}
			out.Options = append(out.Options, option)
		}
	}
	out.Availability = "available"
	return out, true
}
