import type { Hardware } from "../pages/playback/Hardware";
import type { createFakeServer } from "./server";

const QSV_GEN9_REASON =
  "Quick Sync is not supported on this Intel graphics generation in this build. Switch Hardware acceleration to VA-API.";

const amdPreview: Hardware = {
  os: "linux",
  vendor: "amd",
  ffmpeg: "8.1.3-Jellyfin",
  videoEncoderLimit: 2,
  filtersProbed: true,
  hwaccel: { name: "vaapi", device: "/dev/dri/renderD128", encoders: ["h264_vaapi", "hevc_vaapi"] },
  toneMap: ["vaapi", "zscale"],
  hardwareToneMap: true,
  toneMapDecision: { route: "cpu", output: 1080, cpu: 1.61, gpu: 1.14 },
  colour: ["zscale", "colorspace", "scale"],
  hardwareVerdicts: (
    [
      ["h264", "high", "yuv420p"],
      ["hevc", "main", "yuv420p"],
      ["hevc", "main10", "yuv420p10le"],
      ["av1", "main", "yuv420p10le"],
    ] as const
  ).map(([codec, profile, pixelFormat]) => ({
    operation: "decode",
    codec,
    profile,
    pixelFormat,
    supported: true,
    testing: false,
    reason: "hardware decode/download probe passed",
  })),
};

const nvidiaPreview: Hardware = {
  os: "windows",
  arch: "amd64",
  vendor: "nvidia",
  ffmpeg: "8.1.3-Jellyfin",
  videoEncoderLimit: 4,
  filtersProbed: true,
  hwaccel: { name: "nvenc", encoders: ["h264_nvenc", "hevc_nvenc", "av1_nvenc"] },
  toneMap: ["cuda"],
  hardwareToneMap: true,
  colour: ["scale"],
  enhancement: { backend: "nvenc-ngx", available: true, active: 0 },
};

/**
 * Live hardware re-detection and POST /status/hwaccel/retest support for mock mode.
 * Pass `?hwaccel=gen9` to preview an Intel Gen9 (e.g. UHD 630) Linux Docker host
 * starting on Quick Sync and switching live to VA-API without a restart.
 * Use amd, nvidia or software to preview the transcoding hardware card.
 */
export function installLiveHardwareMock(
  fake: ReturnType<typeof createFakeServer>,
  params: URLSearchParams,
): void {
  if (params.has("hostedHealth")) return;
  const preset = params.get("hwaccel");
  const gen9 = preset === "gen9";
  const preview = preset === "amd" ? amdPreview : preset === "nvidia" ? nvidiaPreview : undefined;
  const encoderLimit = params.get("encoderLimit");
  const manualLimit = encoderLimit === "2" ? 2 : undefined;
  const pending = encoderLimit === "pending";
  const automaticPreview = encoderLimit === "automatic" || pending;
  if (gen9 || preview || preset === "software" || automaticPreview || manualLimit !== undefined) {
    fake.state.config.transcode = {
      ...fake.state.config.transcode,
      hwAccel: gen9 ? "qsv" : (preview?.hwaccel?.name ?? "none"),
      ...(preview ? { maxTranscodes: preview.videoEncoderLimit } : {}),
      ...(automaticPreview ? { maxTranscodes: -1 } : {}),
      ...(manualLimit !== undefined ? { maxTranscodes: manualLimit } : {}),
      ...(gen9 || preset === "amd" ? { vaapiDevice: "/dev/dri/renderD128" } : {}),
    };
  }

  let testingUntil = 0;
  const snapshot = (): Record<string, unknown> => {
    const tc = fake.state.config.transcode ?? {};
    const mode = String(tc.hwAccel ?? "auto").toLowerCase() || "auto";
    const configured = Number(tc.maxTranscodes ?? 2);
    const automatic = configured === -1;
    const device = String(tc.vaapiDevice || "/dev/dri/renderD128");
    const testing = Date.now() < testingUntil;
    const measured =
      automatic &&
      Boolean(preview && (mode === preview.hwaccel?.name || mode === "auto")) &&
      !pending &&
      !testing;
    const limit = automatic ? (measured ? (preview?.videoEncoderLimit ?? 2) : 2) : configured;
    const limitStatus = {
      videoEncoderLimit: limit,
      videoEncoderLimitAutomatic: automatic,
      videoEncoderLimitMeasured: measured,
    };

    if (preview && (mode === preview.hwaccel?.name || mode === "auto")) {
      return {
        ...preview,
        ...limitStatus,
        ...(preset === "amd" && preview.hwaccel ? { hwaccel: { ...preview.hwaccel, device } } : {}),
        ...(testing ? { testing: true } : {}),
      };
    }

    if (gen9) {
      if (mode === "none") {
        return {
          os: "linux",
          arch: "amd64",
          ffmpeg: "8.0.1",
          ...limitStatus,
          filtersProbed: true,
          ...(testing ? { testing: true } : {}),
          toneMap: ["zscale", "opencl"],
          colour: ["zscale", "colorspace", "scale"],
          hwaccel: { name: "none", encoders: ["libx264", "libx265"] },
          reason: "Hardware acceleration is turned off in settings.",
        };
      }
      if (mode === "qsv") {
        return {
          os: "linux",
          arch: "amd64",
          ffmpeg: "8.0.1",
          ...limitStatus,
          filtersProbed: true,
          ...(testing ? { testing: true } : {}),
          toneMap: ["zscale", "opencl"],
          colour: ["zscale", "colorspace", "scale"],
          hwaccel: { name: "none", encoders: ["libx264", "libx265"] },
          reason: QSV_GEN9_REASON,
        };
      }
      if (mode === "vaapi" || mode === "auto") {
        return {
          os: "linux",
          arch: "amd64",
          vendor: "intel",
          ffmpeg: "8.0.1",
          ...limitStatus,
          filtersProbed: true,
          ...(testing ? { testing: true } : {}),
          hardwareToneMap: true,
          toneMap: ["vaapi", "zscale"],
          colour: ["zscale", "colorspace", "scale"],
          hwaccel: {
            name: "vaapi",
            device,
            encoders: ["h264_vaapi", "hevc_vaapi"],
          },
          hardwareVerdicts: [
            {
              operation: "decode",
              codec: "hevc",
              profile: "Main 10",
              pixelFormat: "yuv420p10le",
              supported: true,
              testing: false,
            },
          ],
        };
      }
      return {
        os: "linux",
        arch: "amd64",
        ffmpeg: "8.0.1",
        ...limitStatus,
        filtersProbed: true,
        ...(testing ? { testing: true } : {}),
        toneMap: ["zscale"],
        colour: ["zscale", "colorspace", "scale"],
        hwaccel: { name: "none", encoders: ["libx264", "libx265"] },
        reason: `NVIDIA NVENC could not start on this machine, so video conversion uses the CPU.`,
      };
    }

    if (mode === "none") {
      return {
        os: "darwin",
        arch: "arm64",
        ffmpeg: "8.0.1",
        ...limitStatus,
        filtersProbed: true,
        ...(testing ? { testing: true } : {}),
        toneMap: ["zscale"],
        colour: ["zscale", "colorspace", "scale"],
        hwaccel: { name: "none", encoders: ["libx264", "libx265"] },
        reason: "Hardware acceleration is turned off in settings.",
      };
    }
    if (mode === "auto" || mode === "videotoolbox") {
      return {
        os: "darwin",
        arch: "arm64",
        ffmpeg: "8.0.1",
        ...limitStatus,
        filtersProbed: true,
        ...(testing ? { testing: true } : {}),
        toneMap: ["videotoolbox"],
        colour: ["zscale", "colorspace", "scale"],
        hwaccel: {
          name: "videotoolbox",
          encoders: ["h264_videotoolbox", "hevc_videotoolbox"],
        },
        enhancement: {
          backend: "nvenc-ngx",
          available: false,
          reason: "An NVIDIA RTX GPU and NVEnc are required on this server.",
          active: 0,
        },
      };
    }
    const label =
      mode === "qsv" ? "Intel Quick Sync" : mode === "vaapi" ? "VA-API" : "NVIDIA NVENC";
    return {
      os: "darwin",
      arch: "arm64",
      ffmpeg: "8.0.1",
      ...limitStatus,
      filtersProbed: true,
      ...(testing ? { testing: true } : {}),
      toneMap: ["zscale"],
      colour: ["zscale", "colorspace", "scale"],
      hwaccel: { name: "none", encoders: ["libx264", "libx265"] },
      reason: `${label} is unavailable on this machine, so video conversion uses the CPU.`,
    };
  };

  const original = fake.fetch;
  fake.fetch = async (input, init) => {
    const path = new URL(String(input), window.location.origin).pathname;
    if (path.endsWith("/status/hwaccel/retest") && init?.method === "POST") {
      testingUntil = Date.now() + 250;
      return Response.json({ ok: true });
    }
    if (path.endsWith("/config/transcode") && init?.method === "PUT") {
      const response = await original(input, init);
      if (response.ok) testingUntil = Date.now() + 250;
      return response;
    }
    if (path.endsWith("/status/hwaccel") && (!init?.method || init.method === "GET")) {
      return Response.json({ value: snapshot() });
    }
    const response = await original(input, init);
    if (path.endsWith("/dashboard")) {
      const body = await response.json();
      if (body?.sections) body.sections.hwaccel = snapshot();
      return Response.json(body);
    }
    return response;
  };
}
