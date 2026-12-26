package vela

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

var skinIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// Built-in documents use the document renderer; older client releases may
// still include these compiled engines.
func skinEngine(id string, installedKind string) string {
	if installedKind == "pack" {
		return "cinematic"
	}
	switch id {
	case "cinematic", "index", "jellytwin", "marquee", "mochi":
		return id
	}
	return "doc"
}

type appearanceEntry struct {
	revision      uint64
	stateKey      string
	skinID        string
	force         bool
	skinsGen      uint64
	appName       string
	appIconDigest string
	appIconExt    string
	branding      object
	packs         []json.RawMessage
	documents     []SkinDocumentEntry
	kinds         map[string]string
	etag          string
	payload       []byte
}

func (i *instance) appearanceDocument() *appearanceEntry {
	ctx := i.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return i.appearanceDocumentWithContext(ctx)
}

// Cache immutable presentation data using the config and installed skin snapshots.
func (i *instance) appearanceDocumentWithContext(ctx context.Context) *appearanceEntry {
	skin, force, revision := "cinematic", false, uint64(0)
	var settings map[string]any
	if i.host.HostConfig != nil {
		cfg := i.host.HostConfig().Frontends["vela"]
		revision = cfg.AppearanceRevision
		settings = cfg.Settings
	} else if i.host.Config != nil {
		settings = i.host.Config()
	}
	if id, ok := settings["defaultSkinId"].(string); ok && skinIDPattern.MatchString(id) {
		skin = id
	}
	if f, ok := settings["force"].(bool); ok {
		force = f
	}
	skinsGen, packs, documents, kinds := i.skins.Snapshot(ctx)
	if i.skins != nil && !IsBuiltinSkinID(skin) && kinds[skin] == "" {
		skin = "cinematic"
	}
	stateKey := canonicalAppearanceState(settings)
	i.appearanceMu.Lock()
	defer i.appearanceMu.Unlock()
	if c := i.appearanceCache; c != nil && ((c.revision > revision && c.skinsGen >= skinsGen) || (c.revision == revision && c.stateKey == stateKey && c.skinID == skin && c.force == force && c.skinsGen == skinsGen)) {
		return c
	}
	branding, appName := brandingFromSettings(settings)
	iconDigest, iconExt := "", ""
	if icon, ok := parseAppIconSetting(settings["appIcon"]); ok {
		iconDigest = icon.Digest
		iconExt = icon.Ext
	}
	c := &appearanceEntry{
		revision:      revision,
		stateKey:      stateKey,
		skinID:        skin,
		force:         force,
		skinsGen:      skinsGen,
		appName:       appName,
		appIconDigest: iconDigest,
		appIconExt:    iconExt,
		branding:      branding,
		packs:         packs,
		documents:     documents,
		kinds:         kinds,
	}
	c.encode()
	i.appearanceCache = c
	return c
}

func (c *appearanceEntry) encode() {
	// The client merges its built-ins from /vela/skins/catalog.json itself.
	c.payload, _ = json.Marshal(object{
		"revision":        c.revision,
		"defaultSkinId":   c.skinID,
		"defaultEngineId": skinEngine(c.skinID, c.kinds[c.skinID]),
		"branding":        c.branding,
		"force":           c.force,
		"packs":           c.packs,
		"documents":       c.documents,
	})
	c.etag = `"` + hash(string(c.payload)) + `"`
}

func (c *appearanceEntry) forProfile(skin string) *appearanceEntry {
	if c.force || skin == "" || skin == c.skinID || (!IsBuiltinSkinID(skin) && c.kinds[skin] == "") {
		return c
	}
	profile := *c
	profile.skinID = skin
	profile.encode()
	return &profile
}

// Sign-in can read the public appearance. A bound device grant selects the
// active profile's private appearance without recording any viewer activity.
func (i *instance) appearance(w http.ResponseWriter, r *http.Request) {
	c := i.appearanceDocument()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Add("Vary", "Authorization, X-Vela-Device-Id")
	w.Header().Set("Cache-Control", "public, max-age=0, must-revalidate")
	if r.Header.Get("Authorization") != "" {
		w.Header().Set("Cache-Control", "private, no-store")
		v, _, err := i.resolveViewer(r.WithContext(frontend.WithQuietIdentity(r.Context())))
		if err == nil {
			c = c.forProfile(v.DefaultVelaSkinID)
		}
	}
	w.Header().Set("ETag", c.etag)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	for _, tag := range strings.Split(r.Header.Get("If-None-Match"), ",") {
		tag = strings.TrimSpace(tag)
		if tag == "*" || strings.TrimPrefix(tag, "W/") == c.etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if r.Method != http.MethodHead {
		_, _ = w.Write(c.payload)
	}
}

// A viewer subscribes only while using Vela. No timers or goroutines exist at
// idle. Reconnection always starts with the latest snapshot, including revision 0.
func (i *instance) appearanceEvents(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(frontend.WithQuietIdentity(r.Context()))
	v, token, err := i.resolveViewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	if _, available := i.profileIdentity(); available {
		device := requestDevice(r)
		if scope, err := i.grantScope(r.Context(), token, device); err == nil {
			ctx, cancel := i.watchProfileScope(r.Context(), scope, device)
			defer cancel()
			r = r.WithContext(ctx)
		}
	}
	flush, ok := w.(http.Flusher)
	if !ok {
		i.unavailable(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var previous string
	var base, c *appearanceEntry
	skin := v.DefaultVelaSkinID
	count := 0
	for {
		if latest := i.appearanceDocument(); latest != base || skin != v.DefaultVelaSkinID {
			base, skin = latest, v.DefaultVelaSkinID
			c = base.forProfile(skin)
		}
		if c.etag != previous {
			cursor := strconv.FormatUint(c.revision, 10)
			b, _ := json.Marshal(object{"type": "appearance", "cursor": cursor, "appearance": json.RawMessage(c.payload)})
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(10 * time.Second))
			if _, err := fmt.Fprintf(w, "id: %s\nevent: appearance\ndata: %s\n\n", cursor, b); err != nil {
				return
			}
			flush.Flush()
			previous = c.etag
		} else if count%15 == 0 {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(10 * time.Second))
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flush.Flush()
		}
		count++
		select {
		case <-r.Context().Done():
			return
		case <-i.ctx.Done():
			return
		case <-ticker.C:
			// Revoked grants must not keep an authenticated stream alive.
			if count%15 == 0 {
				v, _, err = i.resolveViewer(r)
				if err != nil {
					return
				}
			}
		}
	}
}
