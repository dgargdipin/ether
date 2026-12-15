package app

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/markers"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/plexguide"
)

func (a *App) buildLiveTV() error {
	if !a.cfg.OperatorPolicy().Allows(operatorpolicy.LiveTV) {
		return nil
	}
	if err := a.buildOnAir(); err != nil {
		return err
	}
	var tc core.Transcoder
	if a.transcoder != nil {
		tc = a.transcoder
	}
	var avail core.AvailabilitySource
	if a.resolver != nil {
		avail = a.resolver
	}
	ffmpeg := ""
	if a.transcoder != nil {
		ffmpeg = a.transcoder.FFmpegPath()
	}
	var imageURL core.ImageURLFunc
	if a.tmdb != nil {
		imageURL = a.tmdb.ImageURL
	}
	svc, err := livetv.New(livetv.Options{CheckProfilePIN: func(ctx context.Context, viewer int64, pin core.LivePIN) error {
		return identity.CheckLivePIN(ctx, a.db, viewer, pin)
	}, OperatorPolicy: a.cfg.OperatorPolicy(), ActivityChanged: a.onair.SetEnabled, SessionsChanged: a.notifySessionsChanged, SessionExpired: func(playID string) {
		if playID == "" || a.frontends == nil || a.frontends.broker == nil {
			return
		}
		broker := a.frontends.broker
		a.background.Start(func(parent context.Context) {
			ctx, cancel := context.WithTimeout(parent, 5*time.Second)
			defer cancel()
			broker.CleanupStoppedLive(ctx, playID)
		})
	}, ObserveSession: func(p *core.PlaySession, ended bool, problem string) {
		if a.stats == nil || p == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := a.stats.QueueRecord(ctx, p, ended, problem); err != nil {
			a.log.Warn("record live tv stats", "err", err)
		}
	}, RemoteUploadCap: a.remoteUploadCap, SourcesChanged: func() {
		a.publishDashboard()
		if a.streamRT != nil {
			if err := a.streamRT.Publish(context.Background(), admin.StreamLiveTVChanged, nil); err != nil {
				a.log.Warn("publish live TV source change", "error", err)
			}
		}
	}, VODChanged: func() {
		if a.resolver != nil {
			a.resolver.VODCatalogChanged(context.Background())
		}
	}, BreakInput: a.channelBreakInput, BreakAnalyzer: &markers.BreakAnalyzer{DB: a.db, FFmpeg: ffmpeg, OnEvidence: a.opts.BreakEvidenceObserver, Hardware: func() core.HWAccel {
		if a.transcoder == nil {
			return core.HWAccel{}
		}
		return a.transcoder.HWAccel()
	}, ScanPolicy: func() markers.BreakScanPolicy {
		c := a.cfg.Read().LiveTV
		return markers.BreakScanPolicy{DailyBytes: c.BreakScanDailyBytes, ReleaseBytes: c.BreakScanReleaseBytes, LargeReleaseBytes: c.BreakScanLargeReleaseBytes, AllowLarge: c.BreakScanAllowLarge}
	}}, GuideAI: a.llm, Reels: a.onairReelSnapshot, Graphics: a.onair, InputUser: a.liveTVInputUser, StyleScreens: a.onair.StyleScreens, AudioTrack: a.liveTVAudioTrack, PersonalChanged: func(viewer int64) {
		a.frontends.notifyLiveLineup(viewer)
	}, Picker: a.personalize, Watchlist: a.watchlist, State: a.state, Users: a.users, Logger: a.log.With("component", "livetv"), Events: a.eventBus, GuideProvider: &guide.Client{DB: a.db, HTTPClient: egress.Client(egress.CapDirect, 20*time.Second), Token: func() string { return a.cfg.Read().Plex.Token }}, Now: parityClock(), Showcase: parityShowcase(), DB: a.db, Sealer: a.cfg, Catalog: a.catalog, ImageURL: imageURL, Collections: a.collections, Playback: a.playback, Transcoder: tc, Availability: avail, CheckAvailability: func(ctx context.Context, key core.RatingKey) (bool, bool) {
		if a.resolver == nil {
			return false, false
		}
		title, err := a.catalog.Get(ctx, key)
		if err != nil {
			return false, false
		}
		if a.availability != nil {
			ctx = a.availability.ChannelCheckContext(ctx)
		}
		return a.resolver.CheckChannelAvailability(ctx, title)
	}, Allowed: a.safety.Allowed, CanPlay: a.safety.CanPlay, ConfirmAdmission: a.safety.ConfirmAdmission, LogoIndexURL: func() string { return a.cfg.Read().LiveTV.LogoIndexURL }, HealthSweepMinutes: func() int { return a.cfg.Read().LiveTV.HealthSweepMinutes }, LatencyProfile: func() string { return a.cfg.Read().LiveTV.LatencyProfile }, Stability: func() string { return a.cfg.Read().LiveTV.Stability }, StreamLimit: func(u *core.User) int { return playback.UserStreamLimit(a.cfg.Read(), a.safety.UserPolicy(u)) }, Warm: func(ctx context.Context, key core.RatingKey, at time.Duration) error {
		if !a.registrar.Status().PlexPass {
			return core.ErrUnauthorized
		}
		u, err := a.users.Owner(ctx)
		if err != nil {
			return err
		}
		a.playback.Prewarm(ctx, u, key, core.ClientCaps{Product: "Ether Live TV", ClientID: "ether-channel-prewarm", MaxHeight: 1080, MaxBitrateKbps: 6000, BroadcastBitrateKbps: 6000, VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "ac3", "eac3"}, Containers: []string{"mp4", "mkv"}}, core.PrewarmOptions{Reason: core.PrewarmDetail, StartOffset: at, DuringPlayback: true, PrefetchBytes: 32 << 20})
		return nil
	}, TimeshiftMinutes: func() int { return a.cfg.Read().LiveTV.EffectiveTimeshiftMinutes() },
		TimeshiftBudgetBytes: func() int64 { return a.cfg.Read().EffectiveCache().BudgetBytes },
		TimeshiftDir:         a.cfg.Read().Transcode.TempDir,
		DVR:                  a.liveTVDVRSettings,
	})
	if err != nil {
		return err
	}
	a.livetv = svc
	svc.SetOnChange(func() {
		a.frontends.notifyLiveLineup(0)
	})
	a.subscribeLiveTVConfig(svc)
	a.onair.SetEnabled(svc.Enabled())
	a.closers = append(a.closers, func() { svc.Close() })
	return nil
}

func (a *App) subscribeLiveTVConfig(svc *livetv.Service) {
	var offered atomic.Bool
	offered.Store(a.cfg.Read().LiveTV.AppsOffered())
	a.cfg.Subscribe(func(cfg config.Config) {
		if next := cfg.LiveTV.AppsOffered(); offered.Swap(next) != next {
			a.frontends.notifyLiveLineup(0)
		}
		svc.RequestGuideRefresh()
	})
}

// liveTVDVRSettings maps the owner's recording settings onto the Live TV
// service. Recordings default to a folder in the data directory.
func (a *App) liveTVDVRSettings() livetv.DVRSettings {
	c := a.cfg.Read().LiveTV.DVR
	dir := c.Path
	if dir == "" {
		dir = filepath.Join(a.opts.DataDir, "recordings")
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	const gb = int64(1) << 30
	minFree := int64(10) * gb
	switch {
	case c.MinFreeGB < 0:
		minFree = 0
	case c.MinFreeGB > 0:
		minFree = int64(c.MinFreeGB) * gb
	}
	return livetv.DVRSettings{
		Dir:          dir,
		PrePad:       time.Duration(c.PrePadSeconds) * time.Second,
		PostPad:      time.Duration(c.PostPadSeconds) * time.Second,
		MaxBytes:     int64(c.MaxGB) * gb,
		MinFreeBytes: minFree,
	}
}

// liveTVInputUser supplies source identity only after admin auth has admitted
// a tokenless LAN setup request. It never grants channel or HTTP access.
func (a *App) liveTVInputUser(ctx context.Context) (*core.User, error) {
	u, err := a.users.Owner(ctx)
	if err == nil {
		return u, nil
	}
	c := a.cfg.Read()
	access, admitted := admin.RequestAccess(ctx)
	if errors.Is(err, core.ErrNotFound) && admitted && access.SetupPlayback && !access.Owner && !access.SetupComplete && !c.SetupComplete && !c.Plex.Claimed && c.Plex.OwnerPlexID == 0 {
		return &core.User{ID: core.SetupOwnerID, Username: "setup-owner", IsOwner: true}, nil
	}
	return nil, err
}

// liveTVAudioTrack chooses a channel programme's audio with the user's stream
// preferences, the same rules normal playback applies.
func (a *App) liveTVAudioTrack(ctx context.Context, user *core.User, key core.RatingKey, info core.MediaInfo, original string) int {
	if a.trackprefs == nil || user == nil {
		return -1
	}
	sel, err := a.trackprefs.Select(ctx, user.ID, key, info, original)
	if err != nil {
		a.log.Warn("livetv: stream preferences for channel audio", "err", err, "key", key)
		return -1
	}
	return sel.Audio
}
