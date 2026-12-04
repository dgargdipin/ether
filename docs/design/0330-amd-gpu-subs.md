# v0.3.30 AMD Windows acceleration and GPU bitmap subtitles

Status: implementation design for v0.3.30. This work is based on
`preview/v0.3.29` and must not be merged into a v0.3.29 branch.

## Existing pipelines

Ether bundles jellyfin-ffmpeg 8.1.3-1 and inventories encoders, hardware
devices and filters at startup. An encoder family is admitted only after a
one-frame encode succeeds. Source codec/profile/pixel-format tuples are
separately admitted by the bounded asynchronous decode probe; an unknown or
failed tuple keeps hardware encode but uses software decode. Runtime decode or
encode failures retry on the existing software path.

The current accelerators are VideoToolbox, NVENC/CUDA, QSV and VA-API. CUDA,
VideoToolbox and QSV have zero-copy scale paths. VA-API additionally probes
rate-control modes, Main10 scaling, deinterlacing and several HDR tone-map
graphs, then measures real-time speed before admitting a graph. QSV tone-map
graphs are independently demand-probed and cached.

Bitmap subtitle burn-in currently decodes PGS/VobSub/DVB subtitles as a timed
alpha-bearing second input, applies the same crop/scale and timestamp reset as
the picture, then overlays it with `eof_action=pass`. CUDA can keep both inputs
on the GPU with `overlay_cuda`; the other accelerators normally download for a
software `overlay`, although the HDR VA-API path can still tone-map/scale before
that download. All paths retain a complete CPU fallback.

## Capability model

Add `amf` as a Windows encoder family with `h264_amf`, `hevc_amf` and
`av1_amf`. H.264 remains the required admission encoder; HEVC, HEVC Main10 and
AV1 are recorded only when their own probes pass. The probes use the same
conservative AMF VBR/profile baseline as playback rather than trusting driver
names or FFmpeg versions.

Hardware processing is represented by independently probed operations rather
than inferred from the selected encoder:

* decode API and frame format (`d3d11va`/`d3d11`, then `dxva2` as a
  download-capable fallback);
* scale and pixel-format conversion (`vpp_amf` or `scale_d3d11`);
* deinterlace (`bwdif_d3d11`, `yadif_d3d11`, or the existing software `yadif`
  fallback);
* HDR-to-SDR tone mapping (`tonemap_d3d11`, followed by the existing CPU
  mappers when it is unavailable);
* bitmap composition (`overlay_d3d11`, `overlay_vaapi`, `overlay_qsv`, or
  `overlay_vulkan`).

Names in the filter inventory are only candidates. AMF/D3D11 processing
filters execute a short synthetic graph before they are enabled. Hardware
overlay filters must additionally advertise `eof_action` and `repeatlast` in
`-h filter=...` and execute the exact alpha overlay graph on the selected
device. This is required because jellyfin-ffmpeg builds and GPU drivers expose
different subsets and option sets. A missing option or rejected surface format
disables only that operation.

## Filter graphs

The notation below omits rate-control, colour tags and muxer arguments. Exact
filter names are selected from the successful probes in the listed order.

### AMD AMF on Windows

For progressive SDR input with D3D11 decode and D3D11 processing:

```text
-hwaccel d3d11va -hwaccel_output_format d3d11
[video] (vpp_amf | scale_d3d11)=w=W:h=H:format=nv12 [vout]
-c:v h264_amf|hevc_amf|av1_amf
```

Interlaced input adds the probed AMF/D3D11 deinterlacer before scale. If no
hardware deinterlacer passes, the graph downloads and uses
`yadif=mode=send_frame:parity=auto:deint=all`; Ether never scales combed
fields merely because a GPU scaler exists.

HDR-to-SDR uses the first complete admitted graph:

```text
d3d11 decode -> tonemap_d3d11 -> vpp_amf/scale_d3d11 -> AMF encode
software decode -> tonemapx or zscale/tonemap -> AMF upload
```

The D3D11 route must execute successfully and produce BT.709 limited-range
output. Dolby Vision profile 5 remains on the validated RPU-aware `tonemapx`
path. Session count remains governed by Ether's shared `MaxTranscodes`
admission; real-time multi-stream calibration still requires the AMD hardware
matrix at the end of this document.

### Non-NVIDIA bitmap composition

The subtitle branch always preserves alpha and the existing timing contract:

```text
[subtitle] setpts-if-needed,crop-if-needed,scale=W:H,format=alpha-format,
           hardware-upload [sub]
[video]    hardware-scale/tone-map [base]
[base][sub] hardware-overlay=eof_action=pass [vout]
```

Backend-specific preferred graphs are:

```text
VA-API: base VAAPI + subtitle BGRA upload -> overlay_vaapi -> VAAPI encode
QSV:    base QSV   + subtitle BGRA upload -> overlay_qsv   -> QSV encode
AMF:    base D3D11 + subtitle alpha upload    -> overlay_d3d11 -> AMF encode
Vulkan: VAAPI-derived Vulkan base + subtitle RGBA upload -> overlay_vulkan -> VAAPI
```

Every hardware overlay is admitted only when its help exposes the required
EOF/timing behavior and its exact transparent-overlay graph executes on the
selected device. If an overlay cannot carry alpha, its route is denied rather
than replacing transparency with a black subtitle rectangle. Existing software
overlay, crop, scale and PTS reset behavior is the fallback and the reference
output.

### Windows QSV

QSV continues to use `vpp_qsv` for progressive scale/format conversion and
the demand-probed QSV tone mapper. On Windows, D3D11-backed QSV decode and the
probed `deinterlace_qsv`/`vpp_qsv` deinterlace route are allowed. A failed
device graph falls back to software deinterlace/scale while retaining QSV
encode when possible.

## Probe, admission and fallback rules

1. Startup inventories encoders, hwaccels and filters. Empty/failed inventory
   is deny-by-default.
2. Each encoder is executed. AMF H.264 is required; HEVC and AV1 are optional
   and independently recorded. The encoder probes also establish usable rate
   control and 8/10-bit profiles.
3. Decode remains keyed by accelerator, device, codec, profile, pixel format
   and depth. AMF tries D3D11VA first and DXVA2 only when its end-to-end probe
   passes. Unknown capability uses software decode for the current run.
4. Scale, deinterlace, tone-map and overlay graphs are executed with synthetic
   frames. A filter-list match alone never admits a graph.
5. Decode and QSV/VA-API tone-map routes retain their existing demand-only
   admission and caches. AMF processing is admitted at startup by executable
   graph probes, and all backends share normal transcode-slot admission.
6. Runtime hardware decode failure retries with software decode and the same
   hardware encoder. Hardware filter/encoder failure follows the existing
   bounded retry and CPU fallback. No fallback may silently omit a requested
   bitmap subtitle or HDR conversion.
7. The generated filter graph is frozen per run. Late probe results benefit
   only later runs.

## Test plan

Unit tests need no GPU and cover:

* AMF encoder discovery, H.264/HEVC/AV1 independent probe results, Windows
  auto-selection and explicit `amf` fallback;
* D3D11VA and DXVA2 decode argument construction and cache keys;
* AMF/D3D11 scale, deinterlace and HDR graph selection, including every
  missing-filter/probe-failure fallback;
* VA-API, QSV, D3D11 and Vulkan bitmap graphs, alpha format, subtitle crop,
  output-size scaling, PTS reset and `eof_action=pass`;
* software overlay fallback when any required hardware operation is absent;
* rate-control/profile arguments for H.264, HEVC Main/Main10 and AV1;
* runtime error classification so decode retries keep AMF encode and filter or
  encoder rejection reaches the existing CPU retry.

The opt-in hardware test creates a short synthetic video plus timed alpha
bitmap, runs the requested backend graph, checks that enough frames are emitted
and verifies that cue-on/cue-off frames differ. It skips unless
`ETHER_GPU_SUBTITLE_TEST=vaapi|qsv|amf` is set.

Validation matrix:

* Linux lab: identify the DRM vendor and inspect VA-API/Vulkan capabilities;
  run VA-API overlay/scale/tone-map hardware tests when supported.
* `ether-win` lab PC: claim through the lab service; run the QSV scale,
  deinterlace and bitmap-overlay hardware test without changing its Ether
  service.
* AMD Windows tester: see the final section below.
* Repository: touched-package race tests, all Plex golden tests, and
  `golangci-lint --new-from-rev origin/preview/v0.3.29`.

## AMD tester checklist

The Linux lab has an AMD Radeon 680M, but no Windows AMD/AMF hardware is
available. A Windows AMD tester must provide the exact GPU and driver version
and run the bundled 8.1.3-1 binary through these cases:

1. probe and encode H.264, HEVC Main, HEVC Main10 and AV1 (where the GPU
   advertises AV1), in both quality and explicit-bitrate modes;
2. decode H.264, HEVC Main/Main10, VP9 profile 0/2 and AV1 Main through D3D11VA,
   recording which tuples fall back to DXVA2/software;
3. progressive 1080p-to-720p and 4K-to-1080p scale/format conversion;
4. 1080i H.264 and MPEG-2 deinterlace plus scale, checking field order and
   doubled/normal frame-rate behavior;
5. HDR10 and HLG 4K-to-SDR tone mapping, checking BT.709 limited-range tags,
   visible highlight/black detail and real-time speed at one and two concurrent
   transcodes;
6. PGS, VobSub and DVB bitmap burns at time zero and after a seek, with alpha,
   gaps between cues, crop, downscale and HDR tone map combined;
7. forced runtime failures (unsupported decode profile and rejected hardware
   filter) to confirm software-decode/hardware-encode and full CPU fallbacks;
8. a ten-minute seek/resume and an HLS segment boundary through an active cue
   to confirm subtitle timing and no held frame at subtitle EOF.
