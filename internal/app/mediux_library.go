package app

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/mediux"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	mediuxLibraryPageSize = 250
	mediuxSampleLimit     = 12
)

type mediuxLibraryScope struct {
	ID   core.LibraryID `json:"id"`
	Name string         `json:"name"`
	Type core.MediaType `json:"type"`
}

func mediuxLibraryEligible(lib core.Library) bool {
	return !lib.IsPluginBacked() && !lib.FolderOnly() && (lib.MediaType == "" || lib.MediaType == core.TypeMovie || lib.MediaType == core.TypeShow) &&
		(lib.Source == core.LibraryBuiltin || lib.Source == core.LibraryCatalog || lib.Source == core.LibraryCollection && lib.CollectionID > 0)
}

func (m *ownerMediUX) MediUXLibraryList(ctx context.Context, owner int64) (any, error) {
	libraries, err := m.app.libraries.List(ctx)
	if err != nil {
		return nil, err
	}
	scopes := []mediuxLibraryScope{}
	for _, lib := range libraries {
		if mediuxLibraryEligible(lib) {
			scopes = append(scopes, mediuxLibraryScope{lib.ID, lib.Name, lib.MediaType})
		}
	}
	jobs, err := m.app.artwork.ListMediUXLibraries(ctx, owner)
	return map[string]any{"libraries": scopes, "jobs": jobs, "enabled": !m.app.cfg.Read().MediUX.Disabled}, err
}

func (m *ownerMediUX) MediUXLibraryStart(ctx context.Context, owner int64, opts mediux.LibraryOptions) (any, error) {
	if opts.LibraryID < 0 || len(opts.Creators) > 20 || len(opts.Language) > 24 || len(opts.Slots) == 0 || len(opts.Slots) > 4 {
		return nil, mediux.ErrInput
	}
	for _, slot := range opts.Slots {
		switch slot {
		case mediux.Poster, mediux.Backdrop, mediux.SeasonPoster, mediux.TitleCard:
		default:
			return nil, mediux.ErrInput
		}
	}
	for i, creator := range opts.Creators {
		opts.Creators[i] = strings.ToLower(strings.TrimSpace(creator))
		if len(opts.Creators[i]) == 0 || len(opts.Creators[i]) > 100 {
			return nil, mediux.ErrInput
		}
	}
	opts.Language = strings.ToLower(strings.TrimSpace(opts.Language))
	var library string
	if opts.LibraryID != 0 {
		lib, err := m.app.libraries.Get(ctx, opts.LibraryID)
		if err != nil {
			return nil, err
		}
		if !mediuxLibraryEligible(lib) {
			return nil, mediux.ErrInput
		}
		opts.Type, library = lib.MediaType, lib.Name
	}
	media := opts.Type
	switch media {
	case "":
		if opts.LibraryID == 0 {
			return nil, mediux.ErrInput
		}
		media = core.TypeMovie
	case core.TypeMovie, core.TypeShow:
	default:
		return nil, mediux.ErrInput
	}
	if opts.Type == core.TypeMovie && !mediuxLibraryIncludesMovies(opts) {
		return nil, mediux.ErrInput
	}
	now := time.Now()
	return m.app.artwork.CreateMediUXLibrary(ctx, owner, artworkservice.MediUXLibraryJob{
		Options: opts, Library: library, Phase: "previewing", Media: media, Next: now.Unix(),
		Until: now.Unix() - 1, Samples: []artworkservice.MediUXLibrarySample{},
	})
}

func (m *ownerMediUX) MediUXLibraryUpdate(ctx context.Context, owner int64, id, action string, excluded []string) (any, error) {
	art := m.app.artwork
	for {
		job, err := art.ReadMediUXLibrary(ctx, owner, id)
		if err != nil {
			return nil, err
		}
		now := time.Now().Unix()
		switch action {
		case "apply":
			if art.OwnerEnabled != nil && !art.OwnerEnabled() {
				return nil, core.ErrNotAvailable
			}
			if m.app.cfg.Read().MediUX.Disabled {
				return nil, admin.ErrMediUXDisabled
			}
			if job.Phase == "applying" || job.Phase == "active" || job.Phase == "adding" {
				return job, nil
			}
			if job.Phase != "ready" || job.Eligible == 0 {
				return nil, mediuxLibraryTransitionError()
			}
			valid := make(map[string]bool, len(job.Samples))
			for _, sample := range job.Samples {
				valid[sample.Key] = true
			}
			for _, key := range excluded {
				if !valid[key] {
					return nil, mediux.ErrInput
				}
				delete(valid, key)
			}
			job.Total = job.Eligible - len(excluded)
			if job.Total <= 0 {
				return nil, mediux.ErrInput
			}
			job.Excluded = excluded
			job.Phase, job.Next, job.Cursor, job.Started = "applying", now, 0, true
			job.Media = mediuxLibraryFirstType(job.Options.Type)
		case "stop":
			if job.Phase == "stopped" {
				return job, nil
			}
			if job.Phase == "reverting" || job.Phase == "reverted" {
				return nil, mediuxLibraryTransitionError()
			}
			job.Phase, job.Next = "stopped", 0
		case "revert":
			if job.Phase == "reverting" || job.Phase == "reverted" {
				return job, nil
			}
			job.Phase, job.Next = "reverting", now
		default:
			return nil, mediux.ErrInput
		}
		job.Waiting = false
		if action == "apply" {
			err = art.StartMediUXLibraryApply(ctx, owner, &job)
		} else {
			err = art.SaveMediUXLibrary(ctx, owner, &job)
		}
		if errors.Is(err, artworkservice.ErrMediUXLibraryActive) {
			return nil, mediuxLibraryTransitionError()
		}
		if !errors.Is(err, artworkservice.ErrMediUXChanged) {
			return job, err
		}
	}
}

func mediuxLibraryIncludesMovies(opts mediux.LibraryOptions) bool {
	return slices.Contains(opts.Slots, mediux.Poster) || slices.Contains(opts.Slots, mediux.Backdrop)
}

func mediuxLibraryTransitionError() error {
	return admin.MediUXHTTPError{Status: 409, Code: "job_changed", Message: "The MediUX library job has changed. Refresh and try again."}
}

func mediuxLibraryFirstType(media core.MediaType) core.MediaType {
	if media == "" {
		return core.TypeMovie
	}
	return media
}

func (m *ownerMediUX) MediUXLibraryLanguages(ctx context.Context) (any, error) {
	codes, err := m.client.LanguageCodes(ctx)
	return map[string]any{"languages": codes}, err
}

func (m *ownerMediUX) MediUXLibraryImage(ctx context.Context, owner int64, id, key string, placeholder bool) ([]byte, string, error) {
	job, err := m.app.artwork.ReadMediUXLibrary(ctx, owner, id)
	if err != nil {
		return nil, "", err
	}
	for _, sample := range job.Samples {
		if sample.Key != key {
			continue
		}
		if !placeholder {
			return m.fetchMediuxThumbnail(ctx, sample.Image)
		}
		return m.fetchMediuxPlaceholder(ctx, sample.Image)
	}
	return nil, "", core.ErrNotFound
}

func (m *ownerMediUX) runMediUXLibraries(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	ctx = store.WithBackgroundDB(ctx)
	pace := func(ctx context.Context) error {
		timer := time.NewTimer(250 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		m.workMediUXLibrary(ctx, pace)
		timer.Reset(3 * time.Second)
	}
}

func (m *ownerMediUX) workMediUXLibrary(ctx context.Context, pace func(context.Context) error) {
	art := m.app.artwork
	work, err := art.DueMediUXLibrary(ctx)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, core.ErrNotFound) {
			m.app.log.Warn("Could not read MediUX library job", "error", err)
		}
		return
	}
	job, err := art.ReadMediUXLibrary(ctx, work.Owner, work.ID)
	if err != nil {
		return
	}
	user, err := m.app.users.User(ctx, work.Owner)
	if err == nil && !user.IsOwner {
		err = core.ErrNotFound
	}
	if err != nil {
		if !errors.Is(err, core.ErrNotFound) {
			m.app.log.Warn("Could not read owner of MediUX library job", "job", job.ID, "error", err)
			return
		}
		job.Phase, job.Next = "failed", 0
		_ = art.SaveMediUXLibrary(ctx, work.Owner, &job)
		return
	}
	switch {
	case job.Phase == "reverting":
		err = m.revertMediUXLibrary(ctx, work.Owner, &job)
	case job.Started && art.OwnerEnabled != nil && !art.OwnerEnabled():
		err = core.ErrNotAvailable
	default:
		var finish func()
		var remote context.Context
		remote, finish, err = m.BeginRemote(ctx)
		if err == nil {
			err = m.scanMediUXLibrary(remote, pace, work.Owner, &job)
			if errors.Is(context.Cause(remote), admin.ErrMediUXDisabled) {
				err = admin.ErrMediUXDisabled
			}
			finish()
		}
	}
	if err == nil || ctx.Err() != nil || errors.Is(err, artworkservice.ErrMediUXChanged) {
		return
	}
	current, readErr := art.ReadMediUXLibrary(ctx, work.Owner, work.ID)
	if readErr != nil || !current.SameCheckpoint(job) {
		return
	}
	job = current
	if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrUnsupported) {
		job.Phase, job.Next, job.Waiting = "failed", 0, false
	} else {
		job.Next, job.Waiting = max(time.Now().Add(time.Minute).Unix(), m.client.RetryAt().Unix()), true
	}
	if saveErr := art.SaveMediUXLibrary(ctx, work.Owner, &job); saveErr != nil && !errors.Is(saveErr, artworkservice.ErrMediUXChanged) {
		m.app.log.Warn("Could not save MediUX library job", "job", job.ID, "error", saveErr)
	}
	if !errors.Is(err, admin.ErrMediUXDisabled) {
		m.app.log.Warn("MediUX library job paused", "job", job.ID, "error", err)
	}
}

func (m *ownerMediUX) scanMediUXLibrary(ctx context.Context, pace func(context.Context) error, owner int64, job *artworkservice.MediUXLibraryJob) error {
	art := m.app.artwork
	writer, flush := m.mediuxLibraryWriter(ctx)
	defer flush()
	if job.Phase == "active" {
		job.Phase, job.Media = "adding", mediuxLibraryFirstType(job.Options.Type)
		job.Until = time.Now().Add(-time.Minute).Unix()
		if job.Until <= job.Through {
			return m.finishMediUXLibrary(ctx, owner, job)
		}
		if err := art.SaveMediUXLibrary(ctx, owner, job); err != nil {
			return err
		}
	}
	job.Waiting = false
	trackMembers := job.Options.LibraryID != 0 && job.Phase != "previewing"
	ctx = core.WithSearchLocalOnly(core.WithCatalogViewer(ctx, artworkOwner(owner)))
	var index *mediux.TitleIndex
	var filter core.Filter
	for {
		if filter.Type != job.Media {
			filter = core.Filter{Type: job.Media, LocalOnly: true, EtherAddedTo: job.Until}
			if job.Phase == "adding" {
				if trackMembers {
					filter.EtherAddedTo = 0
				} else {
					filter.EtherAddedFrom = job.Through + 1
				}
			}
			if job.Options.LibraryID != 0 {
				library, err := m.app.libraries.Get(ctx, job.Options.LibraryID)
				if err != nil {
					return err
				}
				if !mediuxLibraryEligible(library) || library.MediaType != job.Options.Type {
					return core.ErrUnsupported
				}
				if m.app.frontends == nil || m.app.frontends.designerExperience == nil {
					return core.ErrNotAvailable
				}
				id := strconv.FormatInt(int64(job.Options.LibraryID), 10)
				filter, _, err = m.app.frontends.designerExperience.LibraryBrowseFilter(ctx, nil, id, filter)
				filter.Type = job.Media
				if err != nil {
					return err
				}
			}
			index = nil
		}
		// Keep each request memo within its page so it cannot retain a library.
		pageCtx := reqmemo.With(ctx)
		page, err := m.app.catalog.Browse(pageCtx, core.BrowseQuery{
			Filter: filter, Sort: core.SortKey, Limit: mediuxLibraryPageSize, AfterKey: job.Cursor, NoTotal: true,
			ListRows: &core.ListRows{OmitCredits: true, OmitAddedTime: true},
		})
		if err != nil {
			return err
		}
		var seen map[core.RatingKey]bool
		var checkpoint []int64
		if trackMembers {
			keys := make([]int64, 0, len(page.Items))
			for _, title := range page.Items {
				keys = append(keys, int64(title.Key))
			}
			seen, err = art.MediUXLibrarySeen(ctx, job.ID, keys)
			if err != nil {
				return err
			}
			checkpoint = keys[:0]
		}
		includeMedia := job.Media != core.TypeMovie || mediuxLibraryIncludesMovies(job.Options)
		for _, title := range page.Items {
			if title.Key <= job.Cursor {
				return core.ErrUnsupported
			}
			if seen[title.Key] {
				job.Cursor = title.Key
				continue
			}
			kind := mediux.Kind(job.Media)
			hasSet := false
			if title.IDs.TMDB > 0 && !title.Adult {
				if index == nil {
					index, err = m.client.TitleIndex(ctx, kind)
					if err != nil {
						return err
					}
				}
				hasSet, err = index.HasSet(ctx, title.IDs.TMDB)
				if err != nil {
					return err
				}
			}
			if hasSet && includeMedia {
				if err := m.handleMediUXLibraryMatch(ctx, writer, pace, owner, job, title); err != nil {
					return err
				}
			}
			job.Cursor = title.Key
			switch job.Phase {
			case "previewing":
				job.Scanned++
				if hasSet {
					job.WithSets++
				}
			case "applying", "adding":
				job.Processed++
			}
			if trackMembers {
				checkpoint = append(checkpoint, int64(title.Key))
			}
			if hasSet && includeMedia && job.Phase != "previewing" {
				if err := art.CheckpointMediUXLibrary(ctx, owner, job, checkpoint); err != nil {
					return err
				}
				checkpoint = checkpoint[:0]
			}
		}
		if err := art.CheckpointMediUXLibrary(ctx, owner, job, checkpoint); err != nil {
			return err
		}
		if len(page.Items) < mediuxLibraryPageSize {
			if job.Options.Type == "" && job.Media == core.TypeMovie {
				job.Media, job.Cursor = core.TypeShow, 0
			} else {
				return m.finishMediUXLibrary(ctx, owner, job)
			}
		}
	}
}

func (m *ownerMediUX) finishMediUXLibrary(ctx context.Context, owner int64, job *artworkservice.MediUXLibraryJob) error {
	job.Cursor, job.Next = 0, 0
	switch job.Phase {
	case "previewing":
		job.Phase = "ready"
	case "applying", "adding":
		job.Phase, job.Through = "active", max(job.Through, job.Until)
		job.Next = time.Now().Add(5*time.Minute + time.Duration(time.Now().UnixNano()%int64(time.Minute))).Unix()
	}
	return m.app.artwork.SaveMediUXLibrary(ctx, owner, job)
}

func (m *ownerMediUX) handleMediUXLibraryMatch(ctx context.Context, art artworkservice.Source, pace func(context.Context) error, owner int64, job *artworkservice.MediUXLibraryJob, title core.Title) error {
	preview := job.Phase == "previewing"
	if !preview && slices.Contains(job.Excluded, title.Key.String()) {
		return nil
	}
	current, err := art.ReadMediUXLibrary(ctx, owner, job.ID)
	if err != nil {
		return err
	}
	if !current.SameCheckpoint(*job) {
		return artworkservice.ErrMediUXChanged
	}
	applicationID := artworkservice.MediUXLibraryChild(job.ID, title.Key)
	if !preview {
		if _, err := art.RetryMediUXApplication(ctx, owner, applicationID, job.ID); err == nil {
			job.Applied++
			if job.Phase == "applying" {
				job.InitiallyApplied++
				job.Done++
			}
			return nil
		} else if !errors.Is(err, core.ErrNotFound) {
			return err
		}
	}
	protected, err := art.MediUXLibraryProtected(ctx, title.Key)
	if err != nil {
		return err
	}
	if protected || art.MediUXLibraryHasOwnerFile(frontend.WithArtworkTitle(ctx, &title), title.Key, "poster", "backdrop", "logo") {
		if !preview {
			job.Skipped++
		}
		return nil
	}
	if preview {
		job.Eligible++
		if len(job.Samples) >= mediuxSampleLimit {
			return nil
		}
	} else if job.Phase == "applying" {
		job.Done++
	}
	kind := mediux.Kind(title.Type)
	var ref mediux.Ref
	for _, sample := range job.Samples {
		if sample.Key == title.Key.String() {
			ref = sample.Set
			break
		}
	}
	if ref.ID == 0 {
		if err := pace(ctx); err != nil {
			return err
		}
		headers, err := m.client.List(ctx, kind, title.IDs.TMDB)
		if err != nil && !errors.Is(err, mediux.ErrNotFound) {
			return err
		}
		for _, candidate := range headers {
			creator := candidate.Creator.Username
			if creator != "" && len(job.Creators) < 100 && !slices.Contains(job.Creators, creator) {
				job.Creators = append(job.Creators, creator)
			}
		}
		header, ok := pickMediUXLibrarySet(headers, job.Options.Creators, job.Options.Language)
		if !ok {
			if preview {
				job.Eligible--
			} else {
				job.Skipped++
			}
			return nil
		}
		ref = mediux.Ref{Kind: kind, ID: header.ID}
	}
	if err := pace(ctx); err != nil {
		return err
	}
	set, err := m.client.Set(ctx, ref)
	if errors.Is(err, mediux.ErrNotFound) || errors.Is(err, mediux.ErrLimit) {
		if preview {
			job.Eligible--
		} else {
			job.Skipped++
		}
		return nil
	}
	if err != nil {
		return err
	}
	if set.Creator.Username == "" {
		if preview {
			job.Eligible--
		} else {
			job.Skipped++
		}
		return nil
	}
	assets, err := m.resolve(ctx, owner, title.Key, set)
	if errors.Is(err, core.ErrNotFound) {
		if preview {
			job.Eligible--
		} else {
			job.Skipped++
		}
		return nil
	}
	if err != nil {
		return err
	}
	assets = slices.DeleteFunc(assets, func(asset artworkservice.MediUXPreviewAsset) bool {
		return asset.Block != "" || !slices.Contains(job.Options.Slots, asset.Source.Kind)
	})
	if slices.ContainsFunc(assets, func(asset artworkservice.MediUXPreviewAsset) bool {
		return art.MediUXLibraryHasOwnerFile(ctx, asset.Key, artworkSlot(asset.Source.Kind))
	}) || len(assets) == 0 {
		if preview {
			job.Eligible--
		} else {
			job.Skipped++
		}
		return nil
	}
	if preview {
		image := assets[0].Source
		job.Samples = append(job.Samples, artworkservice.MediUXLibrarySample{
			Key: title.Key.String(), Title: title.Title, Creator: set.Creator.Username, Set: ref, Image: image.Art, Kind: image.Kind,
		})
		return nil
	}
	// A long series can have hundreds of images. Check the durable stop
	// state between transfers even if the request landed on another node.
	var checked time.Time
	images, err := m.downloadArtwork(ctx, assets, 1, func(ctx context.Context) error {
		if time.Since(checked) < time.Second {
			return nil
		}
		current, err := art.ReadMediUXLibrary(ctx, owner, job.ID)
		if err != nil {
			return err
		}
		if !current.SameCheckpoint(*job) {
			return artworkservice.ErrMediUXChanged
		}
		checked = time.Now()
		return nil
	})
	if errors.Is(err, mediux.ErrLimit) || errors.Is(err, mediux.ErrNotFound) || errors.Is(err, mediux.ErrImage) {
		job.Skipped++
		return nil
	}
	if err != nil {
		return err
	}
	_, _, err = art.ApplyMediUX(ctx, owner, artworkservice.MediUXPreview{
		ID: applicationID, LibraryBatch: job.ID, Set: set, Target: title.Key, Assets: assets,
	}, images, job.ID, false, false)
	switch {
	case err == nil:
		job.Applied++
		if job.Phase == "applying" {
			job.InitiallyApplied++
		}
	case errors.Is(err, artworkservice.ErrMediUXChanged), errors.Is(err, core.ErrUnsupported), errors.Is(err, core.ErrNotFound):
		job.Skipped++
		err = nil
	}
	return err
}

func pickMediUXLibrarySet(headers []mediux.Header, creators []string, lang string) (mediux.Header, bool) {
	rank := func(h mediux.Header) int {
		if index := slices.Index(creators, strings.ToLower(h.Creator.Username)); index >= 0 {
			return index
		}
		return len(creators)
	}
	preference := func(h mediux.Header) bool {
		return lang != "" && strings.EqualFold(h.Language, lang)
	}
	better := func(a, b mediux.Header) int {
		if byCreator := cmp.Compare(rank(b), rank(a)); byCreator != 0 {
			return byCreator
		}
		if preference(a) != preference(b) {
			if preference(a) {
				return 1
			}
			return -1
		}
		if byDownloads := cmp.Compare(a.DownloadCount, b.DownloadCount); byDownloads != 0 {
			return byDownloads
		}
		return cmp.Compare(b.ID, a.ID)
	}
	var selected mediux.Header
	for _, header := range headers {
		if header.ID > 0 && header.Creator.Username != "" && (selected.ID == 0 || better(header, selected) > 0) {
			selected = header
		}
	}
	return selected, selected.ID > 0
}

func (m *ownerMediUX) revertMediUXLibrary(ctx context.Context, owner int64, job *artworkservice.MediUXLibraryJob) error {
	art, flush := m.mediuxLibraryWriter(ctx)
	defer flush()
	for {
		id, err := art.NextMediUXLibraryChild(ctx, owner, job.ID, job.RevertCursor)
		if errors.Is(err, core.ErrNotFound) {
			if err := art.ClearMediUXLibrarySeen(ctx, job.ID); err != nil {
				return err
			}
			job.Phase, job.Next, job.Waiting = "reverted", 0, false
			return art.SaveMediUXLibrary(ctx, owner, job)
		}
		if err != nil {
			return err
		}
		application, _, conflicts, err := art.RevertMediUX(ctx, owner, id, nil)
		if err != nil {
			return err
		}
		for _, asset := range application.Assets {
			if asset.Status == "reverted" {
				job.Restored++
			}
		}
		if len(conflicts) > 0 {
			job.Preserved++
		}
		job.RevertCursor = id
		if err := art.SaveMediUXLibrary(ctx, owner, job); err != nil {
			return err
		}
	}
}

// Per-title commits keep the writer lock short. Coalesce catalogue generation
// changes so a large import cannot invalidate warm Home pages on each title.
func (m *ownerMediUX) mediuxLibraryWriter(ctx context.Context) (artworkservice.Source, func()) {
	source := *m.app.artwork
	source.ManualArtworkDB = store.WorkDB(ctx, source.ManualArtworkDB)
	invalidate := source.ManualArtworkChanged
	last := time.Now()
	dirty := false
	flush := func() {
		if dirty && invalidate != nil {
			invalidate()
			dirty = false
			last = time.Now()
		}
	}
	source.ManualArtworkChanged = func() {
		dirty = true
		if time.Since(last) >= 5*time.Second {
			flush()
		}
	}
	return source, flush
}
