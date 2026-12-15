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
	info, ok = a.readClientResume(viewer.ID, ref, lib.Key)
	return info, ref.String(), lib.Key, ok
}

func (a *App) readClientResume(viewerID int64, ref core.ItemRef, libraryKey string) (info frontend.ClientResume, ok bool) {
	saved, width, height, ok := a.pluginsRT.launchResume.Metadata(viewerID, ref.String(), libraryKey)
	if !ok {
		return info, false
	}
	info.SavedAt, info.DeviceName = saved.SavedAt, saved.DeviceName
	if width > 0 && height > 0 {
		info.Thumbnail = frontend.Image{
			Kind: frontend.ImageResume, Path: "client-resume:" + saved.Generation,
			Tag: saved.Generation, Width: width, Height: height,
		}
	}
	return info, true
}

type resumeArtworkPageKey struct{}

type resumeArtworkPage struct {
	viewerID int64
	images   map[frontend.RatingKey]frontend.Image
}

// PrepareResumePage checks each library and loads its kind once per page.
func (s *surfaceClientLaunch) PrepareResumePage(ctx context.Context, viewer *frontend.Viewer, keys []frontend.RatingKey) (context.Context, map[frontend.RatingKey]frontend.ClientResume) {
	a := s.app
	if a.pluginsRT == nil || a.pluginsRT.launchResume == nil || viewer == nil || len(keys) == 0 {
		return ctx, nil
	}
	viewer, err := a.users.PolicyUser(ctx, viewer.ID)
	if err != nil || viewer == nil {
		return ctx, nil
	}
	items, err := a.pluginsRT.pluginitems.GetByKeys(ctx, keys)
	if err != nil {
		return ctx, nil
	}
	type launchLibrary struct {
		key    string
		levels map[string]bool
	}
	libraries := make(map[core.LibraryID]launchLibrary)
	out := make(map[frontend.RatingKey]frontend.ClientResume)
	for key, entry := range items {
		item, id := entry.Item, entry.LibraryID
		if item.Unavailable != nil || !viewer.AllowsLibrary(id) {
			continue
		}
		access, checked := libraries[id]
		if !checked {
			lib, libErr := a.libraries.Get(ctx, id)
			rec, recErr := a.pluginsRT.mgr.Get(ctx, item.Ref.Plugin())
			if libErr == nil && recErr == nil && rec.Enabled && rec.Manifest.RuntimeKind() == "hosted" &&
				a.adapterLibraryVisible(ctx, item.Ref.Plugin(), lib) {
				if kind, err := a.pluginsRT.pluginitems.GetKindByLibrary(ctx, id); err == nil {
					access = launchLibrary{key: lib.Key, levels: make(map[string]bool)}
					for _, level := range kind.Decl.Levels {
						access.levels[level.Key] = level.Launchable
					}
				}
			}
			libraries[id] = access
		}
		if access.levels[item.Level] {
			if info, ok := a.readClientResume(viewer.ID, item.Ref, access.key); ok {
				out[key] = info
			}
		}
	}
	var thumbnails []frontend.RatingKey
	for _, key := range keys {
		if out[key].Thumbnail.Path != "" {
			thumbnails = append(thumbnails, key)
		}
	}
	if len(thumbnails) > 0 {
		page := resumeArtworkPage{viewerID: viewer.ID, images: make(map[frontend.RatingKey]frontend.Image)}
		if batch, ok := s.experience.(frontend.TitleBatchReader); ok {
			titles, _ := batch.BatchTitles(ctx, viewer, thumbnails)
			for _, title := range titles {
				page.images[title.Key] = out[title.Key].Thumbnail
			}
			ctx = context.WithValue(ctx, resumeArtworkPageKey{}, page)
		}
	}
	return ctx, out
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
	if page, ok := ctx.Value(resumeArtworkPageKey{}).(resumeArtworkPage); ok && viewer != nil && page.viewerID == viewer.ID {
		if authorized, found := page.images[key]; found && frontend.SameImage(authorized, image) {
			return nil
		}
		return core.ErrNotFound
	}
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
