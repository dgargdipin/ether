# Physical-device playback results

## Infuse Home Videos PlaybackInfo failure

Infuse 8.5.12 sent `POST /jellyfin/Items/0000000000000001001ff973cafa800e/PlaybackInfo?userId=[redacted-viewer-id]`.
The item ID is a Home Videos local-file rating key, returned as a Jellyfin
`Video`. Infuse sent `MediaSourceId: "4514f85e"` in the body. Ether offered
`4514f85e-1d90-4a1b-b3b7-057cb76cd202`. The shortened ID reached the unknown
source response at `internal/frontends/mediabrowser/playback.go:528`. On the
running lab build, replaying the shortened ID returned 404. Both the full
dashed ID and its compact spelling returned 200.

The original Profile 5 attempt logged effective Dolby Vision as off,
then returned HTTP 409 from the static stream route. On lab revision
`8083190c8`, a replay for the same Profile 5 item with the captured
Infuse profile and iPad identity advertised direct play. An authenticated
range read for the full source returned HTTP 206. The iPad retest on that revision stopped at the live PlaybackInfo 404 and
showed File Not Found. On lab.22 (`e63b2ddae`), Infuse Pro rendered the
original Profile 5 file via the static stream after a live PlaybackInfo 404.
A fresh detail request issued a 32-character source ID. The captured
PlaybackInfo profile replay with that ID returned HTTP 200 and advertised
direct play. After Scan for Changes and Refresh Metadata, the capture
showed the app still sent only the first eight characters in PlaybackInfo
and used the full compact ID in its static request. The branch adds a
PlaybackInfo resolver for unique prefixes within the authorized local item.
On lab.23 (`601113fe7`), the live iPad app again sent eight characters and
received HTTP 200. Its next static request used the full ID and received HTTP
206. Ether logged original video and audio delivery, and Infuse rendered the
Profile 5 picture. The same short request replay advertised direct play with
transcoding disabled. Dolby Vision display mode remains unverified.

| Device | App | Result |
| --- | --- | --- |
| iPad Pro M1, iPadOS 27.2.1 | Infuse 8.5.12 | Infuse Pro rendered the AAC and AC3 H.264 MKVs, the HEVC HDR10 MP4, the Dolby Vision 5, 8.1 and 8.4 MP4s, and the H.264 High and HEVC Main10 4K MP4s with original delivery. HDR/Dolby Vision display mode and audio rendering were unverified. The free tier showed the Pro upgrade screen on the AAC MKV. |
| iPad Pro M1, iPadOS 27.2.1 | Swiftfin 1.7.1 | Rendered the original H.264/AAC MKV and HEVC HDR10 MP4. Also rendered picture from the original Profile 8.4, TrueHD Atmos, ASS, PGS and VobSub clips. SRT subtitles rendered when enabled. HDR/Dolby Vision display, TrueHD Atmos audio rendering, and the other subtitles remain unverified. |
| iPad Pro M1, iPadOS 27.2.1 | Vela 0.3.3 | Rendered the H.264 picture from the original TrueHD Atmos MKV. Ether delivered original TrueHD Atmos. The app reported rendering 7.1.4 PCM with 11 Atmos objects. The device stayed muted. Rendered the original Dolby Vision 7 FEL and MEL samples. The playback overlays reported hardware Dolby Vision 8.1 from Profile 7 for both clips. Native negotiation and playback declarations were captured. |
| iPad Pro M1, iPadOS 27.2.1 | Jellyfin 1.8.0 | The original H.264 High 1080p and HEVC HDR10 MP4s showed advancing frames. HDR10 display mode remains unverified. For Dolby Vision Profile 5, the source is tagged hev1 and the app declared hvc1 or dvh1 for HEVC. Ether marked the selected fMP4 remux unavailable, so the decoder remains unmeasured for Profile 5. The captured iPadOS profile omitted MKV. For the H.264/AAC MKV, Ether chose an MPEG-TS HLS remux but marked it unavailable in PlaybackInfo. Jellyfin stopped before streaming. The branch fixes that response. The remux fix still needs a live retest. |
| iPad Pro M1, iPadOS 27.2.1 | VidHub | The free App Store download requires the existing account password. Installation and playback remain unmeasured. |
| iPhone 12, iOS 18.6.2 | Swiftfin 1.7.1 | Rendered the H.264 High 1080p AAC MKV. Ether delivered both original streams. |
| iPhone 12, iOS 18.6.2 | Infuse 8.5.12 | Setup reached the lab server. Infuse rejected the test-viewer sign-in during entry, so playback remains unmeasured. |
| iPhone 12, iOS 18.6.2 | Vela 0.3.3 | WebDriverAgent timed out during earlier setup. On the final lab.24 retry, it unlocked the iPhone and opened the account picker. The lab Add account action did not expose the sign-in code option. Playback and negotiation remain unmeasured. |
| Samsung Galaxy Tab A11 (SM-X230), Android 16 | Vela 0.3.3 | Tested all 51 clips for original delivery. 40 rendered advancing picture and 11 AV1 or Dolby Vision clips were refused before streaming with conversion disabled. The player reported hardware tone mapping to SDR for HEVC HDR10, HLG and VP9 HDR. SRT, ASS, PGS and VobSub rendered when selected. The native declaration omitted VobSub. Native negotiation and the baseline playback declaration were captured. |
| Amazon Fire TV Stick 4K Plus (AFTMA08C15), Fire OS 8.1.8.6 | Vela 0.3.3 | Rendered advancing H.264 picture with all ten original audio streams. Audio rendering remains unverified. The fixed HDMI route ends at the USB capture stick. Vela’s playback requests for all five Dolby Vision variants were refused before streaming. All six AV1 files rendered advancing picture on HDMI, including 8-bit, 10-bit and HDR10 in MKV and MP4. Vela reported hardware AV1 playback for the SDR 8-bit MP4. H.264 High 1080p and 4K, HEVC Main 1080p and 4K, HEVC HDR10 and HLG rendered from their original MKV, MP4 and TS files. 39 of 51 clips have a result. A lab build swap interrupted the Main10 attempts. Main10, subtitles and VP9 remain unmeasured for this device. The app declared no HDR or Dolby Vision display modes, and Android reported none on the capture path. HDR10 output mode remains unverified. |
| Windows 11, HP EliteDesk | Vela 0.3.3 | Tested all 51 clips. 38 rendered with original delivery, 7 rendered after remux, 4 remuxes were still loading when captured, and 2 were refused before streaming. Rendered advancing picture from original H.264/AAC MKV, both 8-bit and 10-bit SDR AV1 containers, and AV1 HDR10 in MKV and MP4. Vela reported software decoding for the measured SDR AV1 MP4s and 8-bit MKV. Profiles 5 and 8.4 were refused before streaming with video conversion disabled. Profiles 7 FEL, 7 MEL and 8.1 played via an HDR10 base-layer remux. Captured native Windows negotiation and 45 distinct playback requests with AV1 and HDR10, HDR10+ and HLG declarations. On lab.23, Ether omitted the embedded SubRip track and rejected selection of the embedded PGS and VobSub tracks with HTTP 422. On lab.24, SRT, PGS and VobSub rendered after mid-play selection in Windows Vela with original delivery. Replaying the captured Windows capability profile returned HTTP 200 for all three track changes and kept the original URL, selected playback path and source generation. ASS rendered after switching to a remux. VP9 Profile 2 HDR played with software tone mapping to SDR. Ether delivered all ten audio originals with advancing H.264 picture. The app reported 7.1 PCM from the original TrueHD Atmos track with Windows volume at zero. H.264 4K TS played after Ether copied both streams into fMP4 HLS. Original TS support remains unmeasured. H.264 High, HEVC Main and Main10 played at 1080p and 4K from original MKV and MP4. HEVC HDR10 and HLG also played from original MKV and MP4. |
| Fire TV Stick 4K Select, Vega OS 2.1 | Vela 0.3.3 | Captured native negotiation and playback. Vela declared H.264, AAC and MP4 up to 1080p, with no original runtime or subtitle formats. It rendered the test picture from the VobSub MKV after Ether copied both streams into fMP4 HLS. Embedded subtitle rendering remains unverified. Vela stopped before streaming the H.264 MP4 and displayed “Vega requires HTTPS for progressive playback” on the lab HTTP connection. The same H.264 High 1080p MP4 played over the lab’s trusted HTTPS address. HDMI frames advanced and Ether logged original video and audio delivery. |
| tvOS | All apps | Unmeasured. The Basement Apple TV is excluded. |

For Swiftfin AV1 HDR10 on iPad, the captured direct-play profile excludes
AV1. PlaybackInfo returned HTTP 200 with `NoCompatibleStream` and no media
sources because the test viewer has video conversion disabled. Swiftfin
sent no stream request. The decoder remains unmeasured.

The iPad also has Plex 2026.23.1 and Emby 2.2.59 installed. Their dedicated-viewer playback remains unmeasured.

## Shipped capability defaults

Infuse-Direct 8.5.12 on iPadOS sends conversion targets without an original-file
profile. Ether fills that gap with the observed H.264 and HEVC inputs, AAC
and AC3 streams, MP4 and MKV containers, and tested resolutions up to 2160p.
The app rendered originals from the HDR10 and Dolby Vision 5, 8.1 and 8.4
files. These defaults allow those inputs. Display HDR and Dolby Vision modes
remain unverified, as does audio rendering on the muted iPad. The app does
not report its exact iPad model or Infuse Pro entitlement in its playback
request. The fallback therefore matches the reported app version and
iPadOS identity.

Swiftfin and the official Jellyfin app send original-file profiles, which
Ether continues to use. Vela continues to negotiate its native capabilities.
The Vega observations establish 1080p H.264 MP4 playback over HTTPS and the
HTTP restriction for the same file. The Android tablet observation records
VobSub rendering and its omission from Vela's declaration.

The proposed macOS, SenPlayer, Odin, Cedar, VidHub and shared third-party
Apple presets lacked device evidence. Ether follows the app declarations and
ordinary family fallback for those clients. The old names still match saved
owner overrides. VidHub's installation required the existing App Store
account password. The other apps in those proposed presets remain unmeasured.

All other combinations are unmeasured. A paywall or a server refusal provides
no evidence about decoder support. An Ether direct-play decision describes what
it delivered. To establish support, also observe what the app actually plays.
A successful video must show advancing frames. Record HDR or Dolby Vision as
unverified unless display or player diagnostics confirm the mode. Record audio
rendering separately from the original audio codec Ether delivered. Record
subtitle rendering with the test track selected.

For Infuse, publishing this corpus as Home Videos let the app browse the
local personal-video entries over Jellyfin. The Movies presentation resulted
in an empty folder in Infuse even though Ether's Items endpoint returned 46
entries. Ether's debug logs supplied the delivery decision. A scoped wire capture
supplied the request's source ID and device profile.
