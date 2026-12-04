# HDMV navigation

HDMV sessions read BDMV members through `disc.Source`. This works with
already-decrypted folders and image-backed sources. `New` is the engine
factory. `ParseIndex` classifies the individual first-play, top-menu and
title objects, including BD-J entries. Selecting a BD-J start requires the
BD-J engine. A mid-session transfer between the two engines currently
returns an error.

Playlist offsets and marks are resolved on the 45 kHz playlist timeline.
The normal playback broker supplies the feature and background video plans.
Popup scenes retain the feature plan under the overlay. The engine loads the
selected IG PID from the playlist's STN table, including external subpaths,
and passes the active page, overlap groups and focus to the IG renderer.

The IG reader scans up to the first 64 MiB of each selected clip and resolves
one display set at the selected start. Later display-set changes inside a
clip are outside this implementation. Vela v1 reports playback position on
ended/stopped events. Between those reports the engine estimates position
from elapsed time, which affects top-menu resume and PlayItem boundaries if
playback pauses or buffers. Stream-selection commands update the VM's PSRs
(the IG selection is applied to rendering). The broker does not receive the
authored audio, subtitle, angle or secondary-stream changes. Still commands
hold the engine clock and gate natural completion. Vela v1 has no command for
freezing a running video.

The parsers and VM are repository-authored Go under the repository license.
VideoLAN's [libbluray](https://code.videolan.org/videolan/libbluray)
(`LGPL-2.1-or-later`, Petri Hintukainen and contributors) was consulted for
binary layouts and player behavior. The implementation carries no libbluray
source files or runtime dependency, so it introduces no libbluray redistribution
notice. `internal/iso/mpls.go` retains the existing AltMount MIT attribution.
