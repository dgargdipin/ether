package service

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	_ "github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/mediux"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestMediUXSharedArtworkRestoreAndSync(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	show := core.ShowKey(74)
	season := core.SeasonKey(74, 0)
	episode := core.EpisodeKey(74, 0, 1)
	collection := core.CollectionKey(34)
	for _, v := range []struct {
		key core.RatingKey
		typ core.MediaType
		num int
	}{{show, core.TypeShow, 0}, {season, core.TypeSeason, 0}, {episode, core.TypeEpisode, 1}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,show_key,season,episode) VALUES(?,?,?,0,?)`, v.key, string(v.typ), show, v.num); err != nil {
			t.Fatal(err)
		}
	}
	owner := &core.Viewer{ID: 1, IsOwner: true}
	visibility := experience.Visibility{Policy: &artworkPolicy{viewer: owner}}
	cat := mediuxArtworkCatalog{db: db, storedArtwork: storedArtwork{
		show:    {Key: show, Type: core.TypeShow, Released: time.Unix(1, 0)},
		season:  {Key: season, Type: core.TypeSeason, ShowKey: show, Released: time.Unix(1, 0)},
		episode: {Key: episode, Type: core.TypeEpisode, ShowKey: show, StillPath: "/original.jpg", Released: time.Unix(1, 0)},
	}}
	left := Source{ManualArtworkDB: db, OwnerDir: t.TempDir(), Catalog: cat, Visibility: visibility}
	right := Source{ManualArtworkDB: db, OwnerDir: t.TempDir(), Catalog: cat, Visibility: visibility}
	const pngType = "image/png"
	original, selected, updated, newest := mediuxTestPNG(t, 10), mediuxTestPNG(t, 20), mediuxTestPNG(t, 30), mediuxTestPNG(t, 40)
	if err := left.Upload(ctx, frontend.ArtworkRequest{Viewer: owner, Item: episode}, frontend.ImageStill, original, pngType); err != nil {
		t.Fatal(err)
	}

	ref := mediux.Ref{Kind: mediux.Show, ID: 81}
	p := MediUXPreview{Set: mediux.Set{Ref: ref, Header: mediux.Header{Creator: mediux.Creator{Username: "set_artist"}}}, Target: show, Assets: []MediUXPreviewAsset{
		{ID: "specials", Key: season, Source: mediux.Asset{Kind: mediux.SeasonPoster, Set: ref, Art: mediux.Art{ID: "season-id"}}},
		{ID: "card", Key: episode, Source: mediux.Asset{Kind: mediux.TitleCard, Set: ref, Art: mediux.Art{ID: "episode-id"}, Creator: &mediux.Creator{Username: "card_artist"}}},
		{ID: "collection", Key: collection, Source: mediux.Asset{Kind: mediux.CollectionPoster, Set: ref, Art: mediux.Art{ID: "collection-id"}}},
	}}
	p.Assets = left.MediUXArtworkVersions(ctx, p.Assets)
	p, err := left.SaveMediUXPreview(ctx, owner.ID, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := right.LoadMediUXPreview(ctx, 2, p.ID); !errors.Is(err, ErrMediUXExpired) {
		t.Fatalf("wrong owner read a preview: %v", err)
	}
	p, err = right.LoadMediUXPreview(ctx, owner.ID, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	images := make([]MediUXImage, 0, 3)
	for _, asset := range p.Assets {
		images = append(images, MediUXImage{asset, selected, pngType})
	}
	app, conflicts, err := right.ApplyMediUX(ctx, owner.ID, p, images, "saved selection", true, true)
	if err != nil || len(conflicts) != 0 || len(app.Assets) != 3 {
		t.Fatalf("apply: %v, conflicts %v, assets %v", err, conflicts, app.Assets)
	}
	for _, key := range []core.RatingKey{show, season, episode, collection} {
		apps, err := right.ListMediUXApplications(ctx, owner.ID, key)
		if err != nil || len(apps) != 1 || apps[0].ID != app.ID {
			t.Fatalf("applications for %s: %v (%v)", key, apps, err)
		}
	}
	if !bytes.Equal(mediuxReadListed(t, left, owner, season, frontend.ImagePoster), selected) {
		t.Fatal("shared Specials poster was not delivered")
	}
	if !bytes.Equal(mediuxReadListed(t, left, owner, episode, frontend.ImageStill), selected) {
		t.Fatal("shared episode card was not delivered")
	}
	if data, _, err := left.ReadTitleOwnerArtwork(ctx, &core.Title{Key: collection}, frontend.ImagePoster); err != nil || !bytes.Equal(data, selected) {
		t.Fatalf("collection poster was not shared: %v", err)
	}
	if titled, skip := left.MediUXOverlayPolicy(ctx, episode, frontend.ImageStill); !titled || !skip {
		t.Fatalf("title layer policy: titled=%t skip=%t", titled, skip)
	}
	episodeSubject := &core.Title{Key: episode}
	cardCredit := left.MediuxAttribution(ctx, episodeSubject, frontend.ImageStill, selected)
	if cardCredit == nil || cardCredit.CreatorUsername != "card_artist" || cardCredit.SetID != "81" || cardCredit.Revision == "" {
		t.Fatalf("title card credit = %+v", cardCredit)
	}
	seasonCredit := left.MediuxAttribution(ctx, &core.Title{Key: season}, frontend.ImagePoster, selected)
	if seasonCredit == nil || seasonCredit.CreatorUsername != "set_artist" {
		t.Fatalf("old set header credit = %+v", seasonCredit)
	}
	collectionCredit := left.MediuxAttribution(ctx, &core.Title{Key: collection}, frontend.ImagePoster, selected)
	if collectionCredit == nil || collectionCredit.CreatorUsername != "set_artist" {
		t.Fatalf("collection credit = %+v", collectionCredit)
	}
	stale := left.MediuxAttribution(ctx, episodeSubject, frontend.ImageStill, original)
	if stale != nil {
		t.Fatalf("credits wrongly given to different bytes: %+v", stale)
	}
	previewAssets := left.MediUXArtworkVersions(ctx, []MediUXPreviewAsset{{Key: episode, Source: mediux.Asset{Kind: mediux.TitleCard}}})
	if credit := previewAssets[0].CurrentAttribution; credit == nil || *credit != *cardCredit {
		t.Fatalf("current preview credit = %+v", credit)
	}
	app, err = right.ReadMediUXApplication(ctx, owner.ID, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	var update MediUXImage
	for _, asset := range app.Assets {
		if asset.ID == "card" {
			asset.Source.Art.ID = "episode-updated"
			update = MediUXImage{asset.MediUXPreviewAsset, updated, pngType}
		}
	}
	if _, count, conflicts, err := left.SyncMediUX(ctx, owner.ID, p.ID, mediux.Header{}, []MediUXImage{update}, true); err != nil || count != 1 || len(conflicts) != 0 {
		t.Fatalf("sync: count %d, conflicts %v, error %v", count, conflicts, err)
	}
	if !bytes.Equal(mediuxReadListed(t, right, owner, episode, frontend.ImageStill), updated) {
		t.Fatal("updated card was not delivered")
	}
	if _, count, _, err := right.RevertMediUX(ctx, owner.ID, p.ID, []string{"card"}); err != nil || count != 1 {
		t.Fatalf("restore card: count %d, error %v", count, err)
	}
	if !bytes.Equal(mediuxReadListed(t, left, owner, episode, frontend.ImageStill), original) {
		t.Fatal("restore must use the artwork chosen before the first apply")
	}
	if credit := left.MediuxAttribution(ctx, episodeSubject, frontend.ImageStill, original); credit != nil {
		t.Fatalf("restored upload was credited to Mediux: %+v", credit)
	}
	if err := left.Upload(ctx, frontend.ArtworkRequest{Viewer: owner, Item: season}, frontend.ImagePoster, newest, pngType); err != nil {
		t.Fatal(err)
	}
	app, count, conflicts, err := right.RevertMediUX(ctx, owner.ID, p.ID, nil)
	if err != nil || count != 1 || len(conflicts) != 1 || conflicts[0].AssetID != "specials" || app.AutoSync {
		t.Fatalf("restore rest: count %d, conflicts %v, autosync %t, error %v", count, conflicts, app.AutoSync, err)
	}
	if !bytes.Equal(mediuxReadListed(t, right, owner, season, frontend.ImagePoster), newest) {
		t.Fatal("restoring the set overwrote a newer owner choice")
	}
}

type mediuxArtworkCatalog struct {
	storedArtwork
	db *sql.DB
}

func (c mediuxArtworkCatalog) StoredTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	title, err := c.storedArtwork.StoredTitle(ctx, key)
	if err == nil {
		err = c.db.QueryRowContext(ctx, "SELECT manual_artwork FROM catalog_titles WHERE key=?", key).Scan(&title.ManualArtwork)
	}
	return title, err
}

func mediuxReadListed(t *testing.T, source Source, viewer *core.Viewer, key core.RatingKey, kind string) []byte {
	t.Helper()
	req := frontend.ArtworkRequest{Viewer: viewer, Item: key}
	ctx := frontend.WithArtworkKinds(t.Context(), map[string]bool{kind: true})
	images, _, err := source.List(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	for _, image := range images {
		if image.Kind == kind {
			data, _, err := source.Read(ctx, req, image, frontend.ArtworkTransform{})
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
	}
	t.Fatalf("missing %s for %s from %v", kind, key, images)
	return nil
}

func mediuxTestPNG(t *testing.T, red uint8) []byte {
	t.Helper()
	im := image.NewNRGBA(image.Rect(0, 0, 4, 6))
	im.SetNRGBA(0, 0, color.NRGBA{R: red, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, im); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestMediUXSyncRechecksRevertAfterStaging(t *testing.T) {
	left, right, owner, show, season, episode := mediuxTwoStores(t)
	ctx := t.Context()
	set := mediux.Ref{Kind: mediux.Show, ID: 80}
	seasonArt := mediuxTestAsset("season-zero", season, set, mediux.SeasonPoster)
	card := mediuxTestAsset("special-one", episode, set, mediux.TitleCard)
	data := mediuxTestPNG(t, 30)
	p, err := left.SaveMediUXPreview(ctx, owner.ID, MediUXPreview{Set: mediux.Set{Ref: set}, Target: show})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := left.ApplyMediUX(ctx, owner.ID, p, []MediUXImage{{seasonArt, data, "image/png"}, {card, data, "image/png"}}, "both", true, true); err != nil {
		t.Fatal(err)
	}
	before, err := left.ReadMediUXApplication(ctx, owner.ID, p.ID)
	if err != nil {
		t.Fatal(err)
	}

	newSeason := mediuxTestAsset("season-one", core.SeasonKey(74, 1), set, mediux.SeasonPoster)
	newCard := mediuxTestAsset("special-two", core.EpisodeKey(74, 0, 2), set, mediux.TitleCard)
	staged := []MediUXImage{{newSeason, data, "image/png"}, {newCard, data, "image/png"}}
	for _, asset := range before.Assets {
		if asset.ID == card.ID {
			asset.Source.Art.ID = "updated"
			staged = append(staged, MediUXImage{asset.MediUXPreviewAsset, data, "image/png"})
		}
	}

	// The second node commits while the first node's sync is between its
	// read of the selection and the write of the already downloaded assets.
	if _, n, _, err := right.RevertMediUX(ctx, owner.ID, p.ID, []string{card.ID}); err != nil || n != 1 {
		t.Fatalf("selective restore: count=%d error=%v", n, err)
	}
	_, n, conflicts, err := left.SyncMediUX(ctx, owner.ID, p.ID, mediux.Header{}, staged, false)
	if err != nil || n != 1 || len(conflicts) != 2 || conflicts[0].AssetID != newCard.ID || conflicts[1].AssetID != card.ID {
		t.Fatalf("sync after selective restore: count=%d conflicts=%+v error=%v", n, conflicts, err)
	}
	if stamp := right.manualArtworkStamp(ctx, newCard.Key, frontend.ImageStill); stamp != "" {
		t.Fatalf("reverted category selected a new card: %q", stamp)
	}
	if restored, n, _, err := right.RevertMediUX(ctx, owner.ID, p.ID, nil); err != nil || n != 2 || restored.SyncAvailable() {
		t.Fatalf("full restore: count=%d available=%t error=%v", n, restored.SyncAvailable(), err)
	}
	for _, automatic := range []bool{true, false} {
		if _, _, _, err := left.SyncMediUX(ctx, owner.ID, p.ID, mediux.Header{}, staged, automatic); !errors.Is(err, core.ErrUnsupported) {
			t.Fatalf("sync revived a fully reverted application: automatic=%t error=%v", automatic, err)
		}
	}
}

func TestMediUXInitialExtractionAndSignedVersionsAcrossStores(t *testing.T) {
	left, right, owner, show, season, episode := mediuxTwoStores(t)
	ctx := t.Context()
	set := mediux.Ref{Kind: mediux.Show, ID: 80}
	collection := core.CollectionKey(81)
	assets := []MediUXPreviewAsset{
		mediuxTestAsset("show", show, set, mediux.Poster),
		mediuxTestAsset("specials", season, set, mediux.SeasonPoster),
		mediuxTestAsset("episode", episode, set, mediux.TitleCard),
		mediuxTestAsset("collection", collection, set, mediux.CollectionPoster),
	}
	selected, extracted := mediuxTestPNG(t, 170), mediuxTestPNG(t, 220)
	images := make([]MediUXImage, 0, len(assets))
	for _, asset := range assets {
		images = append(images, MediUXImage{asset, selected, "image/png"})
	}
	p, err := left.SaveMediUXPreview(ctx, owner.ID, MediUXPreview{Set: mediux.Set{Ref: set}, Assets: assets})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := left.ApplyMediUX(ctx, owner.ID, p, images, "all", true, true); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/catalog/title/"+episode.String()+"/manual-artwork/still?initial=1", bytes.NewReader(extracted))
	if err := right.UploadManualArtwork(httptest.NewRecorder(), r, owner, episode, frontend.ImageStill); err != nil {
		t.Fatal(err)
	}
	if got := mediuxReadListed(t, left, owner, episode, frontend.ImageStill); !bytes.Equal(got, selected) {
		t.Fatal("initial extraction replaced selected artwork")
	}
	right.LandscapeThumb = true
	if got := mediuxReadListed(t, right, owner, episode, frontend.ImageThumb); !bytes.Equal(got, selected) {
		t.Fatal("landscape thumb used a different episode still")
	}
	titleVersions := func() []string {
		var versions []string
		for _, slot := range []ownerArtworkSlot{{show, frontend.ImagePoster}, {season, frontend.ImagePoster}, {episode, frontend.ImageStill}} {
			title, err := right.Catalog.StoredTitle(ctx, slot.key)
			if err != nil {
				t.Fatal(err)
			}
			versions = append(versions, right.OwnerArtworkVersionContext(ctx, title, slot.kind))
		}
		return versions
	}
	before := titleVersions()
	collectionBefore := right.OwnerCollectionArtworkVersion(ctx, collection, frontend.ImagePoster)
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(collectionBefore) {
		t.Fatalf("non-opaque collection stamp: %q", collectionBefore)
	}
	thumb := mediuxListedImage(t, right, owner, episode, frontend.ImageThumb)
	still := mediuxListedImage(t, right, owner, episode, frontend.ImageStill)
	skip := false
	if _, err := left.UpdateMediUX(ctx, owner.ID, p.ID, nil, &skip); err != nil {
		t.Fatal(err)
	}
	after := titleVersions()
	for i, stamp := range before {
		if stamp == "" || after[i] == "" || stamp == after[i] {
			t.Fatalf("toggle did not change the artwork version: %v -> %v", before, after)
		}
	}
	if thumb.Tag == mediuxListedImage(t, right, owner, episode, frontend.ImageThumb).Tag ||
		still.Tag == mediuxListedImage(t, right, owner, episode, frontend.ImageStill).Tag ||
		collectionBefore == right.OwnerCollectionArtworkVersion(ctx, collection, frontend.ImagePoster) {
		t.Fatal("a signed image retained its old version after the overlay toggle")
	}
	if _, count, _, err := right.RevertMediUX(ctx, owner.ID, p.ID, []string{"episode"}); err != nil || count != 1 {
		t.Fatalf("restore: count=%d error=%v", count, err)
	}
	if got := mediuxReadListed(t, left, owner, episode, frontend.ImageStill); !bytes.Equal(got, extracted) {
		t.Fatal("restore did not surface the initial extraction")
	}
}

func mediuxTestAsset(id string, key core.RatingKey, set mediux.Ref, kind mediux.AssetKind) MediUXPreviewAsset {
	return MediUXPreviewAsset{ID: id, Key: key, Source: mediux.Asset{Set: set, Kind: kind,
		Target: mediux.Target{Kind: mediux.Show, Provider: "tmdb", ProviderID: 74}, Art: mediux.Art{ID: id}}}
}

func mediuxTwoStores(t *testing.T) (Source, Source, *core.Viewer, core.RatingKey, core.RatingKey, core.RatingKey) {
	t.Helper()
	db := store.OpenTest(t)
	show, season, episode := core.ShowKey(74), core.SeasonKey(74, 0), core.EpisodeKey(74, 0, 1)
	titles := storedArtwork{
		show:                      {Key: show, Type: core.TypeShow},
		season:                    {Key: season, Type: core.TypeSeason, ShowKey: show},
		episode:                   {Key: episode, Type: core.TypeEpisode, ShowKey: show, ManualType: "episode", Episode: 1},
		core.SeasonKey(74, 1):     {Key: core.SeasonKey(74, 1), Type: core.TypeSeason, ShowKey: show, Season: 1},
		core.EpisodeKey(74, 0, 2): {Key: core.EpisodeKey(74, 0, 2), Type: core.TypeEpisode, ShowKey: show, Episode: 2},
	}
	for key, title := range titles {
		title.Released = time.Unix(1, 0)
		titles[key] = title
		if _, err := db.ExecContext(t.Context(), `INSERT INTO catalog_titles(key,type,show_key,season,episode) VALUES(?,?,?,?,?)`,
			key, string(title.Type), title.ShowKey, title.Season, title.Episode); err != nil {
			t.Fatal(err)
		}
	}
	owner := &core.Viewer{ID: 1, IsOwner: true}
	catalog := mediuxArtworkCatalog{db: db, storedArtwork: titles}
	visibility := experience.Visibility{Policy: &artworkPolicy{viewer: owner}}
	return Source{ManualArtworkDB: db, OwnerDir: t.TempDir(), Catalog: catalog, Visibility: visibility},
		Source{ManualArtworkDB: db, OwnerDir: t.TempDir(), Catalog: catalog, Visibility: visibility},
		owner, show, season, episode
}

func mediuxListedImage(t *testing.T, source Source, owner *core.Viewer, key core.RatingKey, kind string) frontend.Image {
	t.Helper()
	ctx := frontend.WithArtworkKinds(t.Context(), map[string]bool{kind: true})
	images, _, err := source.List(ctx, frontend.ArtworkRequest{Viewer: owner, Item: key})
	if err != nil {
		t.Fatal(err)
	}
	for _, image := range images {
		if image.Kind == kind {
			return image
		}
	}
	t.Fatalf("missing %s for %s", kind, key)
	return frontend.Image{}
}

func TestMediUXSelectiveRestoreClosesApplicationWithNoAppliedAssets(t *testing.T) {
	for _, tc := range []struct {
		name       string
		editCard   bool
		editSeason bool
	}{
		{name: "final asset restored"},
		{name: "only edited artwork remains", editCard: true},
		{name: "selected artwork was already edited", editCard: true, editSeason: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			left, right, owner, show, season, episode := mediuxTwoStores(t)
			ctx := t.Context()
			now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
			left.Now, right.Now = func() time.Time { return now }, func() time.Time { return now }
			set := mediux.Ref{Kind: mediux.Show, ID: 80}
			poster := mediuxTestAsset("specials-poster", season, set, mediux.SeasonPoster)
			card := mediuxTestAsset("special-card", episode, set, mediux.TitleCard)
			selected, uploaded := mediuxTestPNG(t, 30), mediuxTestPNG(t, 60)
			apply := func(ownerID int64, assets ...MediUXPreviewAsset) MediUXApplication {
				t.Helper()
				p, err := left.SaveMediUXPreview(ctx, ownerID, MediUXPreview{Set: mediux.Set{Ref: set}, Target: show, Assets: assets})
				if err != nil {
					t.Fatal(err)
				}
				var images []MediUXImage
				for _, asset := range p.Assets {
					images = append(images, MediUXImage{asset, selected, "image/png"})
				}
				app, _, err := left.ApplyMediUX(ctx, ownerID, p, images, "selection", true, true)
				if err != nil {
					t.Fatal(err)
				}
				return app
			}
			app := apply(owner.ID, poster, card)
			otherOwner := owner.ID + 1
			other := apply(otherOwner, mediuxTestAsset("next-poster", core.SeasonKey(74, 1), set, mediux.SeasonPoster))

			upload := func(asset MediUXPreviewAsset, kind string) {
				t.Helper()
				if err := left.Upload(ctx, frontend.ArtworkRequest{Viewer: owner, Item: asset.Key}, kind, uploaded, "image/png"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.editCard {
				upload(card, frontend.ImageStill)
			} else if partial, n, _, err := right.RevertMediUX(ctx, owner.ID, app.ID, []string{card.ID}); err != nil || n != 1 ||
				!partial.AutoSync || !partial.SyncAvailable() {
				t.Fatalf("restore with one applied asset left: count=%d auto=%t available=%t error=%v", n, partial.AutoSync, partial.SyncAvailable(), err)
			}
			if tc.editSeason {
				upload(poster, frontend.ImagePoster)
			}

			now = now.Add(13 * time.Hour)
			due, err := left.DueMediUX(ctx)
			if err != nil || len(due) != 2 {
				t.Fatalf("claim due work before closing: %v, %v", due, err)
			}
			enable := true
			if _, _, _, err := right.RevertMediUX(ctx, otherOwner, app.ID, []string{poster.ID}); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("another account could restore the application: %v", err)
			}
			closed, n, conflicts, err := right.RevertMediUX(ctx, owner.ID, app.ID, []string{poster.ID})
			wantCount, wantConflicts := 1, 0
			if tc.editSeason {
				wantCount, wantConflicts = 0, 1
			}
			if err != nil || n != wantCount || len(conflicts) != wantConflicts || !closed.Reverted || closed.AutoSync || closed.SyncAvailable() {
				t.Fatalf("selective close: count=%d conflicts=%+v reverted=%t auto=%t available=%t error=%v",
					n, conflicts, closed.Reverted, closed.AutoSync, closed.SyncAvailable(), err)
			}

			fresh, err := left.ReadMediUXApplication(ctx, owner.ID, app.ID)
			if err != nil || !fresh.Reverted || fresh.AutoSync || fresh.SyncAvailable() {
				t.Fatalf("closure was not persisted: %+v, %v", fresh, err)
			}
			for _, automatic := range []bool{false, true} {
				if _, _, _, err := left.SyncMediUX(ctx, owner.ID, app.ID, mediux.Header{}, nil, automatic); !errors.Is(err, core.ErrUnsupported) {
					t.Fatalf("sync ran after closure: automatic=%t error=%v", automatic, err)
				}
			}
			if _, err := left.UpdateMediUX(ctx, otherOwner, app.ID, &enable, nil); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("another account could patch the application: %v", err)
			}
			if _, err := left.UpdateMediUX(ctx, owner.ID, app.ID, &enable, nil); !errors.Is(err, core.ErrUnsupported) {
				t.Fatalf("settings could turn sync back on: %v", err)
			}
			skip := false
			if patched, err := left.UpdateMediUX(ctx, owner.ID, app.ID, nil, &skip); err != nil ||
				!patched.Reverted || patched.AutoSync || patched.SyncAvailable() {
				t.Fatalf("skip-only patch revived the application: %+v, %v", patched, err)
			}
			if tc.editCard && !bytes.Equal(mediuxReadListed(t, right, owner, episode, frontend.ImageStill), uploaded) {
				t.Fatal("closing the application changed the newer upload")
			}
			now = now.Add(2 * time.Hour)
			due, err = right.DueMediUX(ctx)
			if err != nil || len(due) != 1 || due[0] != (MediUXSyncJob{ID: other.ID, Owner: otherOwner}) {
				t.Fatalf("due work after closure: %v, %v", due, err)
			}
		})
	}
}

func TestMediUXLibraryChildPagesKeepBatchAndOwnerScope(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	source := Source{ManualArtworkDB: db}
	const owner int64 = 42
	const batch = "875fbf62959a40ef8f68e71801752636"
	first := MediUXLibraryChild(batch, 1000000000006100)
	last := MediUXLibraryChild(batch, 9223372036854775807)
	for _, row := range []struct {
		id        string
		owner     int64
		selection string
	}{
		{batch, owner, mediuxLibrarySelection},
		{first, owner, batch},
		{MediUXLibraryChild(batch, 1000000000006101), owner + 1, batch},
		{MediUXLibraryChild(batch, 1000000000006102), owner, "unrelated-selection"},
		{last, owner, batch},
		{MediUXLibraryChild("875fbf62959a40ef8f68e71801752637", 1000000000006100), owner, batch},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO artwork_mediux_application
			(id,owner,target,created,selection,payload) VALUES (?, ?, 1, 1, ?, '{}')`,
			row.id, row.owner, row.selection); err != nil {
			t.Fatal(err)
		}
	}
	cursor := ""
	for _, want := range []string{first, last} {
		id, err := source.NextMediUXLibraryChild(ctx, owner, batch, cursor)
		if err != nil || id != want {
			t.Fatalf("child after %q = %q, %v; want %q", cursor, id, err, want)
		}
		cursor = id
	}
	if id, err := source.NextMediUXLibraryChild(ctx, owner, batch, cursor); id != "" || !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("after final child returned %q, %v", id, err)
	}
}

func TestMediUXLibraryRevertContinuesAfterAnEpisodeIsRemoved(t *testing.T) {
	ctx := t.Context()
	source, _, owner, show, _, episode := mediuxTwoStores(t)
	set := mediux.Ref{Kind: mediux.Show, ID: 80}
	// An extracted still belongs to the catalogue, so it is eligible for
	// replacement and remains the previous image until the episode is removed.
	extracted := mediuxTestPNG(t, 55)
	if err := source.uploadSharedArtwork(ctx, episode, frontend.ImageStill,
		ownerArtworkRow{extracted, "image/png", source.ownerUploadStamp(extracted)}, true); err != nil {
		t.Fatal(err)
	}
	batch, err := source.CreateMediUXLibrary(ctx, owner.ID, MediUXLibraryJob{Phase: "applying"})
	if err != nil {
		t.Fatal(err)
	}
	assets := source.MediUXArtworkVersions(ctx, []MediUXPreviewAsset{
		mediuxTestAsset("a-card", episode, set, mediux.TitleCard),
		mediuxTestAsset("b-poster", show, set, mediux.Poster),
	})
	selected := mediuxTestPNG(t, 99)
	images := []MediUXImage{
		{Asset: assets[0], Data: selected, Type: "image/png"},
		{Asset: assets[1], Data: selected, Type: "image/png"},
	}
	id := MediUXLibraryChild(batch.ID, show)
	if _, _, err := source.ApplyMediUX(ctx, owner.ID, MediUXPreview{
		ID: id, LibraryBatch: batch.ID, Target: show, Set: mediux.Set{Ref: set}, Assets: assets,
	}, images, batch.ID, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ManualArtworkDB.ExecContext(ctx, `DELETE FROM catalog_titles WHERE key=?`, episode); err != nil {
		t.Fatal(err)
	}
	if app, n, conflicts, err := source.RevertMediUX(ctx, owner.ID, id, nil); err != nil || n != 2 || !app.Reverted || len(conflicts) != 0 {
		t.Fatalf("restore = %+v, %d, %v, %v", app, n, conflicts, err)
	}
	for _, asset := range assets {
		row, err := ownerRow(ctx, source.ManualArtworkDB, asset.Key, mediuxSlot(asset.Source.Kind))
		if err != nil || row.stamp != "" {
			t.Fatalf("unexpected applied art for %s: %q (%v)", asset.Key, row.stamp, err)
		}
	}
}
