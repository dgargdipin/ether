package mediabrowser

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

const (
	extraGrantTTL = 5 * time.Minute
	extraGrantCap = 1024
)

type extraStreamGrant struct {
	key        frontend.RatingKey
	credential string
	device     frontend.Device
	expires    time.Time
}

type extraStreamGrants struct {
	mu      sync.Mutex
	entries map[string]extraStreamGrant
}

func (g *extraStreamGrants) issue(key frontend.RatingKey, credential string, device frontend.Device) string {
	token := uuid.NewString()
	expires := time.Now().Add(extraGrantTTL)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.entries == nil {
		g.entries = make(map[string]extraStreamGrant)
	}
	if len(g.entries) >= extraGrantCap {
		var oldest string
		oldestTime := expires
		for id, grant := range g.entries {
			if !grant.expires.After(oldestTime) {
				oldest, oldestTime = id, grant.expires
			}
		}
		delete(g.entries, oldest)
	}
	g.entries[token] = extraStreamGrant{key: key, credential: credential, device: device, expires: expires}
	return token
}

func (g *extraStreamGrants) get(token string, key frontend.RatingKey) (extraStreamGrant, bool) {
	grant, ok := g.lookup(token)
	return grant, ok && grant.key == key
}

func (g *extraStreamGrants) lookup(token string) (extraStreamGrant, bool) {
	if token == "" {
		return extraStreamGrant{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	grant, ok := g.entries[token]
	if ok && !grant.expires.After(time.Now()) {
		delete(g.entries, token)
		return extraStreamGrant{}, false
	}
	return grant, ok
}

// Some clients hand the returned URL to a player that has no account headers.
// Clients that construct the URL themselves carry the issued MediaSourceId.
// Redeem it only on the extra's stream route and revalidate the
// original account before checking visibility and opening the media.
func (i *instance) serveGrantedExtra(w http.ResponseWriter, r *http.Request, name string) bool {
	if name != "stream" && !strings.HasPrefix(name, "stream.") {
		return false
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("id"))
	if err != nil || key.Kind() != frontend.KindExtra || key.IsPreroll() {
		return false
	}
	tokens := route.Query(r.URL.Query(), "MediaSourceId")
	if len(tokens) != 1 {
		return false
	}
	grant, ok := i.extraGrants.get(tokens[0], key)
	if !ok {
		return false
	}
	authorized := r.Clone(context.WithValue(r.Context(), verifiedDeviceKey{}, grant.device))
	authorized.Header.Set("X-Emby-Token", grant.credential)
	viewer, credential, err := i.authenticate(authorized)
	if err != nil || viewer == nil {
		return false
	}
	ctx := context.WithValue(authorized.Context(), principalKey{}, principal{viewer: viewer, token: credential, apiKey: frontend.IsAPIKeyCredential(credential)})
	i.serveExtra(w, authorized.WithContext(ctx), viewer, key)
	return true
}
