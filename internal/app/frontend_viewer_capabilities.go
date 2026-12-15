package app

import (
	"context"
	"net/netip"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	experiencepkg "github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

func (a *App) viewerCapabilities(local *identity.Local, experience frontend.Experience) frontend.ViewerCapabilitiesFunc {
	return func(ctx context.Context, viewer *frontend.Viewer, _ frontend.Device, ip netip.Addr) (frontend.ViewerCapabilities, error) {
		var out frontend.ViewerCapabilities
		if viewer == nil || viewer.ID <= 0 {
			return out, core.ErrUnauthorized
		}
		v, err := a.users.ActiveUser(ctx, viewer.ID)
		if err != nil || v == nil {
			return out, core.ErrUnauthorized
		}
		if a.safety != nil {
			v = a.safety.UserPolicy(v)
		}
		vcopy := *v
		vcopy.Delegated = viewer.Delegated
		v = &vcopy
		owner := v.IsOwner && !v.Delegated
		out.IsOwner = &owner
		if ip.IsValid() && !ip.IsUnspecified() && !ip.IsMulticast() {
			remote := !a.playbackLAN(ip)
			out.PeerRemote = &remote
		}
		if a.safety != nil {
			p, err := a.safety.FreshPolicy(ctx, v.ID)
			if err != nil {
				return out, err
			}
			// The bedtime carries the viewer's weekend, so an app reading
			// weekendTime knows which nights it applies to.
			out.Bedtime = safety.PolicyBedtime(p)
			state := safety.PlaybackTimeState(v, p, time.Now())
			out.BedtimeState = &state
			revision, err := viewerpolicy.Read(ctx, a.db)
			if err != nil {
				return out, err
			}
			out.PolicyRevision = revision
			can := a.safety.CanPlay(v, true, time.Now())
			out.CanPlayRemote = &can
			if out.PeerRemote != nil {
				play := a.safety.CanPlay(v, *out.PeerRemote, time.Now())
				out.CanPlay = &play
			}
			tags := append([]string{}, a.safety.ForUser(v).BlockedKeywords...)
			out.BlockedTags = &tags
			rating := v.MaxContentRating
			out.MaxRating = &rating
			cap := resolver.ApplyClientRulesForMedia(a.cfg.Read().Quality, core.ClientCaps{Remote: true}, v, core.MediaAny).MaxBitrateKbps
			out.RemoteBitrateKbps = &cap
		}
		limit := playback.UserStreamLimit(a.cfg.Read(), v)
		out.MaxActiveSessions = &limit
		transcode := a.transcoder != nil
		out.CanTranscode = &transcode
		out.CanTranscodeAudio = &transcode
		out.CanTranscodeVideo = &transcode
		out.CanRemux = &transcode
		cfg := a.cfg.Get()
		download := experiencepkg.DownloadsAllowed(v, cfg.Downloads.Enabled && a.downloadRemuxer != nil && a.playback != nil, cfg.Downloads.AllowFriends, a.safety)
		out.CanDownload = &download

		if a.livetv != nil {
			out.CanManageLiveTV = &owner
			if p, e := a.livetv.Policy(ctx, v.ID); e == nil {
				allowed := a.livetv.Enabled() && !p.Disabled
				out.CanUseLiveTV = &allowed
			}
		}
		if local != nil {
			if has, e := local.HasPassword(ctx, v.ID); e == nil {
				out.HasLocalPassword = &has
			}
		}
		if experience != nil {
			if views, e := experience.Views(ctx, v); e == nil {
				if views == nil {
					views = []frontend.View{}
				}
				out.AllowedLibraries = &views
			}
		}
		return out, nil
	}
}
