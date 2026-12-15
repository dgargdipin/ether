# Plex playback audio

The universal transcode decision and start requests carry `boostDialog=1`
for Boost Voices and `normalizeLoudness=1` for Normalize Loudness. Plex's
API describes both as server processing. A Plex client log shows it sending
`0` for both when off. `audioBoost` is the separate volume percentage,
and `100` leaves volume unchanged. Ether's stock Plex conformance request
already includes that neutral value. [Plex Server API](https://developer.plex.tv/pms/)
· [Apple TV request log](https://forums.plex.tv/t/4k-movies-stuck-buffering-in-the-new-plex-apps-even-with-direct-play-confirmed/944857)
· [Ether conformance requests](../../internal/conform/plex/plex.go)

Plex support identifies `canNormalizeLoudness` on each audio stream as the
analysis gate. Published PMS stream XML also shows `loudness` in LUFS,
`peak` in dBTP, `lra`, and `threshold`. PMS includes an analysis version
and gain offset of its own. A third-party playback trace shows each toggle
turning audio copy into audio transcode while the video remains a copy.
A published Plex transcoder report also identifies its speech and loudness
filters.
[Audio track enhancements](https://support.plex.tv/articles/audio-track-enhancements-for-video/)
· [PMS stream XML](https://forums.plex.tv/t/audio-track-loudness-analysis-slow-loudnorm-vs-ebur128/944015)
· [Plex transcoder report](https://forums.plex.tv/t/plex-transcoder-crashes-when-dialog-boost-is-enabled-for-eac3-audio/944959)
· [PMS playback traces](https://github.com/current/nuvio-native/blob/main/docs/pms-api.md#6a-plex-pass-audio-dsp--boostdialog--normalizeloudness-issue-266-measured-against-pms-143410903-with-plex-pass)

Ether applies explicit toggles to the same filter chain as the owner audio
settings. Omitted controls use the defaults, and a start request can reuse
controls from its preceding decision. An audio filter may convert audio
without re-encoding compatible video. If only the filter would require video
encoding, the playback planner keeps the video copy.

When playback crosses the watched threshold, Ether queues the played video
source and audio stream on the existing loudness worker. The worker analyzes
it at background read priority, saves the result, and makes it available to
Plex's stream metadata and audio processing from memory. Other audio
tracks and editions become eligible after playback and analysis of their own.
