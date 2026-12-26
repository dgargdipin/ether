import { Badge, Button } from "@braedonsaunders/appkit-ui";
import { Cpu } from "lucide-react";
import { useState, type ReactNode } from "react";
import apple from "../../assets/brands/apple.svg?no-inline";
import amd from "../../assets/brands/amd.svg?no-inline";
import intel from "../../assets/brands/intel.svg?no-inline";
import nvidia from "../../assets/brands/nvidia.svg?no-inline";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Section } from "../../components/layout";
import { ResponsiveTable } from "../../components/PagedTable";
import { StatusDot } from "../../components/status";
import { msg, t, tn } from "../../i18n";
import { apiFetch } from "../../lib/api";
import { useAsync, useInterval, useMediaQuery, type AsyncState } from "../../lib/hooks";
import { codecLabel, encodeCodecs } from "./hardwareCodecs";
import { Disclosure } from "./PrerollParts";

const hardwareReasons = [
  msg("Hardware acceleration is turned off in settings."),
  msg(
    "Quick Sync is not supported on this Intel graphics generation in this build. Switch Hardware acceleration to VA-API.",
  ),
  msg(
    "Quick Sync is not supported on this Intel graphics generation in this build, and VA-API could not start, so video conversion uses the CPU.",
  ),
  msg("No graphics device was found under /dev/dri, so video conversion uses the CPU."),
  msg("No Intel graphics device was found for Quick Sync, so video conversion uses the CPU."),
  msg("No compatible graphics hardware was detected, so video conversion uses the CPU."),
];

const hardwareReasonPatterns = [
  [
    /^Unknown hardware acceleration setting (.+); video conversion uses the CPU\.$/,
    msg("Unknown hardware acceleration setting {detail}. Video conversion uses the CPU."),
  ],
  [
    /^(.+) is not included in this FFmpeg build, so video conversion uses the CPU\.$/,
    msg("This version of FFmpeg does not include {detail}. Video conversion uses the CPU."),
  ],
  [
    /^Graphics device (.+) was not found, so video conversion uses the CPU\.$/,
    msg("Graphics device {detail} was not found. Video conversion uses the CPU."),
  ],
  [
    /^(.+) could not start on this machine, so video conversion uses the CPU\.$/,
    msg("{detail} could not start on this machine. Video conversion uses the CPU."),
  ],
  [
    /^(.+) is unavailable on this machine, so video conversion uses the CPU\.$/,
    msg("{detail} is unavailable on this machine. Video conversion uses the CPU."),
  ],
  [
    /^Configured FFmpeg path could not be used: (.+)$/s,
    msg("Ether could not use the selected FFmpeg path. {detail}"),
  ],
] as const;

function hardwareReasonText(reason: string): string {
  const exact = hardwareReasons.find((message) => message === reason);
  if (exact) return t(exact);
  for (const [pattern, message] of hardwareReasonPatterns) {
    const detail = reason.match(pattern)?.[1];
    if (detail) return t(message, { detail });
  }
  return reason;
}

export type Hardware = {
  os?: string;
  arch?: string;
  hwaccel?: { name: string; encoders: string[] | null; device?: string };
  /** GPU vendor of the VA-API render node: "intel", "amd", "nvidia". */
  vendor?: string;
  ffmpeg?: unknown;
  reason?: string;
  testing?: boolean;
  error?: string;
  notice?: string;
  noticeInformational?: boolean;
  playbackError?: string;
  filtersProbed?: boolean;
  videoEncoderLimit?: number;
  videoEncoderLimitAutomatic?: boolean;
  videoEncoderLimitMeasured?: boolean;
  hardwareToneMap?: boolean;
  hardwareVerdicts?: {
    operation: string;
    codec: string;
    profile?: string;
    pixelFormat?: string;
    supported: boolean;
    testing: boolean;
    reason?: string;
  }[];
  toneMapDecision?: {
    route: "cpu" | "gpu" | "unavailable";
    output: number;
    cpu?: number;
    gpu?: number;
  };
  toneMap?: string[];
  colour?: string[];
  enhancement?: {
    backend: string;
    setupState?: string;
    available: boolean;
    reason?: string;
    version?: string;
    protocols?: string[];
    active: number;
  };
};

export function automaticEncoderLimitText(data: Hardware | null): string | undefined {
  if (!data?.videoEncoderLimitAutomatic || typeof data.videoEncoderLimit !== "number") return;
  return t("Automatic ({count})", { count: data.videoEncoderLimit });
}

/** True when the server runs on Linux hardware that can use a VA-API render device. */
export function canUseVaapi(hw?: Hardware | null): boolean {
  if (!hw) return false;
  const name = hw.hwaccel?.name;
  if (name === "vaapi" || hw.hwaccel?.device?.startsWith("/dev/dri/")) return true;
  if (hw.os && hw.os !== "linux") return false;
  if (!hw.os) return false;
  return name !== "nvenc" && hw.vendor !== "nvidia";
}

/** True when the server runs on Windows x64 with NVIDIA hardware that can use RTX Video. */
export function canUseRtxVideo(hw?: Hardware | null): boolean {
  if (!hw) return false;
  const enh = hw.enhancement;
  if (
    enh?.available ||
    enh?.setupState === "installing" ||
    enh?.setupState === "checking" ||
    (enh?.active ?? 0) > 0
  ) {
    return true;
  }
  const name = hw.hwaccel?.name;
  if (name === "videotoolbox" || name === "vaapi" || hw.hwaccel?.device?.startsWith("/dev/dri/")) {
    return false;
  }
  if ((hw.os && hw.os !== "windows") || (hw.arch && hw.arch !== "amd64")) {
    return false;
  }
  if (
    enh?.setupState === "unavailable" &&
    enh.reason &&
    /requires.*RTX|cannot detect.*RTX|requires.*Windows/i.test(enh.reason)
  ) {
    return false;
  }
  return name === "nvenc" || (hw.os === "windows" && hw.vendor === "nvidia");
}

export function useHardwareStatus(enabled = true): AsyncState<Hardware | null> {
  const hw = useAsync(
    async (signal) => {
      if (!enabled) return null;
      return (
        (await apiFetch<{ value: Hardware | null }>("/status/hwaccel", { signal })).value ?? {}
      );
    },
    [enabled],
  );
  const fastPoll =
    !hw.error &&
    (Boolean(hw.data?.testing) || Boolean(hw.data?.hardwareVerdicts?.some((v) => v.testing)));
  useInterval(
    () => {
      if (!hw.loading) void hw.reload();
    },
    enabled ? (fastPoll ? 500 : 5000) : null,
  );
  return hw;
}

function BrandMark({ src, color }: { src: string; color: string }) {
  return (
    <span
      aria-hidden
      className="block size-5 bg-current"
      style={{
        color,
        maskImage: `url("${src}")`,
        maskPosition: "center",
        maskSize: "contain",
        maskRepeat: "no-repeat",
        WebkitMaskImage: `url("${src}")`,
        WebkitMaskPosition: "center",
        WebkitMaskSize: "contain",
        WebkitMaskRepeat: "no-repeat",
      }}
    />
  );
}

// VA-API runs on Intel and AMD alike; the server reads the GPU's PCI vendor.
function vendorMark(name: string | undefined, vendor?: string): ReactNode {
  if (name === "vaapi" && vendor === "intel") return <BrandMark src={intel} color="#0071C5" />;
  if (name === "vaapi" && vendor !== "amd") return <Cpu size={18} aria-hidden />;
  switch (name) {
    case "nvenc":
      return <BrandMark src={nvidia} color="#76B900" />;
    case "qsv":
      return <BrandMark src={intel} color="#0071C5" />;
    case "vaapi":
      return <BrandMark src={amd} color="#ED1C24" />;
    case "videotoolbox":
      return <BrandMark src={apple} color="currentColor" />;
    default:
      return <Cpu size={18} aria-hidden />;
  }
}

function vendorLabel(name: string | undefined, vendor?: string): string {
  switch (name) {
    case "videotoolbox":
      return t("Apple VideoToolbox");
    case "nvenc":
      return t("NVIDIA NVENC");
    case "qsv":
      return t("Intel Quick Sync");
    case "vaapi":
      if (vendor === "amd") return t("AMD VA-API");
      if (vendor === "intel") return t("Intel VA-API");
      return t("VA-API");
    default:
      return t("Software only");
  }
}

function toneMapName(path: string): string {
  switch (path) {
    case "zscale":
    case "tonemapx":
      return t("Software");
    case "libplacebo":
      return "libplacebo";
    case "opencl":
      return "OpenCL";
    case "vaapi":
      return "VA-API";
    case "videotoolbox":
      return "VideoToolbox";
    case "cuda":
      return "NVIDIA";
    case "qsv":
      return "Quick Sync";
    default:
      return path;
  }
}

function HardwareField({
  label,
  icon,
  children,
}: {
  label: string;
  icon?: ReactNode;
  children: ReactNode;
}) {
  return (
    <div className={icon ? "relative min-w-0 ps-[2.625rem]" : "min-w-0"}>
      <dt className="text-xs text-fg-muted">
        {icon ? (
          <span className="absolute inset-s-0 top-1/2 grid size-8 -translate-y-1/2 place-items-center rounded-lg bg-bg-subtle text-fg">
            {icon}
          </span>
        ) : null}
        {label}
      </dt>
      <dd className="mt-0.5 break-words text-sm font-medium text-fg">{children}</dd>
    </div>
  );
}

function HardwareRow({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex flex-wrap items-baseline gap-x-4 gap-y-1 border-t border-border-subtle py-2.5">
      <dt className="w-28 shrink-0 text-sm font-medium text-fg">{label}</dt>
      <dd className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 text-sm text-fg-muted">
        {children}
      </dd>
    </div>
  );
}

function ToneMapping({ data }: { data: Hardware }) {
  const paths = [...new Set((data.toneMap ?? []).map(toneMapName))];
  const decision = data.toneMapDecision;
  const speedFormat = new Intl.NumberFormat(undefined, { maximumFractionDigits: 2 });
  const methods = [
    { route: "cpu", label: t("Software"), speed: decision?.cpu, otherSpeed: decision?.gpu },
    {
      route: "gpu",
      label: t("Hardware tone mapping"),
      speed: decision?.gpu,
      otherSpeed: decision?.cpu,
    },
  ];

  return (
    <HardwareRow label={t("HDR → SDR")}>
      {decision ? (
        <>
          {decision.cpu || decision.gpu ? (
            <span className="tabular-nums">{t("{height}p", { height: decision.output })}</span>
          ) : null}
          {methods.map(({ route, label, speed, otherSpeed }) => {
            const selected = decision.route === route;
            if (!speed && !selected && !(route === "gpu" && data.hardwareToneMap)) return null;
            const faster =
              speed && otherSpeed && Math.round(speed * 100) > Math.round(otherSpeed * 100);
            return (
              <Badge
                key={route}
                variant={selected ? "success" : "secondary"}
                className="whitespace-normal"
              >
                {label}
                {speed ? <span className="tabular-nums">{speedFormat.format(speed)}×</span> : null}
                {selected ? <span>· {t("In use")}</span> : null}
                {faster ? <span>· {t("Measured faster")}</span> : null}
              </Badge>
            );
          })}
          {decision.route === "unavailable" ? <span>{t("Unavailable")}</span> : null}
        </>
      ) : paths.length ? (
        <>
          <span>{paths.join(" · ")}</span>
          {data.hardwareToneMap ? (
            <Badge variant="secondary">{t("Hardware tone mapping")}</Badge>
          ) : null}
        </>
      ) : (
        <span>{t("No HDR conversion on this computer.")}</span>
      )}
      {data.hardwareToneMap === false && data.hwaccel?.name && data.hwaccel.name !== "none" ? (
        <span>{t("Hardware HDR tone mapping is unavailable on this device.")}</span>
      ) : null}
    </HardwareRow>
  );
}

function CapabilityTests({ verdicts }: { verdicts: NonNullable<Hardware["hardwareVerdicts"]> }) {
  const isPhone = useMediaQuery("(max-width: 767px)");
  return (
    <div className="border-t border-border-subtle pt-2.5">
      <Disclosure label={t("Capability tests")} flush>
        {isPhone ? (
          <ResponsiveTable
            rows={verdicts}
            rowKey={(_, i) => String(i)}
            ariaLabel={t("Capability tests")}
            columns={[
              {
                key: "test",
                header: t("Test"),
                mobileRole: "primary",
                cell: (verdict) =>
                  verdict.operation === "decode"
                    ? t("Hardware decoding")
                    : t("Hardware tone mapping"),
              },
              {
                key: "result",
                header: t("Result"),
                mobileRole: "badge",
                cell: (verdict) => (
                  <span className="inline-flex items-baseline gap-1.5 text-xs">
                    <StatusDot
                      level={verdict.testing ? "warn" : verdict.supported ? "ok" : "off"}
                      className="size-2"
                    />
                    {verdict.testing
                      ? t("Checking…")
                      : verdict.supported
                        ? t("Available")
                        : t("Unavailable")}
                  </span>
                ),
              },
              {
                key: "format",
                header: t("Format"),
                mobileRole: "meta",
                cell: (verdict) => (
                  <span className="block wrap-anywhere text-xs">
                    {[verdict.codec, verdict.profile, verdict.pixelFormat]
                      .filter(Boolean)
                      .join(" ")}
                    {verdict.reason ? (
                      <span className="mt-0.5 block text-fg-muted">{verdict.reason}</span>
                    ) : null}
                  </span>
                ),
              },
            ]}
          />
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full table-fixed text-start text-xs">
              <thead className="text-fg-muted">
                <tr>
                  <th scope="col" className="w-1/3 pb-2 pe-2 text-start font-medium">
                    {t("Test")}
                  </th>
                  <th scope="col" className="pb-2 pe-2 text-start font-medium">
                    {t("Format")}
                  </th>
                  <th scope="col" className="w-1/4 pb-2 text-start font-medium">
                    {t("Result")}
                  </th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border-subtle border-t border-border-subtle">
                {verdicts.map((verdict, i) => (
                  <tr key={i} className="align-top">
                    <td className="py-2 pe-2">
                      {verdict.operation === "decode"
                        ? t("Hardware decoding")
                        : t("Hardware tone mapping")}
                    </td>
                    <td className="wrap-anywhere py-2 pe-2">
                      {[verdict.codec, verdict.profile, verdict.pixelFormat]
                        .filter(Boolean)
                        .join(" ")}
                      {verdict.reason ? (
                        <p className="mt-0.5 text-fg-muted">{verdict.reason}</p>
                      ) : null}
                    </td>
                    <td className="py-2">
                      <span className="inline-flex items-baseline gap-1.5 wrap-anywhere">
                        <StatusDot
                          level={verdict.testing ? "warn" : verdict.supported ? "ok" : "off"}
                          className="size-2"
                        />
                        {verdict.testing
                          ? t("Checking…")
                          : verdict.supported
                            ? t("Available")
                            : t("Unavailable")}
                      </span>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Disclosure>
    </div>
  );
}

/** Detected transcoding hardware: the graphics vendor, codecs, and HDR paths. */
export function HardwareStatus({ state }: { state?: AsyncState<Hardware | null> } = {}) {
  const own = useHardwareStatus(!state);
  const hw = state ?? own;
  const data = hw.data;
  const [retesting, setRetesting] = useState(false);
  const [retestFailed, setRetestFailed] = useState(false);
  const retest = async () => {
    setRetesting(true);
    setRetestFailed(false);
    try {
      await apiFetch("/status/hwaccel/retest", { method: "POST" });
      await hw.reload();
    } catch {
      setRetestFailed(true);
    } finally {
      setRetesting(false);
    }
  };
  const accel = data?.hwaccel;
  const encoders = accel?.encoders ?? [];
  const none = !accel?.name || accel.name === "none";
  const ffmpeg = typeof data?.ffmpeg === "string" ? data.ffmpeg : "";
  const codecs = encodeCodecs(encoders);
  const vendor = typeof data?.vendor === "string" ? data.vendor : undefined;
  const busy = Boolean(
    retesting || data?.testing || data?.hardwareVerdicts?.some((verdict) => verdict.testing),
  );

  return (
    <Section
      title={t("Transcoding hardware")}

      actions={
        data && !data.error ? (
          <Button variant="secondary" size="sm" disabled={busy} onClick={() => void retest()}>
            {busy ? t("Checking…") : t("Re-test")}
          </Button>
        ) : undefined
      }
    >
      {hw.error && !data ? (
        <ErrorPanel error={hw.error} onRetry={() => void hw.reload()} />
      ) : !data ? (
        <LoadingRows rows={1} />
      ) : data.error ? (
        <p role="alert" className="text-sm text-danger">
          {data.error}
        </p>
      ) : (
        <div>
          {retestFailed ? (
            <p role="alert" className="mb-2 text-sm text-danger">
              {t("Hardware test could not start.")}
            </p>
          ) : null}
          <dl className="flex flex-wrap items-center gap-x-8 gap-y-2 pb-3">
            <HardwareField label={t("Video conversion")} icon={vendorMark(accel?.name, vendor)}>
              {vendorLabel(accel?.name, vendor)}
            </HardwareField>
            {accel?.device ? (
              <HardwareField label={t("Device")}>{accel.device}</HardwareField>
            ) : null}
            {ffmpeg ? <HardwareField label={t("FFmpeg")}>{ffmpeg}</HardwareField> : null}
            {typeof data.videoEncoderLimit === "number" ? (
              <HardwareField label={t("Streams at once")}>
                {automaticEncoderLimitText(data) ??
                  (data.videoEncoderLimit > 0
                    ? new Intl.NumberFormat().format(data.videoEncoderLimit)
                    : t("No limit"))}
                {data.videoEncoderLimitAutomatic && !data.videoEncoderLimitMeasured ? (
                  <span className="block text-xs text-fg-muted">
                    {t("Using the default limit.")}
                  </span>
                ) : null}
              </HardwareField>
            ) : null}
          </dl>
          {none && data.reason ? (
            <p className="pb-2 text-sm text-fg-muted">{hardwareReasonText(data.reason)}</p>
          ) : null}
          <dl>
            <HardwareRow label={t("Encodes")}>
              {codecs.length ? (
                codecs.map((codec) => (
                  <Badge key={codec} variant="secondary">
                    {codecLabel(codec)}
                  </Badge>
                ))
              ) : (
                <span>{t("No hardware encoders detected")}</span>
              )}
              {data.toneMap?.length ? <Badge variant="secondary">{t("HDR10")}</Badge> : null}
            </HardwareRow>
            <ToneMapping data={data} />
          </dl>
          {data.hardwareVerdicts?.length ? (
            <CapabilityTests verdicts={data.hardwareVerdicts} />
          ) : null}
          {data.filtersProbed === false && !data.notice && !data.playbackError ? (
            <p className="mt-2 text-sm text-fg-muted">{t("Optional filters were not read.")}</p>
          ) : null}
          {data.playbackError || data.notice ? (
            data.noticeInformational && !data.playbackError ? (
              <p className="mt-2 text-sm text-fg-muted">{data.notice}</p>
            ) : (
              <p role="alert" className="mt-2 text-sm text-danger">
                {data.playbackError || data.notice}
              </p>
            )
          ) : null}
          {data.enhancement && canUseRtxVideo(data) ? (
            <div
              className="mt-2 border-t border-border-subtle pt-2.5"
              aria-label={t("Server enhancement status")}
            >
              <p className="text-sm font-medium text-fg">
                {t("RTX Video: {status}", {
                  status:
                    data.enhancement.active > 0
                      ? tn(data.enhancement.active, "{count} active", "{count} active")
                      : data.enhancement.available
                        ? t("Ready")
                        : data.enhancement.setupState === "off"
                          ? t("Off")
                          : data.enhancement.setupState === "installing"
                            ? t("Installing runtime")
                            : data.enhancement.setupState === "checking"
                              ? t("Checking support")
                              : t("Unavailable"),
                })}
              </p>
              <p className="mt-1 text-xs text-fg-muted">
                {data.enhancement.available
                  ? t("RTX Video can be used for supported videos.")
                  : data.enhancement.reason ||
                    t("Detected support is verified when an eligible stream starts.")}
                {data.enhancement.version ? ` · ${data.enhancement.version}` : ""}
              </p>
            </div>
          ) : null}
        </div>
      )}
    </Section>
  );
}
