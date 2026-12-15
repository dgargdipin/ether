package mediabrowser

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

const browseCacheLimit = 128
const browseCacheMaxBody = 1 << 20

// cachedDetailWarmLimit bounds the background admission a cached detail page
// starts for its play warm-up.
const cachedDetailWarmLimit = 5 * time.Second

type cachedBody struct {
	code  int
	ctype string
	body  []byte
	at    time.Time
	until time.Time

	// warm is the play warm-up the handler started for this page; a cached
	// copy starts it again (zero Item when the handler did not).
	warm detailWarm
}

// detailWarm is the warm-up a detail page started: the item's, or for a
// version's item read, that version's source check (version is its handle,
// release what the handle resolved to).
type detailWarm struct {
	item    frontend.RatingKey
	version string
	release string
}

type releaseBoundaryKey struct{}
type changingVersionMenuKey struct{}

// An indexer search can change the version menu without changing any of the
// catalogue revisions in the browse cache key.
func noteChangingVersionMenu(r *http.Request) {
	if changing, ok := r.Context().Value(changingVersionMenuKey{}).(*bool); ok {
		*changing = true
	}
}

// detailWarmKey carries a *detailWarm the detail handler sets when it starts
// an item's play warm-up, so the cached page can repeat it.
type detailWarmKey struct{}

// noteDetailWarm records that the page being rendered warmed key.
func noteDetailWarm(r *http.Request, key frontend.RatingKey) {
	noteWarm(r, detailWarm{item: key})
}

// noteVersionWarm records that the version item page being rendered started
// the source check of version (a handle naming release of key).
func noteVersionWarm(r *http.Request, key frontend.RatingKey, version, release string) {
	noteWarm(r, detailWarm{item: key, version: version, release: release})
}

func noteWarm(r *http.Request, w detailWarm) {
	if p, ok := r.Context().Value(detailWarmKey{}).(*detailWarm); ok {
		*p = w
	}
}

type browseCache struct {
	mu sync.Mutex
	m  map[string]cachedBody
}

func newBrowseCache() *browseCache {
	return &browseCache{m: map[string]cachedBody{}}
}

// wrap serves cacheable browse pages from memory. warm, when set, restarts
// the play warm-up the handler began for a cached detail page: apps such as
// Jellyfin Web fetch that page again right before Play.
func (c *browseCache) wrap(next http.Handler, fresh func() frontend.PageFreshness, warm func(*http.Request, detailWarm)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !cacheableBrowse(r) || fresh == nil {
			next.ServeHTTP(w, r)
			return
		}
		key := browseCacheKey(fresh(), r)
		if body, ok := c.get(key); ok {
			if body.warm.item != 0 && warm != nil {
				warm(r, body.warm)
			}
			h := w.Header()
			h.Set("Content-Type", body.ctype)
			w.WriteHeader(body.code)
			_, _ = w.Write(body.body)
			return
		}
		cap := &bodyCapture{ResponseWriter: w}
		// A stored hash is joined inside the handler. Hashing that has not
		// finished stays on the background worker; the cache must not wait for it.
		var until time.Time
		var warmed detailWarm
		var changingVersionMenu bool
		ctx := context.WithValue(frontend.WithoutSynchronousArtworkMetadata(r.Context()), releaseBoundaryKey{}, &until)
		ctx = context.WithValue(ctx, detailWarmKey{}, &warmed)
		ctx = context.WithValue(ctx, changingVersionMenuKey{}, &changingVersionMenu)
		next.ServeHTTP(cap, r.WithContext(ctx))
		if !changingVersionMenu && cap.code == http.StatusOK && cap.buf.Len() > 0 && cap.buf.Len() <= browseCacheMaxBody {
			c.put(key, cachedBody{code: cap.code, ctype: cap.Header().Get("Content-Type"), body: append([]byte(nil), cap.buf.Bytes()...), at: time.Now(), until: until, warm: warmed})
		}
	})
}

func (c *browseCache) get(key string) (cachedBody, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	body, ok := c.m[key]
	if ok && !body.until.IsZero() && !time.Now().Before(body.until) {
		delete(c.m, key)
		return cachedBody{}, false
	}
	return body, ok
}

func (c *browseCache) put(key string, body cachedBody) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) >= browseCacheLimit {
		var oldest string
		var at time.Time
		for k, v := range c.m {
			if oldest == "" || v.at.Before(at) {
				oldest, at = k, v.at
			}
		}
		delete(c.m, oldest)
	}
	c.m[key] = body
}

func cacheableBrowse(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	p := r.URL.Path
	if playlistBrowse(r) {
		return false
	}
	if strings.HasSuffix(p, "/NextUp") && (frontend.MixedNextUp(r) || firstQuery(r, "fromItemId") != "") {
		return false
	}
	if strings.Contains(p, "/Images/") || strings.Contains(p, "/Playback") || strings.Contains(p, "/Download") || strings.Contains(p, "/File") || strings.Contains(p, "/Subtitles/") || strings.Contains(p, "/Videos/") {
		return false
	}
	// User views and their synthetic children share a short-lived Home
	// snapshot. Never retain their bodies beyond the shelf snapshot.
	if strings.HasSuffix(p, "/Views") || strings.HasSuffix(p, "/UserViews") || personalParent(r) {
		return false
	}
	// Search responses can reflect superseded search-as-you-type waits or
	// bounded AI partial/keyword fallbacks before the background AI job caches
	// its finished set, so search requests must not be frozen in browseCache.
	if strings.HasSuffix(p, "/Search/Hints") || len(route.Query(r.URL.Query(), "SearchTerm")) > 0 || len(route.Query(r.URL.Query(), "AnyProviderIdEquals")) > 0 || sortByRandom(r) {
		return false
	}
	return strings.Contains(p, "/Items") || strings.HasSuffix(p, "/NextUp")
}

// Playlist reads must reflect edits made through any frontend.
func playlistBrowse(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/Playlists/") || requestedSpecialItems(r) == specialPlaylists {
		return true
	}
	isPlaylist := func(id string) bool {
		key, err := ids.ParseRatingKeyGUID(strings.TrimSpace(id))
		return err == nil && key.Kind() == frontend.KindPlaylist
	}
	if _, tail, ok := strings.Cut(r.URL.Path, "/Items/"); ok {
		item, _, _ := strings.Cut(tail, "/")
		if isPlaylist(item) {
			return true
		}
	}
	for _, parent := range libraryParents(r) {
		if isPlaylist(parent) {
			return true
		}
	}
	for _, value := range route.Query(r.URL.Query(), "Ids") {
		for _, id := range strings.Split(value, ",") {
			if isPlaylist(id) {
				return true
			}
		}
	}
	return false
}

func personalParent(r *http.Request) bool {
	for _, parent := range libraryParents(r) {
		if n, err := ids.ParseGUID(ids.View, parent); err == nil && ids.PersonalView(n) {
			return true
		}
	}
	return false
}

func browseCacheKey(f frontend.PageFreshness, r *http.Request) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		r.Header.Get("Authorization"),
		r.Header.Get("X-Emby-Token"),
		r.Header.Get("X-MediaBrowser-Token"),
		r.Header.Get("X-Emby-Device-Id"),
		r.Header.Get("X-Emby-Authorization"),
		r.Header.Get("X-Emby-Client"),
		r.Header.Get("X-Emby-Device-Name"),
		r.Header.Get("User-Agent"),
	}, "\n")))
	return fmt.Sprintf("%d|%d|%d|%d|%d|%d|%d|%d|%d|%d|%d|%d|%d|%d|%s|%s|%s", f.Catalog, f.Config, f.Watch, f.Favorite, f.Hidden, f.Listed, f.Images, f.Grants, f.Accounts, f.Safety, f.Libraries, f.KindSync, f.Layout, f.Availability, r.URL.RequestURI(), hex.EncodeToString(sum[:8]), device(r).Language)
}

type bodyCapture struct {
	http.ResponseWriter
	code  int
	buf   bytes.Buffer
	wrote bool
}

func (c *bodyCapture) WriteHeader(code int) {
	if c.wrote {
		return
	}
	c.code = code
	c.wrote = true
	c.ResponseWriter.WriteHeader(code)
}

func (c *bodyCapture) Write(p []byte) (int, error) {
	if !c.wrote {
		c.code = http.StatusOK
		c.wrote = true
	}
	_, _ = c.buf.Write(p)
	return c.ResponseWriter.Write(p)
}
