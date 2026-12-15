// Package logcategory sorts server log records into a handful of buckets an
// owner understands (Server, Playback, Sources, Apps, …) so the Logs page
// can answer "what went wrong in Playback today" without knowing Ether's
// internal component names. The bucket is derived from what the record
// already carries: a "name: …" message prefix, the component or frontend
// attribute, a few telling attribute keys and, last, words in the message.
package logcategory

import (
	"strings"
	"unicode"
)

// Category is a stable bucket ID. The console translates it for display.
type Category string

// The buckets, in the order the console lists them.
const (
	Server        Category = "server"
	Playback      Category = "playback"
	Sources       Category = "sources"
	Apps          Category = "apps"
	Library       Category = "library"
	LiveTV        Category = "livetv"
	Plugins       Category = "plugins"
	Accounts      Category = "accounts"
	Notifications Category = "notifications"
	Other         Category = "other"
)

// All lists every category in display order.
var All = []Category{Server, Playback, Sources, Apps, Library, LiveTV, Plugins, Accounts, Notifications, Other}

// Parse returns the category named by s (case-insensitive) and whether it
// is one of All.
func Parse(s string) (Category, bool) {
	c := Category(strings.ToLower(strings.TrimSpace(s)))
	for _, known := range All {
		if c == known {
			return c, true
		}
	}
	return "", false
}

// table places each subsystem, by its component attribute value or
// "name:" message prefix (lower-cased). Keep it the one place a subsystem is
// placed; the table test walks every entry.
var table = []struct {
	category Category
	names    []string
}{
	// Server: startup, settings, database and migrations, cluster, updates,
	// backups, upkeep and the console itself.
	{Server, []string{
		"admin", "atomicfile", "auditlog", "backup", "cache", "certs", "cluster",
		"clusterbus", "config", "console-stream", "credentials", "database", "egress",
		"ether", "ether-tray", "events", "frontdoor", "maintenance", "migrate",
		"migration", "nodecontrol", "nodewire", "perf", "pprof", "private-runtime",
		"recovery", "restore", "startup", "stats", "store", "sysload", "telemetry",
		"tray", "updater", "version", "watchdog",
	}},
	// Playback: sessions, the stream engine, transcoding, subtitles, trickplay
	// and the caches that feed them.
	{Playback, []string{
		"bdj", "blobcache", "cachefill", "clusterplayback", "hlsplay", "iso",
		"kind-media", "loudness", "managed-cache", "markers", "playback", "prefetch",
		"prerolls", "private-encoder", "ramcache", "remotetranscode", "segcache",
		"sessions", "shared-cache", "stream", "subtitle", "subtitles", "throttle",
		"transcode", "trickplay", "udf", "upload-budget", "vault", "vault-cluster",
	}},
	// Sources: indexers, Usenet, debrid, torrents and choosing a release.
	{Sources, []string{
		"arrdownload", "availability", "cardigann", "debrid", "indexer", "indexers",
		"kind-resolver", "kindresolver", "lane", "newznab", "nntp", "nzb", "par2", "prowlarr",
		"quality", "quality-sync", "release-console", "releasehealth", "releasereports",
		"remuxdb", "resolver", "torrent", "torrents", "usenet",
	}},
	// Apps: the Plex, Jellyfin, Emby, Vela, Silo, Stremio, Xtream and DLNA
	// front ends and their requests.
	{Apps, []string{
		"dlna", "emby", "experience", "frontend", "frontend-clients",
		"frontend-listeners", "frontends", "gdm", "jellyfin", "m3u", "media-servers",
		"mediabrowser", "mediaservers", "plex", "plex.tv", "plexservers", "plextv",
		"plexwatch", "pubsub", "registrar", "silo", "spike", "stremio", "upnp", "vela",
		"webclient", "webdav", "xtream",
	}},
	// Library: catalogue, metadata, artwork, collections, watch state and
	// recommendations.
	{Library, []string{
		"addon-imports", "animemap", "artwork", "calendar", "catalog", "collections",
		"episodeorder", "extras", "favorites", "images", "kind-catalog", "kindcatalog",
		"libraries", "library", "mdblist", "metadata", "personalize", "playlistimport",
		"plexguid", "plexmeta", "postplay", "ratings", "recommend", "recommendations",
		"scenenumbering", "simkl", "state", "tmdb", "tmdb-exports", "trakt", "tvdb",
		"watchlist",
	}},
	// Live TV: channels, guides and live events.
	{LiveTV, []string{
		"epg", "iptv", "liveevents", "livetv", "onair", "onair-llm", "xmltv",
	}},
	// Plugins: plugins and the assistant.
	{Plugins, []string{
		"agent", "extend", "llm", "mcp", "mcp-pairing", "plugin", "pluginitems",
		"plugins", "plugins-catalogue", "plugins-remote", "plugins-studio",
		"plugins-wasm", "screens", "wasm",
	}},
	// Accounts: sign-in, viewers and identity.
	{Accounts, []string{
		"admins", "auth", "identity", "invites", "login", "signin", "users", "viewers",
	}},
	// Notifications: notifications and flows.
	{Notifications, []string{
		"flow-actions", "flows", "flows-api", "notifications", "notify", "webhooks",
	}},
}

// names is table indexed by name.
var names = func() map[string]Category {
	m := map[string]Category{}
	for _, row := range table {
		for _, n := range row.names {
			m[n] = row.category
		}
	}
	return m
}()

// keywords are the last resort for records with no prefix, component or
// frontend: the first category (in this order) with a word in the message
// starting with one of its stems wins. Server comes first so "failed to
// open database" stays a server problem whatever else it mentions.
var keywords = []struct {
	category Category
	stems    []string
}{
	{Server, []string{"database", "migration", "sqlite", "postgres", "config", "startup", "shutdown", "backup", "updater"}},
	{Playback, playbackStems},
	{LiveTV, []string{"iptv", "epg", "xmltv", "dvr", "tuner"}},
	{Sources, []string{"indexer", "usenet", "nzb", "nntp", "newznab", "debrid", "torrent", "release", "prowlarr"}},
	{Plugins, []string{"plugin", "addon", "wasm"}},
	{Notifications, []string{"notification", "notify", "webhook", "flow"}},
	{Accounts, []string{"login", "signin", "password", "viewer", "invite", "account"}},
	{Library, []string{"catalog", "metadata", "artwork", "poster", "collection", "library", "libraries", "tmdb", "tvdb", "watchlist"}},
}

// playbackStems mark a record about playing something. An app's record that
// mentions one of them is a Playback record: "Playback: failed to play X"
// matters more than which app asked.
var playbackStems = []string{"playback", "playing", "transcod", "stream", "subtitle", "trickplay", "encoder", "ffmpeg", "hls", "direct play"}

// Of returns the category for a record with message msg and flattened
// attributes attrs. Unknown records are Other.
func Of(msg string, attrs map[string]string) Category {
	c := classify(msg, attrs)
	if c == Apps && mentions(msg, playbackStems) {
		return Playback
	}
	return c
}

// broad names log about many subsystems (the console handler serves every
// page), so their table entry only applies when the message says nothing
// more specific.
var broad = map[string]bool{"admin": true, "ether": true}

func classify(msg string, attrs map[string]string) Category {
	fallback := Other
	for _, name := range []string{prefix(msg), attrs["component"]} {
		c, ok := lookup(name)
		if !ok {
			continue
		}
		if !broad[strings.ToLower(strings.TrimSpace(name))] {
			return c
		}
		if fallback == Other {
			fallback = c
		}
	}
	if fallback != Other {
		return keywordCategory(msg, fallback)
	}
	if strings.TrimSpace(attrs["frontend"]) != "" {
		return Apps
	}
	switch {
	case attrs["indexer"] != "":
		return Sources
	case attrs["plugin"] != "" || attrs["addon"] != "":
		return Plugins
	case attrs["play_session"] != "" || attrs["session"] != "":
		return Playback
	}
	return keywordCategory(msg, Other)
}

// keywordCategory returns the first keywords category msg mentions, or
// fallback.
func keywordCategory(msg string, fallback Category) Category {
	for _, k := range keywords {
		if mentions(msg, k.stems) {
			return k.category
		}
	}
	return fallback
}

// lookup finds name in the table, then its first dash-separated part so a
// new "plugins-foo" component still lands with its family.
func lookup(name string) (Category, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return "", false
	}
	if c, ok := names[name]; ok {
		return c, true
	}
	if head, _, ok := strings.Cut(name, "-"); ok {
		if c, ok := names[head]; ok {
			return c, true
		}
	}
	return "", false
}

// prefix returns the "name" of a "name: rest" message, or "" when the
// message has no such single-word prefix.
func prefix(msg string) string {
	head, _, ok := strings.Cut(msg, ":")
	if !ok || head == "" || len(head) > 32 || strings.ContainsFunc(head, unicode.IsSpace) {
		return ""
	}
	return head
}

// mentions reports whether a word of msg starts with one of stems. A stem
// with a space matches as a phrase.
func mentions(msg string, stems []string) bool {
	lower := strings.ToLower(msg)
	words := strings.FieldsFunc(lower, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	for _, stem := range stems {
		if strings.Contains(stem, " ") {
			if strings.Contains(lower, stem) {
				return true
			}
			continue
		}
		for _, w := range words {
			if strings.HasPrefix(w, stem) {
				return true
			}
		}
	}
	return false
}
