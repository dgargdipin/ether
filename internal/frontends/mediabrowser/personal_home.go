// Personalized home rows are extra CollectionFolders on this engine.
// Jellyfin Web and jellyfin-androidtv turn each user view into a
// "Recently Added in {name}" / "Latest in {name}" shelf from /Items/Latest,
// in view order, with no client sort. Swiftfin, Findroid, Streamyfin and
// JellyCon open a view with SortBy=SortName; these folders still return rank
// order. Infuse on Jellyfin calls /Items/Latest per view after /UserViews.
// The Emby SDK sample browses /Items?ParentId. Native activity sections
// use Resume and NextUp instead of publishing duplicate folders.
package mediabrowser

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/jellyfinweb"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

const (
	personalRowFetch          = frontend.MaxPageRows
	recommendationCategoryMax = frontend.MaxPageRows
	playCreditCap             = 4096
	personalIdentityTTL       = 30 * time.Second
	personalConfigurationWait = 250 * time.Millisecond
)

// personalHandleDelay waits out a Swiftfin home burst (Latest per view, then
// Resume and Next Up) before minting row receipts. Issuing them on the shared
// shelf load writes one receipt per title and held the first Latest for seconds.
var personalHandleDelay = 750 * time.Millisecond

// The layout stamp invalidates cached folders across Home Designer edits.
type personalHomeConfig struct {
	layout string
}

func (i *instance) personalConfig() personalHomeConfig {
	if i.host.ProfileRowPages != nil {
		return personalHomeConfig{layout: i.host.ProfileRowPages.ViewerHomeLayoutStamp()}
	}
	return personalHomeConfig{}
}

func (i *instance) hasDesignerHome() bool {
	return i.personalConfig().layout != ""
}

func validatePersonalSettings(s frontend.Settings, jellyfin bool) error {
	for key := range s {
		switch key {
		case "port", "serverName", "discovery", "quickConnect", "publicViewerPicker":
		case "webTheme":
			if name, ok := s[key].(string); !jellyfin || !ok || !jellyfinweb.ValidTheme(name) {
				return fmt.Errorf("invalid %s", key)
			}
		case "customCss":
			if css, ok := s[key].(string); !jellyfin || !ok || len(css) > jellyfinweb.MaxCustomCSS {
				return fmt.Errorf("invalid %s", key)
			}
		default:
			return fmt.Errorf("unknown setting %s", key)
		}
	}
	return nil
}

// personalViewNumber is stable for one viewer and one row identity.
func personalViewNumber(viewerID int64, rowID string) int64 {
	sum := sha256.Sum256([]byte(strconv.FormatInt(viewerID, 10) + "\n" + rowID))
	n := int64(binary.BigEndian.Uint64(sum[:8]) & 0x3FFFFFFFFFFFFFFF)
	if n == 0 {
		n = 1
	}
	return n | ids.PersonalViewBit
}

type personalShelf struct {
	number    int64
	wireID    string
	name      string
	kind      string
	count     int
	placement frontend.Placement
	viewID    string
	row       frontend.Row
	titles    []frontend.Title
}

type personalIdentitySlot struct {
	at      time.Time
	gen     int64
	shelves []personalShelf
}

type personalLoad struct {
	done    chan struct{}
	shelves []personalShelf
}

type personalCredit struct {
	viewer    frontend.Viewer
	device    frontend.Device
	placement frontend.Placement
	viewID    string
	rowID     string
	row       frontend.Row
}

type personalIdentityCache struct {
	mu         sync.Mutex
	items      map[string]personalIdentitySlot
	saved      map[string][]personalShelf
	loaded     map[string]personalIdentitySlot
	loading    map[string]*personalLoad
	inflight   map[string]chan struct{}
	pending    []personalCredit
	issueTimer *time.Timer
	// saveSeq numbers each viewer's saved list, so a save deferred behind a
	// play start never overwrites a newer one.
	saveSeq map[string]uint64
}

// personalSaveDeferLimit bounds how long a background save of a viewer's
// library list waits for foreground play preparations to finish. After it
// the save runs anyway.
const personalSaveDeferLimit = 10 * time.Second

var personalWarmDevice = frontend.Device{ID: "ether-personal-home-web", Client: "Ether", Platform: "Web"}

type policyGeneration interface {
	PolicyGeneration(context.Context) (int64, error)
}

func (i *instance) policyGeneration(ctx context.Context) int64 {
	src, ok := i.host.Experience.(policyGeneration)
	if !ok || src == nil {
		return 0
	}
	gen, err := src.PolicyGeneration(ctx)
	if err != nil || gen < 0 {
		return 0
	}
	return gen
}

func personalCacheKey(protocol string, v *frontend.Viewer, dev frontend.Device, cfg personalHomeConfig) string {
	return fmt.Sprintf("%s\n%d\n%q\n%q\n%q\n%q\n%q\n%s", protocol, v.ID, dev.ID, dev.Language, dev.Product, dev.Platform, dev.DeviceName, personalConfigKey(cfg))
}

// personalShelves is the cached identity list. It never builds row items and
// never waits on a model. A request serves the last list for this device, or
// the last list saved for this viewer, and refreshes in
// the background.
func (i *instance) personalShelves(r *http.Request, v *frontend.Viewer) []personalShelf {
	return i.personalShelvesWithWait(r, v, 0)
}

func (i *instance) personalShelvesWithWait(r *http.Request, v *frontend.Viewer, wait time.Duration) []personalShelf {
	cfg := i.personalConfig()
	if v == nil || i.host.Experience == nil {
		return nil
	}
	dev := device(r)
	if dev.ID == "" {
		return nil
	}
	key := personalCacheKey(string(i.protocol), v, dev, cfg)
	gen := i.policyGeneration(r.Context())
	i.personal.mu.Lock()
	slot, ok := i.personal.items[key]
	saved := i.personal.saved[personalSavedKey(string(i.protocol), v.ID, cfg)]
	i.personal.mu.Unlock()
	fresh := ok && time.Since(slot.at) < personalIdentityTTL && slot.gen == gen
	if !fresh {
		done := i.warmPersonalIdentities(key, gen, cfg, v, dev)
		if wait > 0 && len(slot.shelves) == 0 && len(saved) == 0 {
			ctx, cancel := context.WithTimeout(r.Context(), wait)
			defer cancel()
			select {
			case <-done:
				i.personal.mu.Lock()
				slot, ok = i.personal.items[key]
				saved = i.personal.saved[personalSavedKey(string(i.protocol), v.ID, cfg)]
				i.personal.mu.Unlock()
			case <-ctx.Done():
			}
		}
	}
	if ok {
		return cloneShelves(slot.shelves)
	}
	if len(saved) > 0 {
		return cloneShelves(saved)
	}
	return nil
}

func (i *instance) warmPersonalIdentities(key string, gen int64, cfg personalHomeConfig, v *frontend.Viewer, dev frontend.Device) <-chan struct{} {
	viewer := *v
	i.personal.mu.Lock()
	if i.personal.inflight == nil {
		i.personal.inflight = map[string]chan struct{}{}
	}
	if done := i.personal.inflight[key]; done != nil {
		i.personal.mu.Unlock()
		return done
	}
	done := make(chan struct{})
	i.personal.inflight[key] = done
	i.personal.mu.Unlock()
	if !i.startBackground(func(parent context.Context) {
		var finish sync.Once
		finished := func() {
			finish.Do(func() {
				i.personal.mu.Lock()
				delete(i.personal.inflight, key)
				close(done)
				i.personal.mu.Unlock()
			})
		}
		defer finished()
		ctx, cancel := context.WithTimeout(parent, 15*time.Second)
		defer cancel()
		loaded := i.loadPersonalShelves(ctx, &viewer, dev)
		if loaded == nil {
			return
		}
		identities := make([]personalShelf, len(loaded))
		for n, shelf := range loaded {
			shelf.titles = nil
			shelf.row.Entries = nil
			shelf.row.Items = nil
			shelf.row.Handle = ""
			identities[n] = shelf
		}
		save := i.cachePersonalIdentities(key, gen, cfg, &viewer, identities)
		// Waiters need the list, not the disk copy: release them first.
		finished()
		if save != nil {
			i.savePersonalIdentitiesAfterPlays(parent, save)
		}
	}) {
		i.personal.mu.Lock()
		delete(i.personal.inflight, key)
		close(done)
		i.personal.mu.Unlock()
	}
	return done
}

func (i *instance) expirePersonalShelves(viewerID int64) {
	prefix := fmt.Sprintf("%s\n%d\n", i.protocol, viewerID)
	i.personal.mu.Lock()
	defer i.personal.mu.Unlock()
	for key, slot := range i.personal.items {
		if strings.HasPrefix(key, prefix) {
			slot.at = time.Time{}
			i.personal.items[key] = slot
		}
	}
	for key := range i.personal.loaded {
		if strings.HasPrefix(key, prefix) {
			delete(i.personal.loaded, key)
		}
	}
}

func cloneShelves(in []personalShelf) []personalShelf {
	out := make([]personalShelf, len(in))
	copy(out, in)
	return out
}

func cloneLoaded(in []personalShelf) []personalShelf {
	if in == nil {
		return nil
	}
	out := make([]personalShelf, len(in))
	for i, shelf := range in {
		shelf.titles = append([]frontend.Title(nil), shelf.titles...)
		out[i] = shelf
	}
	return out
}

func personalSavedKey(protocol string, viewerID int64, cfg personalHomeConfig) string {
	return fmt.Sprintf("%s\n%d\n%s", protocol, viewerID, personalConfigKey(cfg))
}

func personalConfigKey(cfg personalHomeConfig) string {
	return "designer-v3\n" + cfg.layout
}

type storedPersonalShelf struct {
	TitleMessage   *rowtext.Message    `json:"titleMessage,omitempty"`
	Purpose        frontend.RowPurpose `json:"purpose,omitempty"`
	RankedTop10    bool                `json:"rankedTop10,omitempty"`
	PreviewOnFocus bool                `json:"previewOnFocus,omitempty"`
	Number         int64               `json:"number"`
	WireID         string              `json:"wireID"`
	Name           string              `json:"name"`
	Kind           string              `json:"kind"`
	Count          int                 `json:"count"`
}

func encodeShelves(in []personalShelf) ([]byte, error) {
	out := make([]storedPersonalShelf, len(in))
	for i, shelf := range in {
		out[i] = storedPersonalShelf{TitleMessage: shelf.row.TitleMessage, Purpose: shelf.row.Purpose, PreviewOnFocus: shelf.row.PreviewOnFocus, RankedTop10: shelf.row.RankedTop10, Number: shelf.number, WireID: shelf.wireID, Name: shelf.name, Kind: shelf.kind, Count: shelf.count}
	}
	return json.Marshal(out)
}

func decodeShelves(body []byte) ([]personalShelf, error) {
	var stored []storedPersonalShelf
	if err := json.Unmarshal(body, &stored); err != nil {
		return nil, err
	}
	out := make([]personalShelf, 0, len(stored))
	for _, shelf := range stored {
		if shelf.WireID == "" || shelf.Name == "" {
			continue
		}
		out = append(out, personalShelf{number: shelf.Number, wireID: shelf.WireID, name: shelf.Name, kind: shelf.Kind, count: shelf.Count, placement: frontend.PlacementHome, row: frontend.Row{TitleMessage: shelf.TitleMessage, Purpose: shelf.Purpose, PreviewOnFocus: shelf.PreviewOnFocus, RankedTop10: shelf.RankedTop10}})
	}
	return out, nil
}

func (i *instance) storePersonalIdentities(key string, gen int64, cfg personalHomeConfig, v *frontend.Viewer, identities []personalShelf) {
	if save := i.cachePersonalIdentities(key, gen, cfg, v, identities); save != nil {
		i.savePersonalIdentities(save)
	}
}

// personalHomeSave is one viewer's library list waiting to be written.
type personalHomeSave struct {
	cfg        personalHomeConfig
	viewerID   int64
	savedKey   string
	seq        uint64
	identities []personalShelf
}

// cachePersonalIdentities updates the in-memory lists and returns the disk
// save to run, or nil when there is none.
func (i *instance) cachePersonalIdentities(key string, gen int64, cfg personalHomeConfig, v *frontend.Viewer, identities []personalShelf) *personalHomeSave {
	i.personal.mu.Lock()
	if cfg != i.personalConfig() {
		i.personal.mu.Unlock()
		return nil
	}
	if i.personal.items == nil {
		i.personal.items = map[string]personalIdentitySlot{}
	}
	if i.personal.saved == nil {
		i.personal.saved = map[string][]personalShelf{}
	}
	i.personal.items[key] = personalIdentitySlot{at: time.Now(), gen: gen, shelves: identities}
	savedKey := personalSavedKey(string(i.protocol), v.ID, cfg)
	i.personal.saved[savedKey] = cloneShelves(identities)
	prefix := fmt.Sprintf("%s\n%d\n", i.protocol, v.ID)
	for existing := range i.personal.saved {
		if strings.HasPrefix(existing, prefix) && !strings.HasSuffix(existing, "\n"+personalConfigKey(cfg)) {
			delete(i.personal.saved, existing)
		}
	}
	for existing := range i.personal.loaded {
		if strings.HasPrefix(existing, prefix) && !strings.HasSuffix(existing, "\n"+personalConfigKey(cfg)) {
			delete(i.personal.loaded, existing)
		}
	}
	for existing := range i.personal.items {
		if strings.HasPrefix(existing, prefix) && !strings.HasSuffix(existing, "\n"+personalConfigKey(cfg)) {
			delete(i.personal.items, existing)
		}
	}
	if i.personal.saveSeq == nil {
		i.personal.saveSeq = map[string]uint64{}
	}
	i.personal.saveSeq[savedKey]++
	seq := i.personal.saveSeq[savedKey]
	i.personal.mu.Unlock()
	if i.host.PersonalHomes == nil {
		return nil
	}
	return &personalHomeSave{cfg: cfg, viewerID: v.ID, savedKey: savedKey, seq: seq, identities: identities}
}

// savePersonalIdentitiesAfterPlays writes a background save once no
// foreground play preparation is running, waiting at most
// personalSaveDeferLimit: the write would otherwise queue for SQLite's
// single writer ahead of the play's own writes. It is deferred, never dropped;
// only a newer save of the same list replaces it.
func (i *instance) savePersonalIdentitiesAfterPlays(ctx context.Context, save *personalHomeSave) {
	if waited, deferred := i.plays.waitIdle(ctx, personalSaveDeferLimit); deferred && i.host.Log != nil {
		i.host.Log.Info("personal home save deferred", "frontend", i.protocol, "deferred_ms", waited.Milliseconds())
	}
	i.savePersonalIdentities(save)
}

func (i *instance) savePersonalIdentities(save *personalHomeSave) {
	if save == nil || i.host.PersonalHomes == nil || save.cfg != i.personalConfig() {
		return
	}
	i.personal.mu.Lock()
	superseded := i.personal.saveSeq[save.savedKey] != save.seq
	i.personal.mu.Unlock()
	if superseded {
		return
	}
	body, err := encodeShelves(save.identities)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(i.life, 2*time.Second)
	defer cancel()
	if err := i.host.PersonalHomes.SavePersonalHome(ctx, string(i.protocol), save.viewerID, personalConfigKey(save.cfg), body); err != nil && i.host.Log != nil {
		i.host.Log.Warn("personal home save", "err", err)
	}
}

// PreparePersonalHomes loads the last saved library list before the listener
// accepts clients, then refreshes each viewer without waiting for a model.
func (i *instance) PreparePersonalHomes(ctx context.Context) {
	if i.host.PersonalHomes == nil {
		return
	}
	cfg := i.personalConfig()
	users, err := i.host.PersonalHomes.PersonalHomeViewers(ctx)
	if err != nil {
		return
	}
	gen := i.policyGeneration(ctx)
	for _, user := range users {
		body, err := i.host.PersonalHomes.LoadPersonalHome(ctx, string(i.protocol), user.ID, personalConfigKey(cfg))
		if err != nil || len(body) == 0 {
			continue
		}
		shelves, err := decodeShelves(body)
		if err != nil || len(shelves) == 0 {
			continue
		}
		i.personal.mu.Lock()
		if i.personal.saved == nil {
			i.personal.saved = map[string][]personalShelf{}
		}
		i.personal.saved[personalSavedKey(string(i.protocol), user.ID, cfg)] = shelves
		i.personal.mu.Unlock()
		i.warmPersonalIdentities(personalCacheKey(string(i.protocol), &user, personalWarmDevice, cfg), gen, cfg, &user, personalWarmDevice)
	}
}

// RefreshPersonalHome rebuilds one viewer's libraries after a model lands.
// It does not wait for the build that just finished.
func (i *instance) RefreshPersonalHome(userID int64) {
	if i.host.PersonalHomes == nil || userID == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(i.life, 2*time.Second)
	defer cancel()
	users, err := i.host.PersonalHomes.PersonalHomeViewers(ctx)
	if err != nil {
		return
	}
	cfg := i.personalConfig()
	i.expirePersonalShelves(userID)
	for _, user := range users {
		if user.ID != userID {
			continue
		}
		gen := i.policyGeneration(ctx)
		i.personal.mu.Lock()
		_, active := i.personal.saved[personalSavedKey(string(i.protocol), user.ID, cfg)]
		i.personal.mu.Unlock()
		if active {
			i.warmPersonalIdentities(personalCacheKey(string(i.protocol), &user, personalWarmDevice, cfg), gen, cfg, &user, personalWarmDevice)
		}
		return
	}
}

func (i *instance) loadPersonalShelves(ctx context.Context, v *frontend.Viewer, dev frontend.Device) []personalShelf {
	if v == nil || i.host.Experience == nil || dev.ID == "" {
		return nil
	}
	rows, err := i.personalHomeRows(ctx, v, dev)
	if err != nil {
		return nil
	}
	return shelvesFromRows(v, rows, frontend.PlacementHome, "")
}

func shelvesFromRows(v *frontend.Viewer, rows []frontend.Row, placement frontend.Placement, viewID string) []personalShelf {
	out := make([]personalShelf, 0, len(rows))
	seen := map[string]bool{}
	for _, row := range rows {
		if row.ID == "" || seen[row.ID] || !personalShelfCompatible(row) {
			continue
		}
		titles := personalTitles(row)
		collections := personalCollectionCount(row)
		playlists := personalPlaylistCount(row)
		if len(titles) == 0 && collections == 0 && playlists == 0 {
			continue
		}
		seen[row.ID] = true
		rowKey := row.ID
		if viewID != "" {
			rowKey = "library:" + viewID + ":" + row.ID
		}
		number := personalViewNumber(v.ID, rowKey)
		wire, err := ids.GUID(ids.View, number)
		if err != nil {
			continue
		}
		shelf := personalShelf{number: number, wireID: wire, name: personalLibraryName(row), kind: personalCollectionType(titles), count: len(titles), placement: placement, viewID: viewID, row: row, titles: titles}
		if collections > 0 {
			shelf.count = collections
			if row.Layout.Present.Card == "landscape" {
				shelf.kind = "mixed"
			}
		}
		if playlists > 0 {
			shelf.count = playlists
			shelf.kind = "playlists"
		}
		out = append(out, shelf)
	}
	return out
}

// personalShelfCompatible reports whether a Recommendations row becomes a
// personal Home folder. Explicit activity rows have Designer identities;
// implicit activity stays on the native endpoints. Live and plugin surfaces
// use their own client representations.
func personalShelfCompatible(row frontend.Row) bool {
	if row.Layout.Present.Surface != nil {
		return false
	}
	if personalActivityRow(row) {
		return row.Layout.Present.RowID != ""
	}
	return row.Purpose != frontend.RowLive && row.Purpose != frontend.RowRecentContexts
}

func personalActivityRow(row frontend.Row) bool {
	return row.Purpose == frontend.RowContinue || row.Purpose == frontend.RowNextUp
}

// These clients have their own activity sections. Emby also supplies native
// section types in HomeSections, where the server can specify their position.
func (i *instance) nativeHomeActivity(r *http.Request) bool {
	if i.protocol == "emby" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(device(r).Client)) {
	case "jellyfin web", "jellyfin-web", "swiftfin", "findroid", "streamyfin", "jellyfin android tv",
		"jellyfin for android tv", "jellyfin roku", "jellyfin for roku", "infuse-direct", "infuse":
		return true
	}
	return false
}

func (i *instance) personalViewShelves(r *http.Request, shelves []personalShelf) []personalShelf {
	if !i.nativeHomeActivity(r) {
		return shelves
	}
	views := make([]personalShelf, 0, len(shelves))
	for _, shelf := range shelves {
		if !personalActivityRow(shelf.row) {
			views = append(views, shelf)
		}
	}
	return views
}

func (i *instance) configurationShelves(r *http.Request, v *frontend.Viewer) []personalShelf {
	return i.personalViewShelves(r, i.personalShelvesWithWait(r, v, personalConfigurationWait))
}

func personalCollectionCount(row frontend.Row) int {
	count := 0
	for _, entry := range row.Entries {
		if entry.Kind == frontend.RowEntryCollection && entry.Collection != nil {
			count++
		}
	}
	return count
}

func personalPlaylistCount(row frontend.Row) int {
	count := 0
	for _, entry := range row.Entries {
		if entry.Kind == frontend.RowEntryPlaylist && entry.Playlist != nil {
			count++
		}
	}
	return count
}

func (i *instance) writePersonalPlaylists(w http.ResponseWriter, r *http.Request, shelf personalShelf, q frontend.ItemQuery, latest bool) {
	allowed := len(q.Types) == 0 && len(q.UnservedTypes) == 0
	for _, typ := range q.UnservedTypes {
		allowed = allowed || strings.EqualFold(typ, "playlist")
	}
	var playlists []*frontend.Playlist
	if allowed {
		for _, entry := range shelf.row.Entries {
			if entry.Kind == frontend.RowEntryPlaylist && entry.Playlist != nil {
				playlists = append(playlists, entry.Playlist)
			}
		}
	}
	total := len(playlists)
	start, end := min(max(q.Offset, 0), total), total
	if q.Limit > 0 {
		end = start + min(q.Limit, total-start)
	}
	titles := make([]frontend.Title, 0, end-start)
	for _, playlist := range playlists[start:end] {
		titles = append(titles, frontend.Title{Key: playlist.Key})
	}
	images := i.gridImageRows(r, titles, nil, []string{frontend.ImagePoster})
	items := make([]any, 0, end-start)
	for _, playlist := range playlists[start:end] {
		item := i.playlistDTO(*playlist)
		for key, value := range images[playlist.Key] {
			item[key] = value
		}
		items = append(items, item)
	}
	if latest {
		i.replyItems(w, r, items)
		return
	}
	i.replyItems(w, r, i.queryResult(items, total, q.Offset))
}

func personalTitles(row frontend.Row) []frontend.Title {
	seen := map[frontend.RatingKey]bool{}
	var out []frontend.Title
	add := func(title frontend.Title) {
		if title.Key == 0 || seen[title.Key] {
			return
		}
		seen[title.Key] = true
		out = append(out, title)
	}
	if len(row.Entries) > 0 {
		for _, entry := range row.Entries {
			if entry.Kind == frontend.RowEntryTitle && entry.Title != nil {
				add(*entry.Title)
			}
		}
		return out
	}
	for _, title := range row.Items {
		add(title)
	}
	return out
}

func personalLibraryName(row frontend.Row) string {
	title := strings.TrimSpace(row.Title)
	if title != "" {
		return row.Title
	}
	switch row.Kind {
	case "top-10", "top-10-today":
		return "For You"
	case "trending", "trending-in-your-taste", "trending-with-fans":
		return "Trending"
	case "because-you-watched":
		return "Similar Picks"
	case "fans-also-loved":
		return "Fans Also Loved"
	case "new-releases", "new-this-week":
		return "New Releases"
	default:
		return "For You"
	}
}

func personalSeed(title string, prefixes ...string) (string, bool) {
	lower := strings.ToLower(title)
	for _, prefix := range prefixes {
		if strings.HasPrefix(lower, prefix) {
			seed := strings.Trim(strings.TrimSpace(title[len(prefix):]), " .…")
			if seed != "" {
				return seed, true
			}
		}
	}
	return "", false
}

func personalChildCount(shelf personalShelf) int {
	if len(shelf.titles) > 0 {
		return len(shelf.titles)
	}
	return shelf.count
}

func personalCollectionType(titles []frontend.Title) string {
	shows := 0
	for _, title := range titles {
		if title.Type == "show" || title.Type == "season" || title.Type == "episode" {
			shows++
		}
	}
	if len(titles) > 0 && shows == len(titles) {
		return "tvshows"
	}
	return "movies"
}

func (i *instance) personalByNumber(r *http.Request, v *frontend.Viewer, number int64) (personalShelf, bool) {
	for _, shelf := range i.loadedPersonalShelves(r.Context(), v, device(r)) {
		if shelf.number == number {
			return shelf, true
		}
	}
	return personalShelf{}, false
}

// loadedPersonalShelves reads home once for a burst of Latest calls. Swiftfin
// asks for every view at once; each call used to rebuild and authorize home.
func (i *instance) loadedPersonalShelves(ctx context.Context, v *frontend.Viewer, dev frontend.Device) []personalShelf {
	cfg := i.personalConfig()
	if v == nil || i.host.Experience == nil || dev.ID == "" {
		return nil
	}
	key := personalCacheKey(string(i.protocol), v, dev, cfg)
	gen := i.policyGeneration(ctx)
	i.personal.mu.Lock()
	if i.personal.loaded != nil {
		if slot, ok := i.personal.loaded[key]; ok && slot.gen == gen && time.Since(slot.at) < personalIdentityTTL {
			shelves := cloneLoaded(slot.shelves)
			i.personal.mu.Unlock()
			return shelves
		}
	}
	if i.personal.loading != nil {
		if call, ok := i.personal.loading[key]; ok {
			i.personal.mu.Unlock()
			select {
			case <-call.done:
				return cloneLoaded(call.shelves)
			case <-ctx.Done():
				return nil
			}
		}
	}
	call := &personalLoad{done: make(chan struct{})}
	if i.personal.loading == nil {
		i.personal.loading = map[string]*personalLoad{}
	}
	i.personal.loading[key] = call
	i.personal.mu.Unlock()

	loaded := i.loadPersonalShelves(ctx, v, dev)
	if loaded != nil {
		i.rememberLoaded(key, gen, cfg, v, loaded)
	}
	call.shelves = loaded
	close(call.done)
	i.personal.mu.Lock()
	delete(i.personal.loading, key)
	i.personal.mu.Unlock()
	return cloneLoaded(loaded)
}

func (i *instance) rememberLoaded(key string, gen int64, cfg personalHomeConfig, v *frontend.Viewer, loaded []personalShelf) {
	i.personal.mu.Lock()
	if i.personal.loaded == nil {
		i.personal.loaded = map[string]personalIdentitySlot{}
	}
	i.personal.loaded[key] = personalIdentitySlot{at: time.Now(), gen: gen, shelves: cloneLoaded(loaded)}
	i.personal.mu.Unlock()
	identities := make([]personalShelf, len(loaded))
	for n, shelf := range loaded {
		shelf.titles = nil
		shelf.row.Entries = nil
		shelf.row.Items = nil
		shelf.row.Handle = ""
		identities[n] = shelf
	}
	i.storePersonalIdentities(key, gen, cfg, v, identities)
}

func (i *instance) personalFolder(r *http.Request, v *frontend.Viewer, shelf personalShelf) map[string]any {
	name := shelf.row.TitleMessage.Render(rowtext.Locale(device(r).Language), shelf.name)
	item := map[string]any{
		"Id": shelf.wireID, "Name": name, "Type": "CollectionFolder", "CollectionType": i.collectionTypeDTO(shelf.kind),
		"IsFolder": true, "ServerId": i.info.ID, "SortName": name, "DisplayPreferencesId": shelf.wireID,
		"CanDelete": false, "CanDownload": false, "ProviderIds": map[string]string{}, "ChildCount": personalChildCount(shelf),
	}
	if i.protocol == "emby" {
		i.embyViewDTO(item)
	}
	if i.protocol == "jellyfin" {
		i.jellyfinCollectionFolder(item, shelf.wireID)
		item["ParentId"] = jellyfinRootID()
		item["ChildCount"] = personalChildCount(shelf)
	}
	return item
}

func (i *instance) prependPersonalViews(r *http.Request, v *frontend.Viewer, items []any) []any {
	ctx, dev := r.Context(), device(r)
	key := personalCacheKey(string(i.protocol), v, dev, i.personalConfig())
	gen := i.policyGeneration(ctx)
	i.personal.mu.Lock()
	slot, ok := i.personal.items[key]
	i.personal.mu.Unlock()
	// The view list needs folder names and counts, which the identity cache
	// already holds. A first request without fresh identities still loads Home.
	shelves := slot.shelves
	if !ok || slot.gen != gen || time.Since(slot.at) >= personalIdentityTTL {
		shelves = i.loadedPersonalShelves(ctx, v, dev)
	}
	shelves = i.personalViewShelves(r, shelves)
	if len(shelves) == 0 {
		return items
	}
	head := make([]any, 0, len(shelves)+len(items))
	for _, shelf := range shelves {
		head = append(head, i.personalFolder(r, v, shelf))
	}
	return append(head, items...)
}

func (i *instance) writePersonalFolder(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, number int64) {
	for _, shelf := range i.loadedPersonalShelves(r.Context(), v, device(r)) {
		if shelf.number == number {
			i.replyItems(w, r, i.personalFolder(r, v, shelf))
			return
		}
	}
	http.NotFound(w, r)
}

func personalShelfKeys(shelf personalShelf) []frontend.RatingKey {
	keys := make([]frontend.RatingKey, 0, len(shelf.titles))
	for _, title := range shelf.titles {
		keys = append(keys, title.Key)
	}
	return keys
}

func (i *instance) personalTitlePage(r *http.Request, v *frontend.Viewer, shelf personalShelf, q frontend.ItemQuery) ([]frontend.Title, int, error) {
	titles := append([]frontend.Title(nil), shelf.titles...)
	f := q.Filter
	if f.Person != 0 || len(f.Genres) > 0 || f.Studio != "" || len(f.Tags) > 0 || f.YearFrom != 0 || f.YearTo != 0 || len(f.Years) > 0 || len(f.ContentRatings) > 0 {
		reader, ok := i.host.Experience.(frontend.TitleSetFilterReader)
		if !ok {
			return nil, 0, nil
		}
		// Keep the existing order and paginate after intersecting the indexed
		// matches with the row.
		matched, err := reader.MatchTitleSet(r.Context(), v, personalShelfKeys(shelf), f)
		if err != nil {
			return nil, 0, err
		}
		titles = slices.DeleteFunc(titles, func(title frontend.Title) bool { return !matched[title.Key] })
	}

	if len(q.Types) > 0 || q.Watched != nil || q.Favorite != nil || q.FilterByProviderIDs {
		keys := make([]frontend.RatingKey, 0, len(titles))
		for _, title := range titles {
			keys = append(keys, title.Key)
		}
		states, err := i.host.Experience.UserData(r.Context(), v, keys)
		if err != nil {
			return nil, 0, err
		}
		kept := titles[:0]
		for _, title := range titles {
			if q.FilterByProviderIDs && !titleMatchesProviderIDs(title, q.ProviderIDs) {
				continue
			}
			state := states[title.Key]
			watched := state.ViewCount > 0
			if q.Watched != nil && watched != *q.Watched {
				continue
			}
			if q.Favorite != nil && state.IsFavorite != *q.Favorite {
				continue
			}
			if len(q.Types) > 0 && !titleTypeMatches(title.Type, q.Types) {
				continue
			}
			kept = append(kept, title)
		}
		titles = kept
	}
	total := len(titles)
	offset, limit := q.Offset, q.Limit
	if limit <= 0 {
		limit = total
	}
	return paging.Slice(titles, offset, limit), total, nil
}

func titleTypeMatches(typ frontend.MediaType, types []frontend.MediaType) bool {
	for _, want := range types {
		if typ == want {
			return true
		}
	}
	return false
}

func (i *instance) personalHomeRows(ctx context.Context, v *frontend.Viewer, dev frontend.Device) ([]frontend.Row, error) {
	ctx = frontend.WithPublishedAvailability(i.host.Experience.NoProviderWait(ctx))
	req := frontend.RowRequest{Viewer: v, Device: dev, Placement: frontend.PlacementHome, Limit: personalRowFetch}
	return frontend.ReadRowSnapshot(ctx, i.host.Experience, req)
}

func (i *instance) personalLibraryRows(ctx context.Context, v *frontend.Viewer, dev frontend.Device, viewID string) (rows []frontend.Row, plugin bool, err error) {
	if reader, ok := i.host.Experience.(frontend.PluginLibraryRowsReader); ok {
		result, err := reader.PluginLibraryRows(ctx, v, dev, viewID, "")
		if !errors.Is(err, frontend.ErrNotFound) {
			return result.Rows, true, err
		}
	}
	req := frontend.RowRequest{Viewer: v, Device: dev, Placement: frontend.PlacementLibrary, ViewID: viewID, Limit: personalRowFetch}
	rows, err = frontend.ReadRowSnapshot(ctx, i.host.Experience, req)
	return rows, false, err
}

// parseLibraryParentView extracts a library ViewID from a ParentId query
// parameter when present. scoped is false when ParentId is absent or names the
// root folder; valid is false when duplicate ParentId parameters are supplied.
func parseLibraryParentView(r *http.Request) (viewID string, scoped bool, valid bool) {
	values := libraryParents(r)
	if len(values) == 0 {
		return "", false, true
	}
	if len(values) > 1 {
		return "", true, false
	}
	raw := strings.TrimSpace(values[0])
	if raw == "" || strings.EqualFold(raw, jellyfinRootID()) {
		return "", false, true
	}
	n, err := ids.ParseGUID(ids.View, raw)
	if err != nil || n <= 0 || ids.PersonalView(n) || n == collectionsViewNumber || n == liveTVViewNumber {
		return "", true, true
	}
	return ids.Decimal(n), true, true
}

func (i *instance) notePersonalDelivery(r *http.Request, v *frontend.Viewer, shelf personalShelf, titles []frontend.Title) {
	if len(titles) == 0 {
		return
	}
	dev := device(r)
	if shelf.row.Handle == "" {
		i.queuePersonalCredit(v, dev, shelf.placement, shelf.viewID, shelf.row, titles)
		return
	}
	i.reportPersonalImpression(r.Context(), v, dev, shelf.row.Handle)
	for _, title := range titles {
		i.credits.remember(v.ID, dev.ID, ids.RatingKeyGUID(title.Key), shelf.row.Handle)
	}
}

func (i *instance) reportPersonalImpression(ctx context.Context, v *frontend.Viewer, dev frontend.Device, handle string) {
	reporter, ok := i.host.Experience.(frontend.RowInteractionReporter)
	if !ok || handle == "" {
		return
	}
	err := reporter.ReportRowInteraction(ctx, frontend.RowInteraction{Viewer: v, Device: dev, Protocol: i.protocol, Handle: handle, Kind: frontend.RowImpression})
	if err != nil && i.host.Log != nil {
		i.host.Log.Warn("row impression failed", "error", err)
	}
}

func (i *instance) queuePersonalCredit(v *frontend.Viewer, dev frontend.Device, placement frontend.Placement, viewID string, row frontend.Row, titles []frontend.Title) {
	rowID := row.ID
	if v == nil || dev.ID == "" || rowID == "" || len(titles) == 0 || i.host.Experience == nil {
		return
	}
	if placement == "" {
		placement = frontend.PlacementHome
	}
	// Keep only the title entries actually sent in this response.
	row.Entries = make([]frontend.RowEntry, 0, min(len(titles), personalRowFetch))
	for n := range titles[:min(len(titles), personalRowFetch)] {
		title := titles[n]
		row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &title})
	}
	credit := personalCredit{viewer: *v, device: dev, placement: placement, viewID: viewID, rowID: rowID, row: row}
	i.personal.mu.Lock()
	if i.life.Err() != nil {
		i.personal.mu.Unlock()
		return
	}
	// Repeated Latest requests for the same shelf share one pending receipt.
	for n, pending := range i.personal.pending {
		if pending.viewer.ID == v.ID && pending.device.ID == dev.ID && pending.placement == placement && pending.viewID == viewID && pending.rowID == rowID {
			i.personal.pending[n] = credit
			i.personal.mu.Unlock()
			return
		}
	}
	if len(i.personal.pending) >= 128 {
		i.personal.pending = i.personal.pending[1:]
	}
	i.personal.pending = append(i.personal.pending, credit)
	if i.personal.issueTimer != nil {
		i.personal.issueTimer.Stop()
	}
	i.personal.issueTimer = time.AfterFunc(personalHandleDelay, func() {
		i.startBackground(func(context.Context) { i.flushPersonalCredits() })
	})
	i.personal.mu.Unlock()
}

func (i *instance) flushPersonalCredits() {
	i.personal.mu.Lock()
	pending := i.personal.pending
	i.personal.pending = nil
	i.personal.mu.Unlock()
	if len(pending) == 0 || i.life.Err() != nil {
		return
	}
	groups := map[string][]personalCredit{}
	for _, credit := range pending {
		key := personalCacheKey(string(i.protocol), &credit.viewer, credit.device, i.personalConfig()) + "\n" + string(credit.placement) + "\n" + credit.viewID
		groups[key] = append(groups[key], credit)
	}
	for _, credits := range groups {
		viewer := credits[0].viewer
		placement := credits[0].placement
		if placement == "" {
			placement = frontend.PlacementHome
		}
		ctx, cancel := context.WithTimeout(i.life, 15*time.Second)
		req := frontend.RowRequest{Viewer: &viewer, Device: credits[0].device, Placement: placement, ViewID: credits[0].viewID, Limit: personalRowFetch}
		var rows []frontend.Row
		var err error
		if issuer, ok := i.host.Experience.(frontend.RowReceiptIssuer); ok {
			// Coalesce the burst by row before issuing a small batch. No Home
			// rebuild, no receipts for undelivered entries.
			seen := map[string]bool{}
			for _, credit := range credits {
				if !seen[credit.rowID] && len(rows) < personalRowFetch {
					seen[credit.rowID] = true
					rows = append(rows, credit.row)
				}
			}
			rows, err = issuer.IssueRowReceipts(ctx, req, rows)
		} else {
			rows, err = i.host.Experience.Rows(ctx, req)
		}
		cancel()
		if err != nil {
			if i.host.Log != nil {
				i.host.Log.Warn("personal home receipts", "err", err)
			}
			continue
		}
		for _, row := range rows {
			if row.Handle == "" {
				continue
			}
			i.reportPersonalImpression(i.life, &viewer, credits[0].device, row.Handle)
			for _, entry := range row.Entries {
				if entry.Kind == frontend.RowEntryTitle && entry.Title != nil {
					i.credits.remember(viewer.ID, credits[0].device.ID, ids.RatingKeyGUID(entry.Title.Key), row.Handle)
				}
			}
		}
	}
}

func (i *instance) writePersonalItems(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, number int64, q frontend.ItemQuery) {
	shelf, ok := i.personalByNumber(r, v, number)
	if !ok {
		// A personalised view id read from an earlier /UserViews can rotate out
		// before a client opens it (Swiftfin, Findroid and Streamyfin browse a
		// view folder with SortBy=SortName). Real Jellyfin answers an unknown
		// parent with an empty page, never 404, and the Latest/Resume paths
		// below already do this; do the same here so the folder still opens.
		offset := queryInt(r, "StartIndex", 0)
		i.replyItems(w, r, i.queryResult([]any{}, 0, offset))
		return
	}
	if err := i.resolveItemFacetFilters(r, &q, true, func(kind, id string) (frontend.FacetValue, error) {
		return i.resolvePersonalFacet(r, v, shelf, kind, id)
	}); err != nil {
		i.replyItems(w, r, i.queryResult([]any{}, 0, q.Offset))
		return
	}
	if personalCollectionCount(shelf.row) > 0 {
		i.writePersonalCollections(w, r, v, shelf, q, false)
		return
	}
	if personalPlaylistCount(shelf.row) > 0 {
		i.writePersonalPlaylists(w, r, shelf, q, false)
		return
	}
	page, total, err := i.personalTitlePage(r, v, shelf, q)
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	i.notePersonalDelivery(r, v, shelf, page)
	r = i.withLibraryCardArtwork(withRowCardArtwork(r, shelf.row), v, shelf.viewID)
	r = withRowCounts(r, shelf.row)
	i.page(w, withRankedRow(r, shelf.row.RankedTop10, page, q.Offset), v, frontend.Page{Items: page, Total: total}, q.Offset)
}

func (i *instance) writePersonalActivity(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, number int64, latest bool, offset, limit int) {
	shelf, ok := i.personalByNumber(r, v, number)
	if !ok {
		// Personal shelves follow this viewer's rows, so a view id from an
		// earlier /UserViews can be gone by the time a client asks for its
		// latest items. Home screens (Swiftfin) block on a failed shelf; an
		// empty one lets them render.
		if latest {
			i.replyItems(w, r, []any{})
		} else {
			i.replyItems(w, r, i.queryResult([]any{}, 0, offset))
		}
		return
	}
	q := frontend.ItemQuery{Offset: offset, Limit: limit}
	if !latest {
		for _, value := range route.Query(r.URL.Query(), "MediaTypes") {
			for _, typ := range strings.Split(value, ",") {
				if !strings.EqualFold(strings.TrimSpace(typ), "Video") {
					http.Error(w, "Unsupported media type", http.StatusBadRequest)
					return
				}
				q.Types = []frontend.MediaType{"movie", "episode"}
			}
		}
	}
	if personalCollectionCount(shelf.row) > 0 {
		if latest {
			i.writePersonalCollections(w, r, v, shelf, q, true)
		} else {
			i.replyItems(w, r, i.queryResult([]any{}, 0, offset))
		}
		return
	}
	if latest && personalPlaylistCount(shelf.row) > 0 {
		i.writePersonalPlaylists(w, r, shelf, q, true)
		return
	}
	page, total, err := i.personalTitlePage(r, v, shelf, q)
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	i.notePersonalDelivery(r, v, shelf, page)
	r = i.withLibraryCardArtwork(withRowCardArtwork(r, shelf.row), v, shelf.viewID)
	r = withRowCounts(r, shelf.row)
	i.writeListedTitles(w, withRankedRow(r, shelf.row.RankedTop10, page, offset), v, page, nil, total, true, offset, latest)
}

func personalViewOrder(shelves []personalShelf, libraries []string) []string {
	order := make([]string, 0, len(shelves)+len(libraries))
	for _, shelf := range shelves {
		order = append(order, shelf.wireID)
	}
	return append(order, libraries...)
}

func libraryViewIDs(views []frontend.View) []string {
	out := make([]string, 0, len(views))
	for _, view := range views {
		n, err := ids.ParseDecimal(view.ID)
		if err != nil || ids.PersonalView(n) {
			continue
		}
		if wire, err := ids.GUID(ids.View, n); err == nil {
			out = append(out, wire)
		}
	}
	return out
}

const subsetLatestCompareLimit = 12

func latestTitleIdentity(t frontend.Title) frontend.RatingKey {
	if (t.Type == frontend.TypeEpisode || t.Type == frontend.TypeSeason) && t.ShowKey != 0 {
		return t.ShowKey
	}
	return t.Key
}

// redundantSubsetViews reports which rule/catalogue subset views repeat their
// parent library's Latest Home row without differing meaningfully.
func (i *instance) redundantSubsetViews(r *http.Request, v *frontend.Viewer, views []frontend.View, hidePlayed bool) map[string]bool {
	if v == nil || i.host.Experience == nil || len(views) < 2 {
		return nil
	}
	parents := frontend.SubsetParents(views)
	if len(parents) == 0 {
		return nil
	}
	activity, ok := i.host.Experience.(frontend.LibraryActivity)
	if !ok {
		return nil
	}
	ctx := frontend.WithLatestPlayed(r.Context(), !hidePlayed)
	dev := device(r)
	loadLatest := func(viewID string) ([]frontend.LatestItem, error) {
		if grouped, ok := i.host.Experience.(frontend.LibraryActivityGrouping); ok {
			return grouped.LatestAddedGrouped(ctx, v, dev, viewID, subsetLatestCompareLimit, true)
		}
		return activity.LatestAdded(ctx, v, dev, viewID, subsetLatestCompareLimit)
	}
	parentCache := map[string]map[frontend.RatingKey]bool{}
	var redundant map[string]bool
	for _, view := range views {
		parentID, isSubset := parents[view.ID]
		if !isSubset {
			continue
		}
		parentKeys, cached := parentCache[parentID]
		if !cached {
			pItems, err := loadLatest(parentID)
			if err != nil {
				parentCache[parentID] = nil
				continue
			}
			parentKeys = make(map[frontend.RatingKey]bool, len(pItems))
			for _, it := range pItems {
				if k := latestTitleIdentity(it.Title); k != 0 {
					parentKeys[k] = true
				}
			}
			parentCache[parentID] = parentKeys
		}
		if parentKeys == nil {
			continue
		}
		cItems, err := loadLatest(view.ID)
		if err != nil {
			continue
		}
		cKeys := make([]frontend.RatingKey, 0, len(cItems))
		for _, it := range cItems {
			if k := latestTitleIdentity(it.Title); k != 0 {
				cKeys = append(cKeys, k)
			}
		}
		if !frontend.SubsetRowDistinct(cKeys, parentKeys, nil) {
			if redundant == nil {
				redundant = map[string]bool{}
			}
			redundant[view.ID] = true
		}
	}
	return redundant
}

func (i *instance) redundantSubsetLatestExcludes(r *http.Request, v *frontend.Viewer, views []frontend.View, hidePlayed bool) []string {
	if v == nil || i.host.Experience == nil {
		return nil
	}
	redundant := i.redundantSubsetViews(r, v, views, hidePlayed)
	if len(redundant) == 0 {
		return nil
	}
	out := make([]string, 0, len(redundant))
	for _, view := range views {
		if !redundant[view.ID] {
			continue
		}
		n, err := ids.ParseDecimal(view.ID)
		if err != nil || ids.PersonalView(n) {
			continue
		}
		if wire, err := ids.GUID(ids.View, n); err == nil {
			out = append(out, wire)
		}
	}
	return out
}

const (
	userConfigClient = "mediabrowser"
	userConfigKey    = "user-configuration"
)

func (i *instance) storedUserConfig(r *http.Request, v *frontend.Viewer) (map[string]any, bool) {
	if i.host.Preferences == nil || v == nil {
		return nil, false
	}
	body, err := i.host.Preferences.Get(r.Context(), v, userConfigClient, userConfigKey)
	if err != nil || len(body) == 0 {
		return nil, false
	}
	var object map[string]any
	if json.Unmarshal(body, &object) != nil || object == nil {
		return nil, false
	}
	return object, true
}

// effectiveViewOrder preserves an explicit order (including an empty one),
// while absent order uses the current personal shelves and library defaults.
func (i *instance) effectiveViewOrder(shelves []personalShelf, libraries []string, saved []any, designer bool) []string {
	if designer || saved == nil {
		if !designer && (len(shelves) == 0 || i.host.Experience == nil) {
			return []string{}
		}
		return personalViewOrder(shelves, libraries)
	}
	order := personalViewOrder(shelves, nil)
	for _, value := range saved {
		id, ok := value.(string)
		if !ok {
			continue
		}
		n, err := ids.ParseGUID(ids.View, id)
		if err == nil && ids.PersonalView(n) {
			continue
		}
		if i.protocol == "jellyfin" && len(uuidStrings([]any{id})) == 0 {
			continue
		}
		order = append(order, id)
	}
	return order
}

func (i *instance) applyOrderedViews(r *http.Request, v *frontend.Viewer, configuration map[string]any) {
	stored, _ := i.storedUserConfig(r, v)
	for _, key := range []string{"LatestItemsExcludes", "MyMediaExcludes", "HidePlayedInLatest"} {
		value, exists := stored[key]
		if !exists {
			continue
		}
		if list, ok := value.([]any); ok && i.protocol == "jellyfin" {
			// jellyfin-sdk-kotlin rejects the entire response on an invalid UUID.
			value = uuidStrings(list)
		}
		configuration[key] = value
	}

	designer := i.hasDesignerHome() && v != nil && i.host.Experience != nil
	var shelves []personalShelf
	if designer {
		shelves = i.personalShelvesWithWait(r, v, personalConfigurationWait)
	} else {
		shelves = i.personalShelves(r, v)
	}
	viewShelves := i.personalViewShelves(r, shelves)
	saved, _ := stored["OrderedViews"].([]any)
	_, hasExcludes := stored["LatestItemsExcludes"]
	var views []frontend.View
	if v != nil && i.host.Experience != nil && (designer || (saved == nil && len(viewShelves) > 0) || !hasExcludes) {
		views, _ = i.host.Experience.Views(r.Context(), v)
	}
	libraries := libraryViewIDs(views)
	configuration["OrderedViews"] = i.effectiveViewOrder(viewShelves, libraries, saved, designer)
	if designer {
		// Native activity rows have no personal folders, but still belong to Home.
		if len(shelves) > 0 {
			configuration["LatestItemsExcludes"] = libraries
		}
	} else if !hasExcludes {
		hidePlayed, ok := stored["HidePlayedInLatest"].(bool)
		if excludes := i.redundantSubsetLatestExcludes(r, v, views, !ok || hidePlayed); len(excludes) > 0 {
			configuration["LatestItemsExcludes"] = excludes
		}
	}
}

func (i *instance) applyHomeSectionDefaults(r *http.Request, v *frontend.Viewer, id string, object map[string]any) {
	if !strings.EqualFold(id, "usersettings") || v == nil {
		return
	}
	prefs, _ := object["CustomPrefs"].(map[string]any)
	if prefs == nil {
		prefs = map[string]any{}
		object["CustomPrefs"] = prefs
	}
	for key := range prefs {
		if strings.HasPrefix(strings.ToLower(key), "homesection") {
			return
		}
	}
	defaults := []string{"latestmedia", "resume", "nextup"}
	if i.hasDesignerHome() {
		shelves := i.personalShelvesWithWait(r, v, personalConfigurationWait)
		if i.nativeHomeActivity(r) {
			// Jellyfin Web exposes all Latest shelves as one block. Use
			// the first discovery shelf to place that block relative to
			// the native sections, while keeping saved preferences above.
			defaults = nil
			for _, shelf := range shelves {
				section := "latestmedia"
				switch shelf.row.Purpose {
				case frontend.RowContinue:
					section = "resume"
				case frontend.RowNextUp:
					section = "nextup"
				}
				if !slices.Contains(defaults, section) {
					defaults = append(defaults, section)
				}
			}
			for _, section := range []string{"latestmedia", "resume", "nextup"} {
				if !slices.Contains(defaults, section) {
					defaults = append(defaults, section)
				}
			}
		} else if len(shelves) > 0 {
			defaults = []string{"latestmedia"}
		}
	} else if len(i.personalViewShelves(r, i.personalShelves(r, v))) == 0 {
		return
	}
	defaults = append(defaults, "smalllibrarytiles")
	for index := range 10 {
		value := "none"
		if index < len(defaults) {
			value = defaults[index]
		}
		prefs["homesection"+strconv.Itoa(index)] = value
	}
}

func (i *instance) recommendations(w http.ResponseWriter, r *http.Request, want frontend.MediaType) {
	r = withJellyfinListFiles(withBrowseMemo(withListMediaEstimate(withSeriesStudioCache(r))))
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	viewID, scoped, valid := parseLibraryParentView(r)
	if !valid {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	// Jellyfin and Emby answer five categories of eight items unless asked
	// otherwise (categoryLimit = 5, itemLimit = 8 on both servers).
	categoryLimit := queryInt(r, "CategoryLimit", 5)
	itemLimit := queryInt(r, "ItemLimit", queryInt(r, "Limit", 8))
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	if !scoped {
		viewID, err = i.defaultRecommendationView(r.Context(), v, want)
		if err != nil {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	if viewID == "" {
		jsonReply(w, []any{})
		return
	}
	// Recommendation ranking consumes the published gate. Feed reconciliation
	// belongs to the availability worker, even on the first read for a viewer.
	r = r.WithContext(frontend.WithPublishedAvailability(i.host.Experience.NoProviderWait(r.Context())))
	rows, plugin, err := i.personalLibraryRows(r.Context(), v, device(r), viewID)
	if errors.Is(err, frontend.ErrNotFound) {
		jsonReply(w, []any{})
		return
	}
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	shelves := shelvesFromRows(v, rows, frontend.PlacementLibrary, viewID)
	type category struct {
		shelf  personalShelf
		titles []frontend.Title
	}
	selected := make([]category, 0, min(max(categoryLimit, 0), len(shelves)))
	var allTitles, unranked []frontend.Title
	var keys, genreKeys []frontend.RatingKey
	seen := map[frontend.RatingKey]bool{}
	for _, shelf := range shelves {
		if len(selected) >= categoryLimit {
			break
		}
		titles := make([]frontend.Title, 0, len(shelf.titles))
		for _, title := range shelf.titles {
			if plugin || recommendationTypeMatches(want, title.Type) {
				titles = append(titles, title)
			}
		}
		if len(titles) == 0 {
			continue
		}
		if itemLimit >= 0 && len(titles) > itemLimit {
			titles = titles[:itemLimit]
		}
		selected = append(selected, category{shelf, titles})
		if !shelf.row.RankedTop10 {
			unranked = append(unranked, titles...)
		}
		for _, title := range titles {
			if seen[title.Key] {
				continue
			}
			seen[title.Key] = true
			keys = append(keys, title.Key)
			allTitles = append(allTitles, title)
			if len(title.Genres) > 0 {
				genreKeys = append(genreKeys, title.Key)
			}
		}
	}
	if len(selected) == 0 {
		jsonReply(w, []any{})
		return
	}
	r = r.WithContext(i.host.WithReleaseSummaryPage(r.Context(), allTitles, time.Now()))
	states, err := i.host.Experience.UserData(r.Context(), v, keys)
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	if facets, ok := i.host.Experience.(interface {
		PrefetchNamedFacetIDs(context.Context, *frontend.Viewer, []frontend.RatingKey, string) error
	}); ok && len(genreKeys) > 0 && (fieldSet(r)["genres"] || !jellyfinListFile(r)) {
		_ = facets.PrefetchNamedFacetIDs(r.Context(), v, genreKeys, "genre")
	}
	r = i.noteLocalUnplayedCounts(r, v, allTitles)
	if i.protocol == "jellyfin" {
		i.prefetchSeriesFacts(r, v, allTitles)
	}
	i.prefetchParentArtwork(r, allTitles)
	ratingFacts := i.pageRatingFacts(r, v, allTitles)
	i.primeTitleLibraries(r, v, allTitles)
	unrankedImages := i.gridImagesFor(r, unranked)
	r = i.withLibraryCardArtwork(r, v, viewID)
	categories := make([]any, 0, len(selected))
	for _, category := range selected {
		shelf, titles := category.shelf, category.titles
		i.notePersonalDelivery(r, v, shelf, titles)
		items := make([]any, 0, len(titles))
		images := unrankedImages
		if shelf.row.RankedTop10 {
			images = i.gridImagesFor(withRankedRow(r, true, titles, 0), titles)
		}
		cardRequest := withRowCardArtwork(r, shelf.row)
		rowRequest := withRowCounts(r, shelf.row)
		for _, title := range titles {
			item := i.itemDTO(r, title, states[title.Key])
			for key, value := range images[title.Key] {
				item[key] = value
			}
			applyCardArtwork(cardRequest, item)
			i.shapeJellyfinItem(r, v, item, title)
			i.applyListedRatings(item, ratingFacts, title.Key)
			applyRowCounts(rowRequest, item, title)
			items = append(items, item)
		}
		kind, baseline := recommendationWire(shelf.row)
		if baseline == strings.TrimSpace(shelf.row.Title) {
			baseline = shelf.row.TitleMessage.Render(rowtext.Locale(device(r).Language), baseline)
		}
		categories = append(categories, map[string]any{
			"BaselineItemName": baseline, "CategoryId": shelf.wireID, "Items": items, "RecommendationType": kind,
		})
	}
	jsonReply(w, categories)
}

// Prefer the built-in Movies or TV view. A viewer who only has a custom
// library of that type still gets its recommendations.
func (i *instance) defaultRecommendationView(ctx context.Context, v *frontend.Viewer, want frontend.MediaType) (string, error) {
	views, err := i.host.Experience.Views(ctx, v)
	if err != nil {
		return "", err
	}
	builtin := frontend.LibraryMovies
	if want == frontend.TypeShow {
		builtin = frontend.LibraryShows
	}
	var first string
	for _, view := range views {
		if view.Type != want {
			continue
		}
		if view.LibraryID == builtin || view.GeneratedCatalogue {
			return view.ID, nil
		}
		if first == "" {
			first = view.ID
		}
	}
	return first, nil
}

func recommendationTypeMatches(want, got frontend.MediaType) bool {
	if want == "movie" {
		return got == "movie"
	}
	return got == "show" || got == "season" || got == "episode"
}

func recommendationWire(row frontend.Row) (string, string) {
	title := strings.TrimSpace(row.Title)
	switch row.Kind {
	case "because-you-watched":
		return "SimilarToRecentlyPlayed", recommendationBaseline(title, "because you watched ", "because you've watched ")
	case "favorites":
		return "SimilarToLikedItem", recommendationBaseline(title, "because you liked ", "because you like ")
	case "more-from-person":
		if strings.Contains(strings.ToLower(title), "director") {
			return "HasDirectorFromRecentlyPlayed", recommendationBaseline(title, "more from ")
		}
		return "HasActorFromRecentlyPlayed", recommendationBaseline(title, "more from ")
	default:
		if strings.Contains(strings.ToLower(title), "director") {
			return "HasDirectorFromRecentlyPlayed", title
		}
		if title == "" {
			title = personalLibraryName(row)
		}
		return "SimilarToLikedItem", title
	}
}

func recommendationBaseline(title string, prefixes ...string) string {
	if seed, ok := personalSeed(title, prefixes...); ok {
		seed = strings.TrimSuffix(seed, " and Similar")
		if seed != "" {
			return seed
		}
	}
	if title == "" {
		return "For You"
	}
	return title
}

type playCredits struct {
	mu    sync.Mutex
	items map[string]string
}

func playCreditKey(viewer int64, device, item string) string {
	return strconv.FormatInt(viewer, 10) + "\n" + device + "\n" + item
}

func (c *playCredits) remember(viewer int64, device, item, handle string) {
	if handle == "" || item == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = map[string]string{}
	}
	if len(c.items) >= playCreditCap {
		c.items = map[string]string{}
	}
	c.items[playCreditKey(viewer, device, item)] = handle
}

func (c *playCredits) receipt(viewer int64, device, item string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.items[playCreditKey(viewer, device, item)]
}

func (c *playCredits) forget(viewer int64, device, item, handle string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := playCreditKey(viewer, device, item)
	if c.items[key] == handle {
		delete(c.items, key)
	}
}

func (i *instance) creditPlay(r *http.Request, v *frontend.Viewer, itemID string) {
	if v == nil || itemID == "" {
		return
	}
	key, err := ids.ParseRatingKeyGUID(itemID)
	if err != nil {
		return
	}
	itemID = ids.RatingKeyGUID(key)
	dev := device(r)
	handle := i.credits.receipt(v.ID, dev.ID, itemID)
	if handle == "" {
		return
	}
	reporter, ok := i.host.Experience.(frontend.RowInteractionReporter)
	if !ok {
		return
	}
	// The receipt service claims actions atomically. Keep the association
	// across retries, and discard it once the authority rejects the receipt.
	err = reporter.ReportRowInteraction(r.Context(), frontend.RowInteraction{Viewer: v, Device: dev, Protocol: i.protocol, Handle: handle, Kind: frontend.RowPlay})
	if errors.Is(err, frontend.ErrInteractionReceipt) {
		i.credits.forget(v.ID, dev.ID, itemID, handle)
		return
	}
	if err != nil && i.host.Log != nil {
		i.host.Log.Warn("row play failed", "error", err)
	}
}

// uuidStrings keeps the entries a Jellyfin client can read as UUIDs: 32 hex
// digits, optionally in the dashed 8-4-4-4-12 form.
func uuidStrings(list []any) []string {
	out := make([]string, 0, len(list))
	for _, item := range list {
		text, _ := item.(string)
		plain := text
		if len(text) == 36 && text[8] == '-' && text[13] == '-' && text[18] == '-' && text[23] == '-' {
			plain = text[:8] + text[9:13] + text[14:18] + text[19:23] + text[24:]
		}
		if len(plain) != 32 {
			continue
		}
		if _, err := hex.DecodeString(plain); err == nil {
			out = append(out, text)
		}
	}
	return out
}
