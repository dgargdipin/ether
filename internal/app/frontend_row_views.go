package app

import (
	"context"
	"time"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
)

func (a *App) newRowViews(protocol core.Protocol, rows *experience.RowsService, receipts *experience.Receipts, visibility experience.Visibility, libraries []experience.Library, live ...func() []experience.Library) (*experience.RowViewService, error) {
	var liveFn func() []experience.Library
	if len(live) > 0 {
		liveFn = live[0]
	}
	d := experience.RuntimeRowViews{DB: a.db, PendingWatch: a.state.PendingWatchRevision, Protocol: protocol, Receipts: receipts, Visibility: visibility, Libraries: libraries, LiveLibraries: liveFn, Active: a.users.PolicyUser, CachedGet: a.catalog.CachedGet, CachedGetMany: a.catalog.CachedGetMany, Playlists: a.playlists, Situation: situationFor,
		Snapshot: func(ctx context.Context, request frontend.RowRequest, situation core.HomeSituation) ([]frontend.Row, error) {
			return rows.SnapshotRows(rowSnapshotContext(ctx, situation), request, protocol)
		}}
	if a.collections != nil {
		d.Collections = a.collections
	}
	if a.availability != nil {
		d.CurrentAvailable = a.availability.FilterDiscoveryCurrent
	}
	if a.episodeorder != nil {
		d.CachedVirtualSeason = a.episodeorder.CachedVirtualSeason
	}
	if a.livetv != nil {
		d.Live = liveForApp{svc: a.livetv, app: string(protocol), offered: func() bool { return a.cfg.Read().LiveTV.AppsOffered() }}
	}
	if protocol == "vela" {
		d.HomeRowsRevision = a.velaHomeRowsRevision
		d.ListingRevision = a.personalize.PrepareVelaListing
		if now := a.fixtureClock(); now != nil {
			d.Situation = func(req frontend.RowRequest) core.HomeSituation {
				return situationAt(req, now())
			}
		}
	}
	return experience.NewRuntimeRowViews(d)
}

func rowSnapshotContext(ctx context.Context, situation core.HomeSituation) context.Context {
	return availability.WithDiscoveryMemo(livetv.WithChannelMemo(context.WithValue(ctx, experienceSituationKey{}, situation)))
}

func (a *App) velaHomeRowsRevision(ctx context.Context, viewer *core.User) string {
	rev := ""
	if a.availability != nil {
		rev = a.availability.HomeRowsRevision(ctx, a.homeAvailabilityWindows(ctx, viewer))
	}
	if a.livetv != nil && a.cfg.Read().LiveTV.AppsOffered() {
		rev += "." + a.livetv.HomeOnNowRevision(core.WithLiveApp(ctx, "vela"), viewer)
	}
	return rev
}

type rowViewCollectionSource = experience.RowViewCollectionSource

func rowViewCollectionMembers(ctx context.Context, source rowViewCollectionSource, user *core.User, collection core.RatingKey, refs []core.NeutralEntryRef) bool {
	return experience.RowViewCollectionMembers(ctx, source, user, collection, refs)
}

// liveForApp applies the owner's per-app channel visibility to Home rows.
// The descriptor builders use only the already-authorized guide records.
type liveRowArtwork struct{}

func (liveRowArtwork) ChannelImage(u *core.User, c livetv.Channel) frontend.Image {
	return (artworkservice.Source{}).ChannelImage(u, c)
}
func (liveRowArtwork) ProgrammeImages(u *core.User, p livetv.Programme) []frontend.Image {
	return (artworkservice.Source{}).ProgrammeImages(u, p)
}

func (liveRowArtwork) ProgrammeCard(u *core.User, p livetv.Programme) frontend.Image {
	return (artworkservice.Source{}).ProgrammeCard(u, p)
}

type liveForApp struct {
	liveRowArtwork
	svc     *livetv.Service
	app     string
	offered func() bool
}

func (l liveForApp) AllowedChannels(ctx context.Context, u *core.User) ([]livetv.Channel, error) {
	if l.offered != nil && !l.offered() {
		return nil, nil
	}
	return l.svc.AllowedChannels(core.WithLiveApp(ctx, l.app), u)
}

func (l liveForApp) OnNowForIDs(ctx context.Context, u *core.User, now, until time.Time, ids []string) ([]livetv.Channel, []livetv.Programme, error) {
	if l.offered != nil && !l.offered() {
		return nil, nil, nil
	}
	return l.svc.OnNowForIDs(core.WithLiveApp(ctx, l.app), u, now, until, ids)
}
