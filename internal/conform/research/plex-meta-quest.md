# Plex for Meta Quest

Ether issue [#1089](https://github.com/braedonsaunders/ether/issues/1089) supplies
the product name `Plex for Meta Quest`. The conformance archive has no
Quest capture. The registry also accepts Horizon platform names and headset
device names so the rule works when the client reports its Android base
platform alongside the headset name.

[Plex's Meta Horizon release notes](https://forums.plex.tv/t/plex-for-mobile-tvs-android-ios-android-tv-tvos-beta-release-notes/912796/107)
confirm side-by-side and top-and-bottom 3D playback. Ether uses those layouts
for automatic 3D selection on Quest. Generic 3D tags and multiview formats
remain available through explicit Play Version selection.

[Meta's Horizon OS media guidelines](https://developers.meta.com/vr/documentation/android-apps/media-requirements/)
list AVC and HEVC and recommend up to 4K for regular video. Ether uses a
2160-line ceiling with H.264 and HEVC in MP4 and MKV, AAC audio, and SDR as
conservative defaults. The client can refine the defaults with playback
declarations. AV1 varies by headset generation, and Plex's release notes
do not establish HDR, Dolby Vision, surround passthrough, MVC or MV-HEVC
support. These defaults remain provisional until a Plex request capture and
headset playback test are available.
