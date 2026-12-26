import { DashboardPanel } from "@braedonsaunders/appkit-dashboard/primitives";
import { Badge, Skeleton, cn } from "@braedonsaunders/appkit-ui";
import { Server } from "lucide-react";
import type { ReactNode } from "react";
import { t, tn } from "../i18n";
import { api } from "../lib/api";
import { fixed, formatBytes, formatPercent, formatRate } from "../lib/format";
import { useAsync, useInterval } from "../lib/hooks";
import type { LoadSample, SystemLoad } from "../lib/types";
import { Meter } from "./charts";
import { LiveChart, type LivePoint } from "./LiveChart";

/** How often the Overview refreshes load; the server samples every 2 s. */
const LOAD_POLL_MS = 2_000;

function pct(v: number | null | undefined): string {
  return v == null || !Number.isFinite(v) ? "—" : formatPercent(v / 100);
}

/** "NVIDIA GeForce RTX 4080" → "RTX 4080". */
function shortGPUName(name: string): string {
  return name.replace(/^(NVIDIA|AMD|Apple|Intel\(R\))\s+/i, "").replace(/^GeForce\s+/i, "") || name;
}

const PRIMARY = { stroke: "stroke-primary", fill: "fill-primary", swatch: "bg-primary" };

/**
 * One gauge in the Server stack: name, a large live reading and its context
 * on top, the five-minute trace below.
 */
function Instrument({
  label,
  value,
  context,
  chart,
}: {
  label: string;
  value: ReactNode;
  context?: ReactNode;
  chart?: ReactNode;
}) {
  return (
    <div
      role="group"
      aria-label={label}
      className={cn(
        "flex min-h-0 flex-col gap-1.5 py-3 first:pt-0 last:pb-0 @5xl:min-h-auto",
        !chart && "@5xl:justify-center",
      )}
    >
      <div className="flex items-end justify-between gap-3">
        <div className="min-w-0">
          <p className="text-[11px] font-medium uppercase tracking-wide text-fg-subtle">{label}</p>
          <p className="truncate text-2xl font-semibold leading-tight text-fg">{value}</p>
        </div>
        {context ? (
          <div className="min-w-0 shrink text-right text-xs text-fg-muted">{context}</div>
        ) : null}
      </div>
      {chart}
    </div>
  );
}

/**
 * A fixed band in natural card flow. Where the Overview fits the window
 * height the bands share the spare room instead, never below a readable trace.
 */
const chartBox = "h-20 @5xl:h-auto @5xl:min-h-12 @5xl:flex-1";

/**
 * This server's live CPU, memory, network and GPU load as a stack of
 * instruments with five-minute traces, plus what Ether itself is using.
 */
export function ServerPanel({ hwaccel, className }: { hwaccel?: string; className?: string }) {
  const load = useAsync((signal) => api.systemLoad(signal), []);
  useInterval(() => void load.reload(), LOAD_POLL_MS);
  const data = load.data;
  const lastSample = data?.current ?? data?.history.at(-1);
  const failed = Boolean(load.error || data?.error);
  const live = Boolean(lastSample && !failed);
  return (
    <DashboardPanel
      title={t("Server")}
      icon={<Server size={16} />}
      className={className}
      bodyClassName="flex flex-col @5xl:overflow-y-auto"
      actions={
        <span className="flex items-center gap-2">
          {hwaccel ? <Badge variant="secondary">{hwaccel}</Badge> : null}
          <span className="flex items-center gap-1.5 text-xs text-fg-muted">
            <span className={cn("size-1.5 rounded-full", live ? "bg-success" : "bg-fg-subtle")} />
            {live
              ? t("Live")
              : failed
                ? lastSample
                  ? t("Out of date")
                  : t("Unavailable")
                : t("Waiting")}
          </span>
        </span>
      }
    >
      {failed ? (
        <p role="status" className="mb-3 text-sm text-fg-muted">
          {lastSample
            ? t("Refresh failed. Last reading at {time}.", {
                time: new Date(lastSample.at).toLocaleString(),
              })
            : t("Load isn't available.")}
        </p>
      ) : null}
      {data && (lastSample || !failed) ? (
        <Vitals data={data} />
      ) : !failed ? (
        <div className="flex flex-col gap-3 @5xl:flex-1">
          {Array.from({ length: 4 }, (_, i) => (
            <Skeleton key={i} className="h-20 rounded-lg @5xl:min-h-12 @5xl:flex-1" />
          ))}
        </div>
      ) : null}
    </DashboardPanel>
  );
}

function memoryPercent(sample: LoadSample | undefined, total = sample?.memTotal): number | null {
  return sample && total ? (sample.memUsed / total) * 100 : null;
}

function cpuPercent(sample: LoadSample | undefined): number | null {
  if (!sample || (sample.procCpuValid !== undefined && sample.cpuAt === undefined)) return null;
  return sample.cpu;
}

function loadPoint(sample: LoadSample): LivePoint {
  return {
    at: Date.parse(sample.at),
    values: {
      cpu: cpuPercent(sample),
      mem: memoryPercent(sample),
      down: sample.networkValid === false ? null : sample.netRxBps,
      up: sample.networkValid === false ? null : sample.netTxBps,
      gpu: sample.gpu ?? null,
    },
  };
}

function Vitals({ data }: { data: SystemLoad }) {
  const cur = data.current;
  const points = data.history.map(loadPoint);
  const chartData = {
    points,
    end: Date.parse(cur?.at ?? data.history.at(-1)?.at ?? ""),
    intervalSeconds: data.intervalSeconds,
  };
  const memoryTotal = cur?.memTotal ?? data.memTotal;
  const current = cur ? loadPoint(cur).values : {};
  const memory = memoryPercent(cur, memoryTotal);
  const gpu = data.gpus.reduce<(typeof data.gpus)[number] | undefined>(
    (busiest, adapter) =>
      !busiest || (adapter.util ?? -1) > (busiest.util ?? -1) ? adapter : busiest,
    undefined,
  );
  const one = (key: string, label: string) => [{ key, label, ...PRIMARY }];
  const rate = (value: number | null | undefined) => (value == null ? "—" : formatRate(value));
  const net = [
    {
      key: "down",
      label: t("Down"),
      stroke: "stroke-series-down",
      fill: "fill-series-down",
      swatch: "bg-series-down",
    },
    {
      key: "up",
      label: t("Up"),
      stroke: "stroke-series-up",
      fill: "fill-series-up",
      swatch: "bg-series-up",
    },
  ];
  const ether = [
    cur
      ? t("{percent} CPU", { percent: pct(cur.procCpuValid === false ? null : cur.procCpu) })
      : null,
    cur ? formatBytes(cur.procRss) : null,
  ].filter(Boolean);

  return (
    <>
      <div className="flex flex-col divide-y divide-border-subtle @5xl:grid @5xl:min-h-auto @5xl:flex-1 @5xl:auto-rows-[minmax(auto,1fr)]">
        <Instrument
          label="CPU"
          value={pct(current.cpu)}
          context={[
            data.load?.length ? t("load {value}", { value: fixed(data.load[0]!, 2) }) : null,
            tn(data.cores, "{count} core", "{count} cores"),
          ]
            .filter(Boolean)
            .join(" · ")}
          chart={
            <LiveChart
              className={chartBox}
              series={one("cpu", "CPU")}
              {...chartData}
              max={100}
              format={pct}
              area
              ariaLabel={t("CPU use over the last 5 minutes, now {percent}", {
                percent: pct(current.cpu),
              })}
            />
          }
        />
        <Instrument
          label={t("Memory")}
          value={pct(memory)}
          context={
            <>
              {cur
                ? t("{used} of {total}", {
                    used: formatBytes(cur.memUsed),
                    total: formatBytes(memoryTotal),
                  })
                : null}
              {data.swapUsed > 0 ? (
                <span className="block">
                  {t("swap {size}", { size: formatBytes(data.swapUsed) })}
                </span>
              ) : null}
            </>
          }
          chart={
            <LiveChart
              className={chartBox}
              series={one("mem", t("Memory"))}
              {...chartData}
              max={100}
              format={pct}
              area
              ariaLabel={t("Memory in use over the last 5 minutes, now {percent}", {
                percent: memory == null ? t("unknown") : pct(memory),
              })}
            />
          }
        />
        <Instrument
          label={t("Network")}
          value={
            <span className="flex flex-wrap items-baseline gap-x-3">
              <span className="flex items-center gap-1.5">
                <span className="size-2 rounded-full bg-series-down" aria-hidden />
                <span aria-label={t("Download")}>↓</span> {rate(current.down)}
              </span>
              <span className="flex items-center gap-1.5 text-lg text-fg-muted">
                <span className="size-2 rounded-full bg-series-up" aria-hidden />
                <span aria-label={t("Upload")}>↑</span> {rate(current.up)}
              </span>
            </span>
          }
          chart={
            <LiveChart
              className={chartBox}
              series={net}
              {...chartData}
              format={(v) => formatRate(v).replace("—", "0")}
              ariaLabel={
                cur
                  ? t("Network traffic over the last 5 minutes, now {down} down and {up} up", {
                      down: rate(current.down),
                      up: rate(current.up),
                    })
                  : t("Network traffic over the last 5 minutes, now unknown")
              }
            />
          }
        />
        <Instrument
          label={gpu ? `GPU · ${shortGPUName(gpu.name)}` : "GPU"}
          value={gpu ? pct(gpu.util) : "—"}
          context={
            gpu ? (
              gpu.encoder !== undefined || gpu.decoder !== undefined ? (
                <div className="w-32 space-y-1">
                  <Meter
                    value={(gpu.encoder ?? 0) / 100}
                    label={t("Encode")}
                    valueLabel={pct(gpu.encoder)}
                  />
                  <Meter
                    value={(gpu.decoder ?? 0) / 100}
                    label={t("Decode")}
                    valueLabel={pct(gpu.decoder)}
                  />
                </div>
              ) : gpu.memUsed ? (
                gpu.memTotal ? (
                  t("{used} of {total}", {
                    used: formatBytes(gpu.memUsed),
                    total: formatBytes(gpu.memTotal),
                  })
                ) : (
                  t("{used} in use", { used: formatBytes(gpu.memUsed) })
                )
              ) : null
            ) : (
              t("Not reported by this hardware")
            )
          }
          chart={
            gpu || points.some((point) => point.values.gpu != null) ? (
              <>
                <p className="text-xs text-fg-muted">{t("Busiest GPU over time")}</p>
                <LiveChart
                  className={chartBox}
                  series={one("gpu", t("Busiest GPU over time"))}
                  {...chartData}
                  max={100}
                  format={pct}
                  area
                  ariaLabel={t("GPU use over the last 5 minutes, now {percent}", {
                    percent: pct(gpu?.util),
                  })}
                />
              </>
            ) : undefined
          }
        />
      </div>
      <p className="mt-3 flex shrink-0 items-center justify-between gap-2 border-t border-border-subtle pt-3 text-xs text-fg-muted">
        <span>{t("Ether itself")}</span>
        <span className="tabular-nums text-fg">{ether.join(" · ") || "—"}</span>
      </p>
      {data.memoryTargetBytes ? (
        <p className="mt-1 flex shrink-0 items-center justify-between gap-2 text-xs text-fg-muted">
          <span>{t("Ether memory target")}</span>
          <span className="tabular-nums text-fg">{formatBytes(data.memoryTargetBytes)}</span>
        </p>
      ) : null}
    </>
  );
}
