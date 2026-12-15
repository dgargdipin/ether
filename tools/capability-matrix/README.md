# Physical-device playback corpus

Build the clips in a new, empty directory on the lab media host after lab access
has been authorized. Run the script from the pinned Ether revision and record
the FFmpeg version alongside the clips. Keep the media on the lab host.

```sh
tools/capability-matrix/build-corpus.sh /path/to/new/lab/media/directory
```

Requires FFmpeg with libx264, libx265, libsvtav1, libvpx and libopus.
The generator produces 20-second clips at 24 fps. The SDR picture is a moving
test pattern. HDR uses moving neutral steps in PQ or HLG, with BT.2020 color
signaling. HEVC and AV1 HDR10 include static mastering and content-light
metadata. The stereo and 5.1 tones differ by channel. SRT and ASS contain a
single visible cue between seconds 2 and 18.

Video variants use the same encoded picture and AAC track in MKV and MP4.
H.264 and HEVC also have MPEG-TS equivalents. The filenames include the
container to keep entries distinct in the library. The audio and subtitle
tests change one track at a time against the H.264 High 1080p picture.

## Dolby Vision source clips

Run the importer on the lab host with FFmpeg, cURL, sha256sum and jq.

```sh
tools/capability-matrix/import-dolby-vision.sh /path/to/lab/media/directory
```

The importer uses Dolby's published [Sol Levante playback test inputs](https://github.com/DolbyLaboratories/dolby-vision-contents/tree/957c53ac160e11ae581aa1f4fe811a8ad6cf27df),
checks the pinned source hashes, stream-copies the first 20 seconds of each
picture, and adds the same stereo tone as the synthetic clips. It checks the
output's Dolby Vision profile and base-layer compatibility before adding it
to the corpus.

## Bitmap subtitles

After the synthetic build, use FFmpeg, cURL, sha256sum and jq to add PGS and
VobSub cues from the [FFmpeg subtitle sample archive](https://samples.ffmpeg.org/sub/).
The importer checks source hashes and places the cues within the 20-second
H.264/AAC baseline clip. It supplies a grayscale palette for the VobSub
sample because the archived index omits one. Matroska carries that palette
in the subtitle track's initialization data. [Matroska VobSub mapping](https://www.matroska.org/technical/codec_specs.html#s_vobsub)

```sh
tools/capability-matrix/import-bitmap-subtitles.sh /path/to/lab/media/directory
```

## Object and lossless audio

Run the audio importer after the synthetic build. It repeats compressed
[FFmpeg FATE](https://fate-suite.ffmpeg.org/) test bitstreams to fit the
20-second H.264 picture and verifies the audio profile and decode. The
TrueHD Atmos source is especially short. Use it to check stream handling and
Atmos signaling. A spatial-rendering comparison needs longer source audio.

```sh
tools/capability-matrix/import-audio.sh /path/to/lab/media/directory
```

## Dolby Vision Profile 7

Run the Profile 7 importer with dovi_tool 2.3.2 and mkvmerge in PATH.

```sh
tools/capability-matrix/import-dolby-vision-7.sh /path/to/lab/media/directory
```

Its pinned FFmpeg FATE source contains one independently coded Profile 7
FEL picture. The importer preserves both layers, converts a copy to MEL
using dovi_tool, and loops each access unit for 20 seconds. Use the clips
to check stream compatibility and Dolby Vision mode. Their static image
does not test enhancement-layer motion or dynamic scene changes.

Record media identity and stream properties with FFprobe. Use the bitstream or
dovi_tool for properties that generic stream probing cannot distinguish.
Software inspection establishes what is in the file. Device measurements
establish how the app handles it.

The lab corpus contains 51 files. Publish it as a Local folders library and
classify unresolved clips as Home Videos. For Jellyfin apps, set the library
type to Home Videos so personal clips are visible in Infuse. Restrict the test
viewer to this library and turn off video conversion for that viewer. Use
Ether's delivery decision to check both stream-copy flags and the original
container before recording a direct-play result. The viewer switch still
allows audio conversion and remuxing.
