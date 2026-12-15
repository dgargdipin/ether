# Unreleased

## Subtitles

- Local subtitle files keep their language after a rescan, are offered once per play, and older text encodings read correctly.
- A forced track no longer hides the full dialogue file, and signs-only subtitles are never burned in place of the full ones.
- Hearing-impaired (SDH) subtitles are recognised in track choice, remembered choices, automatic search and Jellyfin/Emby clients.
- Regional languages stay distinct: Brazilian and European Portuguese, Bokmål, and regional audio dubs on the next episode.
- A failed manual download no longer turns off automatic subtitles on later plays, and multi-episode archives give the right episode.
- Uploaded subtitles show up during playback as well as on the detail page, and Vela only marks a subtitle selected when it is in the track list.
- Plex keeps main audio separate from commentary when switching copies, and a reused subtitle slot keeps its new language.
- Subtitle sync keeps the working offset when alignment fails, reports when it could not save, and applies the offset in long WebVTT windows.

## Plex

- Plex library filters work across levels (show year or title on an episode list, episodes in progress on a show list), several decades and resolutions filter correctly, a label that matches nothing no longer empties an OR into the whole library, and jump bars count the same titles the list shows, keep the filter, and work for seasons and episodes.
- Plex sorting keeps a Specials season on date sorts, orders seasons by the dates it shows, honours a second "last viewed" or show-title sort, and "random" really shuffles.
- Plex Home hubs honour the transient-only and card-count options without dropping any of your rows.
- A custom collection order and Sort as names reach every Plex app's Collections tab, title filters there match accents and alternatives past 500 collections, and concerts from the Music plugin appear in Plex as concert extras on the artist page and in search (thanks buugaas, Refs #1304).

## Jellyfin and Emby

- Jellyfin and Emby Live TV match real Jellyfin: the channel list returns every channel when no limit is given and shows what's on now, program filters (one-sided dates, airing, aired, genres, categories) and sorting apply before paging, POST requests use their body, and count-only requests return just the total.
- Jellyfin and Emby collection lists answer count-only requests with just the total.

## Libraries and calendars

- A smart collection with personal rules (such as "unwatched") keeps its card, date rules work for new list members straight away, and "Added to Ether" now means when a title entered Ether.
- Save as collection keeps your title search and OR groups as they were, and says when a filter can't be saved instead of saving something different.
- Home rows scoped to one library fill from the whole collection, a slow collection no longer keeps healthy rows from appearing, combined libraries keep the curator's order, a partly failed plugin list keeps its last full result, and Vela restarts collection paging after you reorder.

## Beta.5 fixes

- A device that once failed to start a video is no longer stuck on 1080p H.264 without HDR for every later play. The saved failure now expires after seven days and clears as soon as that codec plays. On Intel Quick Sync, VAAPI and Apple hosts, the fallback keeps decoding, scaling and tone mapping on the GPU and only the final encode runs in software. Activity logs say when the fallback applied and why a transcode ran on the CPU (thanks drondeseries, Refs #1463).
- A hardware tone-map speed test that times out under brief load is measured again the next time it's needed, instead of marking the faster route unavailable until restart (Refs #1463).
- Memory use during several concurrent transcodes is much lower: peak heap in our test dropped from about 2 GB to under 700 MB, with fewer garbage collections (thanks drondeseries, Refs #1458).
- Chromecast from Plex keeps recording progress past the first 15 minutes (thanks ashleh, Refs #1462).
- An episode release named "Title Part 2" is no longer accepted for a different episode when that episode is kept whole (thanks oleedv, Refs #1460, #1461).
- Paused streams that release their resources are timed from when the pause began (thanks machetie, Refs #1456).
- Changing Ether's address keeps Sonarr and Radarr working: saving a connection re-registers Ether as a download client, existing streams keep the last working address, and removing a connection removes the download clients Ether added (thanks lordbeavis, Refs #1454).
- Ether prefers a version that fits the viewer's screen when it chooses automatically, and Activity and History show the screen size reported by Plex, Jellyfin and Emby apps.
- When a viewer's connection can't keep up, Ether lowers the quality to what the connection actually delivers, and Activity and History say so in plain words. Slow sources and slow viewer connections are no longer confused.
- Jellyfin and Emby search keeps working when Live TV is turned off or unavailable.
- Silo movie pages no longer fail while a background search refreshes that title's sources.
- Source health in the AI assistant and MCP matches the console, and checking a Stremio connection no longer rewrites its saved link.
- Support recordings are kept until their deadline and sealed then, and finished support ZIPs are listed in the console.
- Activity › Now playing keeps the progress bar visible on streams with several status badges.
- Opening an artist or album from a plugin such as Music no longer fails with a timeout while the plugin runs background work: viewer requests get their own slots, the app shows loading until the tracks are ready, and refused background expansions stop retrying in a loop.
- On PostgreSQL, Ether saves and clears a device's remembered startup failures again (#1463), and automatic subtitle downloads respect the provider pause there too.
- Plex for Android TV (such as the NVIDIA Shield) keeps TrueHD audio when the app says it can pass TrueHD through, instead of converting it to AC3.
- Browsing large libraries holds much less memory: the catalog page cache has a fixed memory budget, repeated metadata is shared, and segment and TMDB caches keep only compact copies (#1458).
- Plugin settings can show a field only when another field has a given value, in the settings drawer and in guided setup (#1464).
- A full AllDebrid account no longer pauses every request to it: Ether treats it as a download limit, keeps playing what the account already holds, and History says the account is full (#1468, thanks natedoggio).
- Silo apps show every episode of long seasons again; Ether used to send only the first 50 episodes, which the apps treat as a failed list.
- Ether removes a TorBox item only when it can tell Ether's own add created it, so items that were already on the account (including another app's) are never deleted after a failed or losing Play (#1469, thanks natedoggio).
- Live TV channels whose decoding keeps falling just behind no longer sound distorted: Ether keeps a little more ready to play after repeated short stalls and makes the fade at each pause much shorter, and support logs now include the channel's source audio format (#1470).
- Searching from Plezy and other Jellyfin or Emby apps stays fast while the library changes in the background, instead of sometimes re-reading every result one by one.
- In a Docker or other memory-capped container, Ether's automatic memory limit now leaves room for video processing, file cache and the system, and is stricter when the container can swap, so the server no longer stalls for seconds while its memory is swapped back in. The startup log says which limit it chose and why; a `GOMEMLIMIT` you set still wins (#1458).
- HDR-to-SDR calibration on Intel and AMD graphics now runs while something else is using the graphics processor instead of timing out, so sessions move off slow CPU tone-mapping once it finishes (#1463).
- Anime releases with dotted names, such as `Show.S01E01.1080p.BluRay`, are no longer rejected as a different episode; the half-episode check now only matches real halves like `01.5` (#1472, thanks natedoggio).
- Every dropdown in the console now uses the same searchable picker, with a proper sheet on phones; the last plain browser dropdowns (library filters, Live TV drawers, Cluster setup, sign-in providers and more) are gone.
- Local folders whose files are symlinks into an approved mount (for example an rclone mount used by Radarr or Sonarr) match Arr's titles again. Files Arr already identified are no longer probed one by one in the background (playback reads a file's details when it is opened), and a background probe no longer holds up Rescan or startup matching. (#1475, thanks drondeseries)
- Sonarr and Radarr connections with more than one root folder now find a small root folder next to a large one. Before, Ether could report it couldn't see the smaller folder and skip its local files. (#1480, thanks drondeseries)
- Creating a cluster now checks that the PostgreSQL account can create tables and that the `pg_trgm` extension is available before Ether restarts. While Ether copies your data to PostgreSQL, the startup screen shows its progress. If the switch fails, the Cluster page says exactly what went wrong and what to change, even after another restart. Before, a database the account couldn't write to made Ether stall and quietly come back on SQLite.
- Plugins can add read-only details to a movie or show page in Vela, such as a parents' guide. Ether keeps those details cached and refreshes them in the background after a page is opened, so the page never waits for a plugin. (#1457, thanks EsmailELBoBDev2)
- A plugin's integration now opens with its own description, the same way MDBList does, so an integration with no settings no longer opens to a bare switch. (#1478)
- Local Folders shows what a scan is doing while it runs (walking, matching, or checking file details with a count) instead of the previous scan's time, and a folder's file and needs-a-look counts update as soon as matching finishes rather than after every file has been checked. (#1479, thanks drondeseries)
- Live TV on Linux hardware decoding no longer runs a deinterlacer on progressive channels, and switches a channel to CPU decoding once if the hardware can't keep up, so audio stays clean on slower NAS GPUs. (#1470, thanks eddieaoneill-sketch)
