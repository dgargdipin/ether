package app

import "github.com/braedonsaunders/ether/internal/perfharness"

// These exemptions describe fixture prerequisites, independently of the
// scaling allow-list. An unexpected response from a measured route still
// fails coverage.
func addRouteSweepFixtureSkips(skips map[perfharness.MatrixRouteKey]string) {
	add := func(surface, reason string, paths ...string) {
		for _, path := range paths {
			skips[perfharness.MatrixRouteKey{Surface: surface, Method: "*", Pattern: path}] = reason
		}
	}
	add("console", "dispatcher mount root has only child operations",
		"/ether/api/libraries", "/ether/api/local-folders", "/ether/api/local-folders/",
		"/ether/api/safety/viewers", "/ether/api/safety/viewers/")
	add("console", "requires provider indexer definitions",
		"/ether/api/indexer-sites/catalog", "/ether/api/indexer-sites/definitions/{id}")
	add("console", "requires an uploaded support capture",
		"/ether/api/support/captures/{id}", "/ether/api/support/captures/{id}/archive")
	add("console", "requires a linked media server with accounts and step-aside mappings",
		"/ether/api/media-servers/{id}/explain", "/ether/api/plex-servers/{id}/accounts",
		"/ether/api/plex-servers/step-aside/explain")
	add("console", "requires an external source for quality profile definitions",
		"/ether/api/releases/dictionarry/{app}/profiles", "/ether/api/releases/trash/{app}/profiles")
	add("console", "requires an external metadata provider for alternate episode groups",
		"/ether/api/metadata/shows/{show}/groups")
	add("console", "requires a connected Trakt account with unmatched titles",
		"/ether/api/viewers/{id}/trakt/unmatched")
	add("console", "requires a matched local file with an NFO sidecar",
		"/ether/api/metadata/manual-files/matches", "/ether/api/metadata/manual-nfo")
	add("console", "requires a manually ingested title with uploaded artwork or an episode layout",
		"/ether/api/catalog/title/{key}/manual-artwork/{kind}", "/ether/api/catalog/title/{key}/manual-hierarchy")
	add("console", "requires an in-memory collection rebuild job created by POST",
		"/ether/api/collections/{id}/rebuild")
	add("console", "requires a generated image asset",
		"/ether/api/image/generated")
	add("console", "requires a plugin adapter with a remote logo",
		"/ether/api/me/apps/{surface}/logo")
	add("console", "requires an uploaded viewer photo or live Plex photo service",
		"/ether/api/profile-photo/{id}/{tag}")
	add("console", "requires a configured child with delegated portal access",
		"/ether/api/me/kids/{id}/policy")
	add("console", "requires a preroll with recorded plays",
		"/ether/api/admin/prerolls/{id}/plays")
	add("console", "requires an imported agent conversation",
		"/ether/api/agent/threads/{id}/messages")
	add("console", "requires cached release bytes",
		"/ether/api/cache/releases/{id}")
	add("console", "requires a provider release persisted in resolve history",
		"/ether/api/releases/history/{id}")
	add("console", "requires a playable chapter asset",
		"/ether/api/libraries/{id}/chapter/{key}")

	for _, surface := range []string{"jellyfin", "emby"} {
		prefix := "/" + surface
		add(surface, "requires a running playback session and emitted media segments",
			prefix+"/Videos/{id}/sessions/media/{path...}",
			prefix+"/Videos/{id}//sessions/media/{path...}",
			prefix+"/Videos/{id}/hls1/{resource...}",
			prefix+"/Videos/{id}/{rendition}/{name}")
		add(surface, "requires derived trickplay media or a thumbnail attached to the source",
			prefix+"/Items/{id}/Images/Thumbnail", prefix+"/Items/{id}/ThumbnailSet",
			prefix+"/Videos/{id}/index.bif")
		add(surface, "requires a viewer photo from a linked profile",
			prefix+"/UserImage", prefix+"/Users/{userId}/Images/Primary",
			prefix+"/Users/{userId}/Images/Primary/{index}")
	}
	add("plex", "only PUT is supported by the compatibility dispatcher",
		"/actions/removeFromContinueWatching")
	add("plex", "wildcard alias for slash-containing hub IDs requires an installed provider row", "/hubs/items/*")
	add("plex", "requires a derived image or upstream artwork service",
		"/accounts/avatars/{viewer}/{signature}", "/library/catchup/art/{key}/{kind}",
		"/library/metadata/{key}/person/{kind}/{identity}", "/playlists/{key}/{element}/{ts}",
		"/library/collections/{key}/{element}/{ts}",
		"/tv.plex.providers.epg.xmltv:1/artwork/{programme}/{kind}")
	add("plex", "requires a configured release provider with a cached candidate",
		"/library/metadata/{key}/ether/releases")
	add("plex", "requires a running transcode session",
		"/transcode/sessions/{session}")
	add("plex", "requires a theme audio file or selectable subtitle stream from a media source",
		"/library/metadata/{key}/theme/{version}", "/library/streams/{stream}")
	add("plex", "requires an offline download queue backed by downloadable media",
		"/downloadQueue/{queue}", "/downloadQueue/{queue}/items", "/downloadQueue/{queue}/items/{item}",
		"/downloadQueue/{queue}/item/{item}/decision")
	add("plex", "requires a stored recording subscription or active recording operation",
		"/media/subscriptions/{subscription}", "/media/grabbers/operations/{operation}")
	add("plex", "requires a live recording target and an eligible airing",
		"/media/subscriptions/template")
	add("vela", "requires an available source and downloadable media",
		"/vela/v0/titles/{id}/download/options")
}
