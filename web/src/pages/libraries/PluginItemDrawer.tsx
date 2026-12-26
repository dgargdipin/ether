import { ConsoleImage } from "../../components/ConsoleImage";
import { Button, toast } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { t } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import {
  artUrl,
  formatItemDate,
  librariesApi,
  type KindItem,
  type Library,
  type MatchRecord,
  type PluginDetailTarget,
  type PluginItemDetail,
} from "./api";

import { pluginFieldLabel, pluginKindLabel } from "./browser/pluginRuleValue";

/** Seconds as m:ss or h:mm:ss for fields a plugin declares as durations. */
function durationText(v: unknown): string {
  const n = typeof v === "number" ? v : Number(v);
  if (!Number.isFinite(n) || n < 0) return fieldText(v);
  const total = Math.round(n);
  const h = Math.floor(total / 3600);
  const m = Math.floor((total % 3600) / 60);
  const sec = String(total % 60).padStart(2, "0");
  return h > 0 ? `${h}:${String(m).padStart(2, "0")}:${sec}` : `${m}:${sec}`;
}

function fieldText(v: unknown): string {
  if (v === null || v === undefined) return "";
  if (Array.isArray(v)) return v.map(fieldText).filter(Boolean).join(", ");
  if (typeof v === "object") {
    const o = v as Record<string, unknown>;
    return fieldText(o.name ?? o.title ?? "");
  }
  return String(v);
}

/**
 * Plugin item drawer (spec §11): declared fields, children, artwork,
 * the match panel (pin/clear/re-match, §7) and the last resolution.
 */
export function PluginItemDrawer({
  library,
  target,
  onClose,
  onOpenItem,
}: {
  library: Library;
  target: PluginDetailTarget;
  onClose: () => void;
  onOpenItem: (ref: string) => void;
}) {
  const itemRef = "ref" in target ? target.ref : undefined;
  const partKey = "partKey" in target ? target.partKey : undefined;
  const detail = useAsync<PluginItemDetail>(
    (signal) =>
      "partKey" in target
        ? librariesApi.chapter(library.id, target.partKey, signal)
        : librariesApi.item(library.id, target.ref, signal),
    [library.id, itemRef, partKey],
  );
  const [busy, setBusy] = useState(false);
  const data = detail.data;
  const item: KindItem | undefined = data?.item;
  const kind = data?.kind ?? library.kind;
  const matches: MatchRecord[] = data?.matches ?? [];
  const manual = matches.find((m) => m.source === "manual" && m.chosen);

  const matchAction = async (fn: () => Promise<unknown>, done: string) => {
    setBusy(true);
    try {
      await fn();
      await detail.reload();
      toast.success(done);
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Drawer
      open
      onClose={onClose}
      title={item?.title ?? (partKey ? t("Chapter") : t("Item"))}
      size="lg"
      bodyClassName="min-w-0 overflow-x-hidden overflow-y-auto px-4 py-5 sm:px-6"
    >
      {detail.loading && !data ? <LoadingRows /> : null}
      {detail.error ? (
        <ErrorPanel error={detail.error} onRetry={() => void detail.reload()} />
      ) : null}
      {item ? (
        <div className="flex min-w-0 flex-col gap-5">
          <div className="plugin-item-head">
            {artUrl(item) ? (
              <ConsoleImage className="plugin-item-art" src={artUrl(item)} alt="" loading="lazy" />
            ) : null}
            <div>
              <p className="text-sm text-fg-muted">
                {partKey && kind?.media === "book"
                  ? t("Chapter")
                  : pluginKindLabel(
                      item.level,
                      kind?.levels.find((l) => l.key === item.level)?.label,
                    )}
                {formatItemDate(item, kind?.library.dateDisplay)
                  ? ` · ${formatItemDate(item, kind?.library.dateDisplay)}`
                  : ""}
                {item.playable && !item.unavailable ? ` · ${t("Playable")}` : ""}
              </p>
              {item.unavailable ? (
                <section
                  aria-label={t("Not playable yet")}
                  className="mt-4 space-y-3 rounded-xl border border-warning/40 bg-warning/10 p-4"
                >
                  <h3 className="inline-flex rounded-full border border-warning/40 px-3 py-1 text-sm font-semibold">
                    {t("Not playable yet")}
                  </h3>
                  <p className="text-base leading-relaxed text-fg">
                    {item.unavailable.detail || t("This item is currently unavailable.")}
                  </p>
                </section>
              ) : null}
              {item.summary ? <p className="mt-1 text-sm">{item.summary}</p> : null}
            </div>
          </div>

          {kind?.fields?.length ? (
            <section aria-label={t("Details")}>
              <h3>{t("Details")}</h3>
              <dl className="plugin-item-fields">
                {kind.fields.map((f) => {
                  const raw = item.fields?.[f.key];
                  const text =
                    f.type === "duration" && raw !== undefined && raw !== null && raw !== ""
                      ? durationText(raw)
                      : fieldText(raw);
                  if (!text) return null;
                  return (
                    <div key={f.key}>
                      <dt>{pluginFieldLabel(f.key, kind)}</dt>
                      <dd>{text}</dd>
                    </div>
                  );
                })}
              </dl>
            </section>
          ) : null}

          {data?.children?.length ? (
            <section aria-label={t("Inside")}>
              <h3>{t("Inside")}</h3>
              <ul className="plugin-item-children">
                {data.children.map((child) => (
                  <li key={child.ref}>
                    <button type="button" onClick={() => onOpenItem(child.ref)}>
                      {child.title}
                    </button>
                  </li>
                ))}
              </ul>
            </section>
          ) : null}

          {item.art?.length ? (
            <section aria-label={t("Artwork")}>
              <h3>{t("Artwork")}</h3>
              <ul className="plugin-item-children">
                {item.art.map((a) => (
                  <li key={a.role}>
                    <span>
                      {a.role}
                      {a.width ? ` · ${a.width}×${a.height ?? 0}` : ""}
                    </span>
                  </li>
                ))}
              </ul>
            </section>
          ) : null}

          {itemRef && !kind?.metadataOnly && !library.presentations.metadataOnly ? (
            <section aria-label={t("Matching")}>
              <h3>{t("Matching")}</h3>
              <p className="text-sm text-fg-muted">
                {manual
                  ? t("You picked which file this item opens. Ether uses it every time.")
                  : t(
                      "Ether picks the best-matching file automatically. Pick one yourself to keep it.",
                    )}
              </p>
              {matches.length ? (
                <ul className="plugin-match-list">
                  {matches.map((m) => (
                    <li key={m.candidateRef} className={m.chosen ? "is-chosen" : ""}>
                      <div className="min-w-0 flex-1">
                        <p className="plugin-match-ref">{m.candidateRef}</p>
                        <p className="text-xs text-fg-muted">
                          {t("{score}% match", { score: Math.round(m.score * 100) })}
                          {m.source === "manual" ? ` · ${t("Chosen by you")}` : ""}
                          {m.reasons?.length ? ` · ${m.reasons.join("; ")}` : ""}
                        </p>
                      </div>
                      {m.chosen && m.source === "manual" ? (
                        <span className="text-xs">{t("In use")}</span>
                      ) : (
                        <Button
                          size="sm"
                          variant="outline"
                          disabled={busy}
                          onClick={() =>
                            void matchAction(
                              () => librariesApi.pinMatch(library.id, itemRef, m.candidateRef),
                              t("Match saved"),
                            )
                          }
                        >
                          {t("Use this")}
                        </Button>
                      )}
                    </li>
                  ))}
                </ul>
              ) : (
                <p className="text-sm text-fg-muted">{t("No matches yet.")}</p>
              )}
              <div className="mt-3 flex flex-wrap gap-2">
                <Button
                  size="sm"
                  variant="outline"
                  disabled={busy}
                  onClick={() =>
                    void matchAction(
                      () => librariesApi.rematch(library.id, itemRef),
                      t("Matches refreshed"),
                    )
                  }
                >
                  {t("Match again")}
                </Button>
                {manual ? (
                  <Button
                    size="sm"
                    variant="ghost"
                    disabled={busy}
                    onClick={() =>
                      void matchAction(
                        () => librariesApi.clearMatch(library.id, itemRef),
                        t("Your pick was cleared"),
                      )
                    }
                  >
                    {t("Clear my pick")}
                  </Button>
                ) : null}
              </div>
            </section>
          ) : null}

          {itemRef && data?.resolution ? (
            <section aria-label={t("Last played from")}>
              <h3>{t("Last played from")}</h3>
              <p className="plugin-match-ref">
                {fieldText(data.resolution.name) ||
                  fieldText(data.resolution.pattern) ||
                  t("A saved source")}
              </p>
            </section>
          ) : null}
        </div>
      ) : null}
    </Drawer>
  );
}
