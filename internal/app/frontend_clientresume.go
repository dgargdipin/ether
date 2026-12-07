package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *surfaceClientLaunch) ResumeDetails(ctx context.Context, viewer *frontend.Viewer, key frontend.RatingKey) (frontend.ClientResume, bool) {
	info, _, _, ok := s.app.clientResume(ctx, viewer, key)
	return info, ok
}

func (a *App) clientResume(ctx context.Context, viewer *frontend.Viewer, key frontend.RatingKey) (info frontend.ClientResume, itemRef, libraryKey string, ok bool) {
	if a.pluginsRT == nil || a.pluginsRT.launchResume == nil || viewer == nil || !key.IsPluginKey() {
		return info, "", "", false
	}
	item, _, err := a.pluginsRT.pluginitems.GetByKey(ctx, key)
	if err != nil {
		return info, "", "", false
	}
	ref, _, libraryID, err := a.launchItem(ctx, viewer.ID, item.Ref.String())
	if err != nil {
		return info, "", "", false
	}
	lib, err := a.libraries.Get(ctx, libraryID)
	if err != nil {
		return info, "", "", false
	}
	saved, width, height, ok := a.pluginsRT.launchResume.Metadata(viewer.ID, ref.String(), lib.Key)
	if !ok {
		return info, "", "", false
	}
	info.SavedAt, info.DeviceName = saved.SavedAt, saved.DeviceName
	if width > 0 && height > 0 {
		info.Thumbnail = frontend.Image{
			Kind: frontend.ImageResume, Path: "client-resume:" + saved.Generation,
			Tag: saved.Generation, Width: width, Height: height,
		}
	}
	return info, ref.String(), lib.Key, true
}

func (s *surfaceClientLaunch) ResumeRevision() uint64 { return s.Resume.Revision() }

func (s *surfaceClientLaunch) RecentResumeTitles(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, limit int) []frontend.Title {
	if viewer == nil || limit <= 0 {
		return nil
	}
	activities, err := s.app.recentPluginActivity(ctx, viewer.ID, "")
	if err != nil {
		return nil
	}
	titles := make([]frontend.Title, 0, min(len(activities), limit))
	for _, activity := range activities {
		_, item, _, err := s.app.launchItem(ctx, viewer.ID, activity.ref.String())
		if err != nil {
			continue
		}
		detail, err := s.experience.Item(ctx, frontend.ItemRequest{Viewer: viewer, Device: device, Key: item.Key})
		if err == nil && detail.Title.KindLaunchable {
			titles = append(titles, detail.Title)
			if len(titles) == limit {
				break
			}
		}
	}
	return titles
}

func (s *surfaceClientLaunch) AuthorizeResumeArtwork(ctx context.Context, viewer *frontend.Viewer, key frontend.RatingKey, image frontend.Image) error {
	info, _, _, ok := s.app.clientResume(ctx, viewer, key)
	if !ok || image.Kind != frontend.ImageResume || !frontend.SameImage(info.Thumbnail, image) {
		return core.ErrNotFound
	}
	if _, err := s.experience.Item(ctx, frontend.ItemRequest{Viewer: viewer, Key: key}); err != nil {
		return err
	}
	return nil
}

func (s *surfaceClientLaunch) ReadResumeArtwork(ctx context.Context, viewer *frontend.Viewer, key frontend.RatingKey, image frontend.Image) ([]byte, error) {
	info, itemRef, lib, ok := s.app.clientResume(ctx, viewer, key)
	if !ok || image.Kind != frontend.ImageResume || !frontend.SameImage(info.Thumbnail, image) {
		return nil, core.ErrNotFound
	}
	return s.Resume.Thumbnail(viewer.ID, itemRef, lib, image.Tag)
}
