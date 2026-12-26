package vela

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func (i *instance) prepareDownload(w http.ResponseWriter, r *http.Request) {
	v, credential, err := i.viewer(r)
	if err != nil {
		i.downloadError(w, r, 401, "authentication", "authentication_failed", 0)
		return
	}
	ctx := r.Context()
	dev := requestDevice(r)
	requestKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	var req struct {
		VersionID string `json:"versionId"`
		QualityID string `json:"qualityId"`
	}
	if body(r, &req) != nil || dev.ID == "" || requestKey == "" || len(requestKey) > 256 ||
		len(req.VersionID) > frontend.MaxVersionHandleLength || req.QualityID == "" || len(req.QualityID) > 128 {
		i.downloadError(w, r, 400, "request", "invalid_request", 0)
		return
	}
	title, err := key(r)
	if err != nil {
		i.downloadError(w, r, 404, "not-found", "not_found", 0)
		return
	}
	if _, allowed := i.downloadPolicy(v); !allowed {
		i.downloadError(w, r, 403, "policy", "download_not_allowed", 0)
		return
	}
	if i.prepared == nil {
		i.downloadError(w, r, 422, "source", "quality_unavailable", 0)
		return
	}
	requestKey = hash(requestKey)
	raw, _ := ctx.Value(bodyKey{}).(json.RawMessage)
	digest := hashJSON([]any{title, raw})
	replay := func(job frontend.PreparedDownloadJob) {
		j := job.Info()
		if j.Digest != digest {
			i.downloadError(w, r, 409, "request", "idempotency_conflict", 0)
			return
		}
		if !i.preparedVisible(ctx, v, dev, j.Title) {
			i.downloadError(w, r, 404, "not-found", "not_found", 0)
			return
		}
		job.Check(ctx)
		i.answerPrepared(w, r, job.Info(), true)
	}
	if j, err := i.prepared.ByKey(ctx, requestKey, v.ID, dev.ID); err == nil {
		replay(j)
		return
	} else if !errors.Is(err, frontend.ErrNotFound) {
		i.downloadError(w, r, 503, "capacity", "resource_capacity", 5)
		return
	}
	options, ok := i.projectDownloadOptions(w, r, v, req.VersionID)
	if !ok {
		return
	}
	var selected downloadOption
	for _, option := range options.Options {
		if option.Mode == "convert" && option.ID == req.QualityID {
			selected = option
			break
		}
	}
	if selected.ID == "" {
		code, status := "quality_changed", 409
		if req.QualityID == "original" || !i.preparedAvailable(v) {
			code, status = "quality_unavailable", 422
		}
		i.downloadError(w, r, status, "source", code, 0)
		return
	}
	if _, err := i.grantScope(ctx, credential, dev); err != nil {
		fail(w, err, r)
		return
	}
	id, err := mintReadTicketToken()
	if err != nil {
		fail(w, err, r)
		return
	}
	job, err := i.prepared.Create(ctx, v, frontend.PreparedDownloadRequest{
		ID: id, Device: dev.ID, Key: requestKey, Digest: digest, Title: options.title,
		Version: options.VersionID, Release: options.release, Recipe: selected.recipe, Estimate: selected.Estimate,
		Caps: options.caps, OriginalPlayback: options.offline,
		Authorize: func(ctx context.Context, viewer *frontend.Viewer, j frontend.PreparedDownloadInfo) (*frontend.Viewer, error) {
			return i.checkPreparedViewer(ctx, viewer, dev, j, options.caps, true)
		},
		Describe: func(ctx context.Context, viewer *frontend.Viewer, source *frontend.OfflineDownloadSource) frontend.PreparedDownloadMetadata {
			tracks, sidecars := i.downloadSidecars(ctx, viewer, &options.title, source, "")
			markers := i.skipMarkers(ctx, title, source.Media, options.declared.Features.RecapPreviewMarkers)
			return frontend.PreparedDownloadMetadata{Sidecars: sidecars, SidecarTracks: tracks, Markers: markers}
		},
	})
	if errors.Is(err, frontend.ErrPreparedDownloadLimit) {
		i.downloadError(w, r, 429, "policy", "download_limit", 0)
		return
	}
	if err != nil {
		if existing, lookup := i.prepared.ByKey(ctx, requestKey, v.ID, dev.ID); lookup == nil {
			replay(existing)
			return
		}
		i.downloadError(w, r, 503, "capacity", "resource_capacity", 5)
		return
	}
	if job == nil {
		i.downloadError(w, r, 429, "capacity", "try_again_later", 30)
		return
	}
	i.answerPrepared(w, r, job.Info(), true)
}

func (i *instance) preparedVisible(ctx context.Context, v *frontend.Viewer, dev frontend.Device, k frontend.RatingKey) bool {
	if _, allowed := i.downloadPolicy(v); !allowed || !i.host.HostConfig().OperatorPolicy().Allows(frontend.OperatorDownloads) {
		return false
	}

	detail, err := i.downloadItem(ctx, frontend.ItemRequest{Viewer: v, Device: dev, Key: k})
	return err == nil && detail.Title.Key == k && detail.Unavailable == nil &&
		!detail.Title.IsFutureRelease(i.serverNow()) && (detail.CanPlay == nil || *detail.CanPlay)
}

func (i *instance) preparedViewer(ctx context.Context, access ticketAccess, j frontend.PreparedDownloadInfo) (*frontend.Viewer, error) {
	v, err := access.currentViewer(ctx, i.host.Identity)
	if err != nil || v == nil {
		return nil, frontend.ErrPreparedDownloadPolicy
	}
	return i.checkPreparedViewer(ctx, v, access.device, j, frontend.ClientCaps{}, false)
}

func (i *instance) checkPreparedViewer(ctx context.Context, v *frontend.Viewer, dev frontend.Device, j frontend.PreparedDownloadInfo, caps frontend.ClientCaps, worker bool) (*frontend.Viewer, error) {
	if !i.preparedVisible(ctx, v, dev, j.Title) || !i.preparedPolicyAllows(v) || worker && !i.prepared.Available() {
		return nil, frontend.ErrPreparedDownloadPolicy
	}
	if p, ok := i.host.ViewerPolicy.(frontend.PlaybackConfirmationPolicy); ok {
		current, err := p.ConfirmPlayback(ctx, v, j.Remote, i.serverNow())
		if err != nil || current == nil {
			return nil, frontend.ErrPreparedDownloadPolicy
		}
		v = current
	}
	caps.Remote = j.Remote
	if i.host.Capabilities != nil {
		caps.Protocol = "vela"
		caps.ClientID = frontend.PlaybackClientID("vela", dev.ID)
		caps.DeviceName, caps.Platform = dev.DeviceName, dev.Platform
		applied := i.host.Capabilities.ApplyClientRules(i.host.HostConfig().Quality, caps, v, frontend.MediaAny)
		caps.MaxHeight = lowerDownloadHeight(caps.MaxHeight, applied.MaxHeight)
		if !applied.DefaultRemoteBitrate {
			caps.MaxBitrateKbps = lowerDownloadHeight(caps.MaxBitrateKbps, applied.MaxBitrateKbps)
		}
		caps.NoVideoTranscode = caps.NoVideoTranscode || applied.NoVideoTranscode
	}
	caps = i.downloadQualityLimits(v, caps)
	if caps.NoVideoTranscode || caps.MaxHeight > 0 && j.Rung.Height > caps.MaxHeight ||
		caps.MaxBitrateKbps > 0 && j.Rung.Bandwidth > caps.MaxBitrateKbps*1000 {
		return nil, frontend.ErrPreparedDownloadPolicy
	}
	blocked, err := i.host.OfflineDownloads.ReleaseBlocked(ctx, j.Release)
	if err != nil || blocked {
		return nil, frontend.ErrSourceChanged
	}
	return v, nil
}

func (i *instance) answerPrepared(w http.ResponseWriter, r *http.Request, j frontend.PreparedDownloadInfo, prepare bool) {
	if prepare {
		w.Header().Set("Location", "/vela/v0/downloads/"+j.ID)
	}
	if j.State == "expired" || j.State == "ready" && j.Expires <= i.serverNow().UnixMilli() {
		i.downloadError(w, r, 410, "source", "download_expired", 0)
		return
	}
	out := object{"id": j.ID, "state": j.State, "progress": nil}
	status := http.StatusOK
	switch j.State {
	case "queued", "preparing", "encoding", "finalizing":
		out["pollAfterSeconds"] = 3
		if j.Progress != nil {
			out["progress"] = *j.Progress
		}
		if prepare {
			status = http.StatusAccepted
		}
	}
	switch j.State {
	case "ready":
		out["progress"], out["byteLength"], out["etag"], out["expiresAt"] = 1, j.Size, j.ETag, time.UnixMilli(j.Expires).UTC()
	case "failed":
		class := "source"
		switch j.Problem {
		case "server_restarted", "resource_capacity", "download_storage_full":
			class = "capacity"
		case "download_not_allowed", "download_limit":
			class = "policy"
		}
		out["error"] = object{"class": class, "code": j.Problem,
			"message": preparedDownloadMessage(j.Problem, requestDevice(r).Language), "retry": object{"allowed": true}}
	}
	send(w, status, out)
}

func (i *instance) preparedRequest(w http.ResponseWriter, r *http.Request) (frontend.PreparedDownloadJob, ticketAccess, bool) {
	var none ticketAccess
	v, credential, err := i.viewer(r)
	if err != nil {
		i.downloadError(w, r, 401, "authentication", "authentication_failed", 0)
		return nil, none, false
	}
	dev := requestDevice(r)
	if i.prepared == nil || dev.ID == "" {
		i.downloadError(w, r, 404, "not-found", "not_found", 0)
		return nil, none, false
	}
	job, err := i.prepared.ByID(r.Context(), r.PathValue("job"), v.ID, dev.ID)
	if err != nil {
		i.downloadError(w, r, 404, "not-found", "not_found", 0)
		return nil, none, false
	}
	title := job.Info().Title
	if !i.preparedVisible(r.Context(), v, dev, title) {
		i.downloadError(w, r, 404, "not-found", "not_found", 0)
		return nil, none, false
	}
	grant, err := i.grantScope(r.Context(), credential, dev)
	if err != nil {
		fail(w, err, r)
		return nil, none, false
	}
	return job, ticketAccess{viewerID: v.ID, device: dev, key: title, scope: grant}, true
}

func (i *instance) statusPrepared(w http.ResponseWriter, r *http.Request) {
	if job, _, ok := i.preparedRequest(w, r); ok {
		job.Check(r.Context())
		i.answerPrepared(w, r, job.Info(), false)
	}
}

func (i *instance) cancelPrepared(w http.ResponseWriter, r *http.Request) {
	job, _, ok := i.preparedRequest(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	job.Check(ctx)
	j := job.Info()
	if j.State == "expired" || j.State == "ready" && j.Expires <= i.serverNow().UnixMilli() {
		i.downloadError(w, r, 410, "source", "download_expired", 0)
		return
	}
	if err := job.Cancel(ctx); err != nil {
		i.downloadError(w, r, 503, "capacity", "resource_capacity", 5)
		return
	}
	i.answerPrepared(w, r, job.Info(), false)
}

func (i *instance) grantPrepared(w http.ResponseWriter, r *http.Request) {
	job, access, ok := i.preparedRequest(w, r)
	if !ok {
		return
	}
	var req struct{}
	if body(r, &req) != nil {
		i.downloadError(w, r, 400, "request", "invalid_request", 0)
		return
	}
	job.Check(r.Context())
	j := job.Info()
	if j.State == "expired" || j.State == "ready" && j.Expires <= i.serverNow().UnixMilli() {
		i.downloadError(w, r, 410, "source", "download_expired", 0)
		return
	}
	if j.State != "ready" || j.Media == nil {
		i.downloadError(w, r, 409, "source", "download_not_ready", 0)
		return
	}
	if !job.CanReach(r.Context()) {
		i.downloadError(w, r, 503, "capacity", "resource_capacity", 5)
		return
	}
	if _, err := i.preparedViewer(r.Context(), access, j); err != nil {
		i.downloadError(w, r, 403, "policy", "download_not_allowed", 0)
		return
	}
	now := i.serverNow()
	expiry := now.Add(downloadTicketTTL)
	if end := time.UnixMilli(j.Expires); end.Before(expiry) {
		expiry = end
	}
	token, err := i.sealPreparedTicket(j, access, expiry)
	if err != nil {
		fail(w, err, r)
		return
	}
	filename := downloadFilename("", j.Name) + ".mp4"
	c := i.negotiatedClientFor(r, access.device)
	audio, subs := offlineDownloadTracks(*j.Media, c.SubtitleFormats)
	downloadURL := "/vela/v0/download/" + token
	for _, track := range j.SidecarTracks {
		// The stored relative URL has no grant scope or credential.
		if suffix, ok := track["url"].(string); ok {
			url := downloadURL + suffix
			track["url"] = url
			track["delivery"] = object{"kind": "external", "format": "webvtt", "url": url}
			subs = append(subs, track)
		}
	}
	send(w, http.StatusOK, downloadGrant{TitleID: ids.RatingKeyGUID(j.Title), VersionID: j.Version,
		URL: downloadURL, ExpiresAt: expiry.UTC(), ETag: j.ETag, SourceID: strings.Trim(j.ETag, `"`),
		ByteLength: j.Size, MIMEType: "video/mp4", Filename: filename, Container: "mp4",
		OriginalVideo: originalVideo(*j.Media), AudioTracks: audio, SubtitleTracks: subs, Chapters: chapters(*j.Media), Markers: j.Markers})
}
