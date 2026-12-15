import { Button, Select, toast } from "@braedonsaunders/appkit-ui";
import { FlaskConical, RotateCcw } from "lucide-react";
import { useLayoutEffect, useMemo, useRef, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { Field } from "../../components/fields";
import { LoadingRows, MutationError } from "../../components/feedback";
import { t } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { errorMessage } from "../../lib/api";
import { flowsApi } from "../../lib/flowsApi";
import { StepTrace } from "./RunTrace";
import type { Catalogue } from "./shared";
import { formatValue } from "./shared";
import type {
  EventTriggerConfig,
  FlowLimits,
  Graph,
  ManualTriggerConfig,
  TestRunRequest,
  TestRunResult,
} from "./types";
import { isTriggerKind, matchEventPattern, nodeKindLabel } from "./types";

/** Flatten a sample payload into readable `a.b = value` rows for the preview. */
function sampleRows(sample: Record<string, unknown>, prefix = ""): [string, unknown][] {
  const rows: [string, unknown][] = [];
  for (const [k, v] of Object.entries(sample)) {
    if (k === "__eventType") continue;
    const path = prefix ? `${prefix}.${k}` : k;
    if (v && typeof v === "object" && !Array.isArray(v))
      rows.push(...sampleRows(v as Record<string, unknown>, path));
    else rows.push([path, v]);
  }
  return rows;
}

/**
 * Dry-run drawer: pick a sample event, run the flow against it, and read the
 * step-by-step trace — which branch each step took and how every condition
 * rule scored. Nothing is sent; side-effecting actions are simulated.
 */
type TestRunDraft = {
  flowId?: string;
  graph: Graph;
  limits?: FlowLimits;
  catalogue: Catalogue;
};

export function TestRunDrawer({
  open,
  onClose,
  ...draft
}: TestRunDraft & {
  open: boolean;
  onClose: () => void;
}) {
  return (
    <Drawer open={open} onClose={onClose} title={t("Test run")} size="xl">
      {open ? <TestRunForm {...draft} /> : null}
    </Drawer>
  );
}

function TestRunForm({ flowId, graph, limits, catalogue }: TestRunDraft) {
  const { locale } = useLocale();
  const samples = useMemo(() => {
    type Sample = {
      key: string;
      label: string;
      nodeLabel: string;
      request: Pick<TestRunRequest, "triggerNodeId" | "event">;
      payload?: Record<string, unknown>;
    };
    const options: Sample[] = [];
    for (const node of graph.nodes) {
      if (node.disabled || !isTriggerKind(node.kind)) continue;
      if (node.kind === "trigger.event") {
        const patterns = (node.config as Partial<EventTriggerConfig> | undefined)?.events ?? [];
        for (const schema of catalogue.events) {
          if (!patterns.some((pattern) => matchEventPattern(pattern, schema.type))) continue;
          options.push({
            key: JSON.stringify([node.id, schema.type]),
            label: schema.label,
            nodeLabel: node.label || node.id,
            request: {
              triggerNodeId: node.id,
              event: { type: schema.type, payload: schema.sample },
            },
            payload: schema.sample,
          });
        }
        continue;
      }
      const inputs = (node.config as Partial<ManualTriggerConfig> | undefined)?.inputs ?? [];
      const payload =
        node.kind === "trigger.manual"
          ? Object.fromEntries(
              inputs
                .filter((input) => input.default != null)
                .map((input) => [input.key, input.default]),
            )
          : undefined;
      options.push({
        key: JSON.stringify([node.id]),
        label: node.label || nodeKindLabel(node.kind),
        nodeLabel: node.id,
        request: { triggerNodeId: node.id },
        payload,
      });
    }
    const counts = new Map<string, number>();
    for (const option of options) counts.set(option.label, (counts.get(option.label) ?? 0) + 1);
    return options.map((option) => ({
      ...option,
      label:
        counts.get(option.label) === 1 ? option.label : `${option.label} · ${option.nodeLabel}`,
    }));
  }, [graph, catalogue, locale]);
  const [sampleKey, setSampleKey] = useState("");
  const sample = samples.find((option) => option.key === sampleKey) ?? samples[0];
  const scope = useMemo(() => ({ flowId, graph, limits, sample }), [flowId, graph, limits, sample]);
  const request = useRef<AbortController | null>(null);
  const [attempt, setAttempt] = useState<{
    scope: typeof scope;
    busy?: boolean;
    error?: unknown;
    result?: TestRunResult;
  }>();
  useLayoutEffect(() => () => request.current?.abort(), [scope]);

  const current = attempt?.scope === scope ? attempt : undefined;
  const rows = sample?.payload ? sampleRows(sample.payload).slice(0, 14) : [];

  const run = async () => {
    if (!sample) return;
    request.current?.abort();
    const controller = new AbortController();
    request.current = controller;
    setAttempt({ scope, busy: true });
    try {
      const req = { dryRun: true, graph, limits, ...sample.request };
      const result = flowId
        ? await flowsApi.testRun(flowId, req, controller.signal)
        : await flowsApi.testDraft(req, controller.signal);
      if (!controller.signal.aborted) setAttempt({ scope, result });
    } catch (e) {
      if (controller.signal.aborted) return;
      setAttempt({ scope, error: e });
      toast.error(errorMessage(e));
    }
  };

  return (
    <div className="space-y-5">
      <p className="text-sm text-fg-muted">
        {t(
          "Runs the flow against a realistic sample event. Messages aren't sent and streams aren't stopped — you just see exactly what would happen.",
        )}
      </p>
      {sample ? (
        <Field label={t("Pretend this happened")}>
          <Select
            aria-label={t("Sample event")}
            value={sample.key}
            onChange={(e) => setSampleKey(e.target.value)}
          >
            {samples.map((option) => (
              <option key={option.key} value={option.key}>
                {option.label}
              </option>
            ))}
          </Select>
        </Field>
      ) : (
        <p className="text-sm text-fg-muted">
          {t("No sample is available for the enabled triggers.")}
        </p>
      )}
      {rows.length > 0 ? (
        <div className="rounded-xl border border-border bg-bg-subtle/60 px-3.5 py-3">
          <p className="mb-2 text-xs font-semibold uppercase tracking-wide text-fg-subtle">
            {t("The sample moment")}
          </p>
          <dl className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs">
            {rows.map(([k, v]) => (
              <div key={k} className="contents">
                <dt className="font-mono text-fg-subtle">{k}</dt>
                <dd className="min-w-0 truncate text-fg" title={formatValue(v)}>
                  {formatValue(v)}
                </dd>
              </div>
            ))}
          </dl>
        </div>
      ) : null}
      <Button onClick={() => void run()} disabled={!sample || current?.busy}>
        {current?.result ? <RotateCcw size={15} /> : <FlaskConical size={15} />}
        {current?.result ? t("Run again") : t("Run the test")}
      </Button>
      <MutationError error={current?.error} />
      {current?.busy ? (
        <LoadingRows rows={3} />
      ) : current?.result ? (
        <>
          {current.result.noMatch ? (
            <p className="text-sm text-fg-muted">{t("This sample did not match the trigger.")}</p>
          ) : null}
          <StepTrace
            run={current.result.run}
            steps={current.result.steps}
            graph={graph}
            catalogue={catalogue}
          />
        </>
      ) : null}
    </div>
  );
}
