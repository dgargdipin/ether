import { ReleaseHealthSection } from "../sources/ReleaseHealthSettings";
import { Badge, Button, EmptyState, Input, Select, toast } from "@braedonsaunders/appkit-ui";
import { Ban, RefreshCw, Undo2 } from "lucide-react";
import { useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { ConfigSection } from "../../components/ConfigSection";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Drawer } from "../../components/Drawer";
import { PagedTable } from "../../components/PagedTable";
import { t, tn } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { formatDateTime, relativeTime } from "../../lib/format";
import { useAsync, useDebouncedValue } from "../../lib/hooks";
import { releaseConsole, type BlockEntry } from "../../lib/releases";
import { releaseTitleHref } from "../libraries/browser/releaseTitleHref";
import { ReleaseHealthBadge } from "./ReleaseHealthBadge";
import { ReleaseName } from "./ReleaseName";
import { pagedTableLabels } from "../../i18n/appkit-labels";

/** Releases Ether will never pick: failed health checks and failovers, plus owner blocks. */
export function BlocklistTab() {
  const [params, setParams] = useSearchParams();
  const key = params.get("key") ?? "";
  const titleName = params.get("title") ?? "";
  const entryId = params.get("entry");
  const [source, setSource] = useState("");
  const [query, setQuery] = useState("");
  const q = useDebouncedValue(query.trim(), 300);
  const state = useAsync(
    (signal) => releaseConsole.blocklist({ key, source, q, limit: 500 }, signal),
    [key, source, q],
  );
  const [busy, setBusy] = useState<string | null>(null);
  const rows = state.data?.items ?? [];
  const entry = rows.find((row) => row.releaseId === entryId);
  const entryParams = (releaseId?: string) => {
    const next = new URLSearchParams(params);
    if (releaseId) next.set("entry", releaseId);
    else next.delete("entry");
    return next;
  };
  const closeEntry = () => setParams(entryParams(), { replace: true, preventScrollReset: true });

  const unblock = async (e: BlockEntry) => {
    setBusy(e.releaseId);
    try {
      await releaseConsole.unblock(e.releaseId);
      toast.success(t("Release unblocked"), {
        description: t("It is health-checked afresh the next time it is a candidate."),
      });
      closeEntry();
      await state.reload();
    } catch (err) {
      toast.error(t("Couldn't unblock"), { description: errorMessage(err) });
    } finally {
      setBusy(null);
    }
  };

  return (
    <section
      aria-label={t("Blocked releases")}
      className="min-w-0 space-y-4 [&_th:nth-child(2)]:w-2/5 lg:[&_th:nth-child(2)]:w-1/2"
    >
      <div className="flex flex-wrap items-center gap-2">
        <Input
          aria-label={t("Search")}
          className="h-8 min-w-0 flex-1 basis-44 sm:max-w-72"
          type="search"
          value={query}
          onChange={(e) => setQuery(e.currentTarget.value)}
          placeholder={t("Title or release name…")}
        />
        <Select
          aria-label={t("Source")}
          className="h-8 min-w-0 max-w-full sm:max-w-48"
          value={source}
          onChange={(e) => setSource(e.target.value)}
        >
          <option value="">{t("All sources")}</option>
          <option value="auto">{t("Automatic")}</option>
          <option value="owner">{t("Blocked by you")}</option>
        </Select>
        {key ? (
          <Button variant="outline" size="sm" className="min-w-0" onClick={() => setParams({})}>
            <span className="truncate">{titleName || key}</span>
            <span className="sr-only">{t("Show every title")}</span>
            <Undo2 size={14} />
          </Button>
        ) : null}
        <Button className="ms-auto" variant="outline" size="sm" onClick={() => void state.reload()}>
          <RefreshCw size={14} /> {t("Refresh")}
        </Button>
      </div>
      {state.error ? (
        <ErrorPanel error={state.error} onRetry={() => void state.reload()} />
      ) : !state.data ? (
        <LoadingRows rows={4} />
      ) : (
        <>
          <PagedTable<BlockEntry>
            rows={rows}
            rowKey={(e) => e.releaseId}
            onRowClick={(e) => setParams(entryParams(e.releaseId), { preventScrollReset: true })}
            pageSize={25}
            labels={pagedTableLabels()}
            defaultSort={{ key: "at", dir: "desc" }}
            empty={
              <EmptyState
                icon={<Ban />}
                title={q || source || key ? t("Nothing matches") : t("Nothing is blocked")}
              />
            }
            columns={[
              {
                key: "title",
                header: t("Title"),
                mobileRole: "primary",
                sortValue: (e) => e.titleName ?? "",
                cell: (e) =>
                  e.titleName && e.titleKey !== "0" ? (
                    <Link
                      to={releaseTitleHref(e.titleKey)}
                      onClick={(event) => event.stopPropagation()}
                      className="font-medium text-fg hover:underline"
                    >
                      {e.titleName}
                    </Link>
                  ) : (
                    <span className="text-fg-muted">{t("Unknown title")}</span>
                  ),
              },
              {
                key: "release",
                header: t("Release"),
                mobileRole: "meta",
                sortValue: (e) => e.name ?? e.releaseId,
                cell: (e) => (
                  <span className="block md:[contain:inline-size]">
                    <Link
                      to={`?${entryParams(e.releaseId)}`}
                      preventScrollReset
                      onClick={(event) => event.stopPropagation()}
                      title={e.name || e.releaseId}
                      className="block hover:underline"
                    >
                      <ReleaseName name={e.name || e.releaseId} />
                    </Link>
                    {e.indexer ? <span className="text-xs text-fg-muted">{e.indexer}</span> : null}
                  </span>
                ),
              },
              {
                key: "reason",
                header: t("Reason"),
                mobileRole: "meta",
                cell: (e) => <span className="text-sm text-fg-muted">{e.reason || "—"}</span>,
              },
              {
                key: "source",
                header: t("Source"),
                mobileRole: "badge",
                sortValue: (e) => e.source,
                cell: (e) =>
                  e.manual ? (
                    <Badge variant="info">{t("You")}</Badge>
                  ) : (
                    <Badge variant="secondary">{t("Automatic")}</Badge>
                  ),
              },
              {
                key: "health",
                header: t("Health"),
                mobileRole: "meta",
                cell: (e) =>
                  e.health?.source === "check" ? <ReleaseHealthBadge health={e.health} /> : "—",
              },
              {
                key: "at",
                header: t("Blocked"),
                mobileRole: "meta",
                sortValue: (e) => e.updatedAt,
                cell: (e) => (
                  <span className="text-fg-muted" title={formatDateTime(e.updatedAt)}>
                    {relativeTime(e.updatedAt)}
                  </span>
                ),
              },
            ]}
          />
          {state.data.total > rows.length ? (
            <p className="text-xs text-fg-muted">
              {tn(
                state.data.total,
                "Showing the newest {shown} of {count} blocked release.",
                "Showing the newest {shown} of {count} blocked releases.",
                { shown: rows.length },
              )}
            </p>
          ) : null}
        </>
      )}
      <Drawer
        open={Boolean(entry)}
        title={entry?.titleName || t("Blocked releases")}
        onClose={closeEntry}
        footer={
          entry ? (
            <Button size="sm" disabled={busy !== null} onClick={() => void unblock(entry)}>
              <Undo2 size={14} /> {t("Unblock")}
            </Button>
          ) : undefined
        }
      >
        {entry ? (
          <div className="space-y-3">
            <ReleaseName name={entry.name || entry.releaseId} className="text-sm" />
            {entry.indexer ? <p className="text-sm text-fg-muted">{entry.indexer}</p> : null}
            {entry.reason ? <p className="text-sm">{entry.reason}</p> : null}
            {entry.health?.source === "check" ? <ReleaseHealthBadge health={entry.health} /> : null}
          </div>
        ) : null}
      </Drawer>
    </section>
  );
}

export function BlocklistSettings({ hidden }: { hidden: boolean }) {
  return (
    <>
      <div hidden={hidden}>
        <ReleaseHealthSection part="blocklist" />
      </div>
      <ConfigSection
        hidden={hidden}
        configKey="resolver"
        endpoint="resolver"
        schemaId="releaseBlocks"
        label={t("Words and groups")}
      />
    </>
  );
}
