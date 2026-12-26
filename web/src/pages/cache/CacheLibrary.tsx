import {
  Badge,
  Button,
  Input,
  Popover,
  Select,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  cn,
} from "@braedonsaunders/appkit-ui";
import { ArrowDown, ArrowDownUp, ArrowUp, Search, SlidersHorizontal, Upload } from "lucide-react";
import { useEffect, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { t } from "../../i18n";
import { apiFetch, ApiError } from "../../lib/api";
import { formatBytes, formatDateTime, formatNumber } from "../../lib/format";
import { useAsync, useDebouncedValue, useInterval, useMediaQuery } from "../../lib/hooks";

const base = "/cache/vault";
type SourceKind = "indexer" | "removed" | "upload" | "import" | "legacy" | "";
type Release = {
  key: string;
  titleKey?: string;
  title?: string;
  name: string;
  kind: string;
  size: number;
  added: string;
  lastUsed: string;
  uses: number;
  health: string;
  source: string;
  sourceName?: string;
  sourceKind?: SourceKind;
};
type SortKey = "name" | "kind" | "size" | "added" | "lastUsed" | "uses" | "health" | "source";
type SortDir = "asc" | "desc";
type Page = { rows: Release[]; nextCursor?: string; searchTruncated?: boolean };
type Progress = {
  id: string;
  state: "running" | "done" | "failed";
  imported: number;
  failed: number;
};

function defaultSortDir(key: SortKey): SortDir {
  return key === "lastUsed" || key === "added" || key === "size" || key === "uses" ? "desc" : "asc";
}

function health(value: string) {
  if (value === "failed") return t("Failed");
  if (value === "incomplete") return t("Incomplete");
  return value === "ok" ? t("Healthy") : value === "dead" ? t("Unavailable") : t("Unknown");
}

function formatLastUsed(value: string) {
  return value && !value.startsWith("0001") ? formatDateTime(value) : "—";
}

function sourceLabel(r: Release) {
  switch (r.sourceKind) {
    case "removed":
      return t("Removed indexer");
    case "upload":
      return t("Uploaded");
    case "import":
      return t("Imported");
    case "legacy":
      return t("Legacy cache");
    case "indexer":
      return r.sourceName || t("Removed indexer");
    default:
      return r.sourceName || "—";
  }
}

function fields(r: Release) {
  return [
    [t("Name"), r.name],
    [t("Kind"), r.kind === "usenet" ? t("Usenet") : t("Torrent")],
    [t("Size"), formatBytes(r.size)],
    [t("Added"), formatDateTime(r.added)],
    [t("Last used"), formatLastUsed(r.lastUsed)],
    [t("Uses"), formatNumber(r.uses)],
    [t("Health"), <Badge variant="secondary">{health(r.health)}</Badge>],
    [t("Source"), sourceLabel(r)],
  ] as const;
}

export function CacheLibrary({
  importOpen,
  onImportOpenChange,
}: {
  importOpen?: boolean;
  onImportOpenChange?: (open: boolean) => void;
} = {}) {
  const [search, setSearch] = useState(""),
    [kind, setKind] = useState(""),
    [status, setStatus] = useState("");
  const [sort, setSort] = useState<{ key: SortKey; dir: SortDir }>({
    key: "lastUsed",
    dir: "desc",
  });
  const [controlsOpen, setControlsOpen] = useState(false);
  const compact = useMediaQuery("(max-width: 767px)");
  const query = useDebouncedValue(search, 200);
  const [pages, setPages] = useState<string[]>([""]);
  const [releasePages, setReleasePages] = useState<string[]>([""]);
  const [releaseKey, setReleaseKey] = useState("");
  const [row, setRow] = useState<Release | null>(null),
    [localImporting, setLocalImporting] = useState(false);
  const [busy, setBusy] = useState(false),
    [error, setError] = useState<unknown>(null),
    [confirm, setConfirm] = useState("");
  const importing = importOpen ?? localImporting;
  const setImporting = (next: boolean) => {
    if (next) reset();
    onImportOpenChange?.(next);
    if (importOpen === undefined) setLocalImporting(next);
  };
  useEffect(() => {
    if (importOpen) reset();
  }, [importOpen]);
  useEffect(() => {
    if (!compact && controlsOpen) setControlsOpen(false);
  }, [compact, controlsOpen]);
  const list = useAsync(
    (signal) =>
      apiFetch<Page>(
        base +
          "/releases?" +
          new URLSearchParams({
            group: "title",
            q: query,
            kind,
            health: status,
            sort: sort.key,
            dir: sort.dir,
            cursor: pages.at(-1) ?? "",
            limit: "50",
          }),
        { signal },
      ),
    [query, kind, status, sort.key, sort.dir, pages],
  );
  const releases = useAsync(
    (signal) =>
      row?.titleKey
        ? apiFetch<Page>(
            base +
              "/releases?" +
              new URLSearchParams({
                title: row.titleKey,
                cursor: releasePages.at(-1) ?? "",
                limit: "25",
              }),
            { signal },
          )
        : Promise.resolve(null),
    [],
    JSON.stringify([row?.titleKey, releasePages.at(-1)]),
  );
  const releaseRows = row?.titleKey ? (releases.data?.rows ?? []) : row ? [row] : [];
  const release = releaseRows.find((entry) => entry.key === releaseKey) ?? releaseRows[0];
  const drawerTitle = row?.title || row?.name;
  const selectedRowKey = row?.titleKey || row?.key;
  const releaseReady = !row?.titleKey || (!releases.loading && !releases.error);

  function changeReleasePage(next: string[]) {
    reset();
    setReleaseKey("");
    setReleasePages(next);
  }

  function openTitle(r: Release) {
    changeReleasePage([""]);
    setRow(r);
  }

  const [path, setPath] = useState(""),
    [file, setFile] = useState<File | null>(null),
    [job, setJob] = useState("");
  const progress = useAsync(
    (signal) =>
      job
        ? apiFetch<Progress>(base + "/import/" + encodeURIComponent(job), { signal })
        : Promise.resolve(null),
    [job],
  );
  const current = progress.data?.id === job ? progress.data : null;
  const jobExpired = progress.error instanceof ApiError && progress.error.status === 404;
  const tracking = !!job && !jobExpired && (!current || current.state === "running");
  useInterval(() => void progress.reload(), tracking ? 1500 : null);
  useEffect(() => {
    if (current && current.state !== "running") void list.reload();
  }, [current?.state, current?.id, list.reload]);

  function reset() {
    setError(null);
    setConfirm("");
  }

  function toggleSort(key: SortKey) {
    setSort((currentSort) =>
      currentSort.key === key
        ? { key, dir: currentSort.dir === "asc" ? "desc" : "asc" }
        : { key, dir: defaultSortDir(key) },
    );
    setPages([""]);
  }

  function selectSort(key: SortKey) {
    setSort((currentSort) =>
      currentSort.key === key ? currentSort : { key, dir: defaultSortDir(key) },
    );
    setPages([""]);
  }

  function flipSortDir() {
    setSort((currentSort) => ({
      key: currentSort.key,
      dir: currentSort.dir === "asc" ? "desc" : "asc",
    }));
    setPages([""]);
  }

  async function act(action: "check" | "remove" | "import", release?: Release) {
    setBusy(true);
    setError(null);
    try {
      if (action === "import") {
        let body: FormData | string = JSON.stringify({ path: path.trim() });
        if (file) {
          body = new FormData();
          body.append("file", file);
        }
        const result = await apiFetch<{ id: string }>(base + "/import", { method: "POST", body });
        setJob(result.id);
      } else if (release) {
        const url = base + "/" + encodeURIComponent(release.key);
        if (action === "check") {
          const result = await apiFetch<{ health: string }>(url + "/check", { method: "POST" });
          if (!row?.titleKey) setRow({ ...release, health: result.health });
        } else {
          await apiFetch(url, { method: "DELETE" });
          setConfirm("");
          if (!row?.titleKey) setRow(null);
        }
        await Promise.all([list.reload(), releases.reload()]);
      }
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  const columns: { key: SortKey; label: string }[] = [
    { key: "name", label: t("Title") },
    { key: "kind", label: t("Kind") },
    { key: "size", label: t("Size") },
    { key: "added", label: t("Added") },
    { key: "lastUsed", label: t("Last used") },
    { key: "uses", label: t("Uses") },
    { key: "health", label: t("Health") },
    { key: "source", label: t("Source") },
  ];
  const sortOptions = columns.map((col) => ({ value: col.key, label: col.label }));
  const kindOptions = [
    { value: "", label: t("All kinds") },
    { value: "usenet", label: t("Usenet") },
    { value: "torrent", label: t("Torrent") },
  ];
  const healthOptions = [
    { value: "", label: t("Any health") },
    ...["ok", "unknown", "dead", "incomplete", "failed"].map((value) => ({
      value,
      label: health(value),
    })),
  ];
  const activeFilterCount = (kind ? 1 : 0) + (status ? 1 : 0);
  const hasCustomControls = activeFilterCount > 0 || sort.key !== "lastUsed" || sort.dir !== "desc";

  return (
    <section className="overflow-hidden rounded-xl border border-border bg-surface">
      <div
        className={cn(
          "flex items-center border-b border-border",
          compact ? "flex-nowrap gap-2 p-3" : "flex-wrap gap-3 p-4",
        )}
      >
        <div className={cn("relative min-w-0 flex-1", !compact && "sm:min-w-48")}>
          <Search
            size={14}
            className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-fg-subtle"
          />
          <Input
            className="pl-9 max-md:h-10"
            aria-label={t("Search releases")}
            placeholder={t("Search releases")}
            value={search}
            onChange={(e) => {
              setSearch(e.target.value);
              setPages([""]);
            }}
          />
        </div>
        {compact ? (
          <Popover
            open={controlsOpen}
            onOpenChange={setControlsOpen}
            align="end"
            className="w-72 max-w-[calc(100vw-2rem)] p-3"
            trigger={
              <Button
                type="button"
                variant="outline"
                size="sm"
                aria-haspopup="dialog"
                aria-expanded={controlsOpen}
                aria-label={t("Filter")}
                className={cn(
                  "h-10 shrink-0 gap-1.5 px-3",
                  (controlsOpen || hasCustomControls) && "border-primary/40 bg-primary-subtle",
                )}
                onClick={() => setControlsOpen((o) => !o)}
              >
                <SlidersHorizontal size={14} aria-hidden />
                <span>{t("Filter")}</span>
                {activeFilterCount > 0 ? (
                  <Badge
                    variant="default"
                    className="h-5 min-w-5 justify-center px-1.5 text-[11px]"
                  >
                    {activeFilterCount}
                  </Badge>
                ) : null}
              </Button>
            }
          >
            <div className="space-y-3">
              <div className="space-y-1">
                <div className="text-xs font-medium text-fg-muted">{t("Kind")}</div>
                <ToolbarPicker
                  value={kind}
                  ariaLabel={t("Kind")}
                  searchable={false}
                  matchWidth
                  className="w-full justify-between"
                  onChange={(v) => {
                    setKind(v);
                    setPages([""]);
                  }}
                  options={kindOptions}
                />
              </div>
              <div className="space-y-1">
                <div className="text-xs font-medium text-fg-muted">{t("Health")}</div>
                <ToolbarPicker
                  value={status}
                  ariaLabel={t("Health")}
                  searchable={false}
                  matchWidth
                  className="w-full justify-between"
                  onChange={(v) => {
                    setStatus(v);
                    setPages([""]);
                  }}
                  options={healthOptions}
                />
              </div>
              <div className="space-y-1">
                <div className="text-xs font-medium text-fg-muted">{t("Sort by")}</div>
                <div className="flex items-center gap-1.5">
                  <ToolbarPicker
                    ariaLabel={t("Sort by")}
                    value={sort.key}
                    options={sortOptions}
                    searchable={false}
                    className="min-w-0 flex-1 justify-between"
                    onChange={(v) => selectSort(v as SortKey)}
                    trigger={
                      <span className="inline-flex min-w-0 items-center gap-1.5">
                        <ArrowDownUp size={14} className="shrink-0 text-fg-muted" aria-hidden />
                        <span className="truncate">
                          {sortOptions.find((o) => o.value === sort.key)?.label ?? t("Sort by")}
                        </span>
                      </span>
                    }
                  />
                  <Button
                    type="button"
                    variant="outline"
                    size="icon"
                    className="size-10 shrink-0"
                    aria-label={t("Order")}
                    onClick={flipSortDir}
                  >
                    {sort.dir === "asc" ? <ArrowUp size={15} /> : <ArrowDown size={15} />}
                  </Button>
                </div>
              </div>
              {hasCustomControls ? (
                <div className="flex justify-end border-t border-border pt-2">
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    onClick={() => {
                      setKind("");
                      setStatus("");
                      setSort({ key: "lastUsed", dir: "desc" });
                      setPages([""]);
                    }}
                  >
                    {t("Reset")}
                  </Button>
                </div>
              ) : null}
            </div>
          </Popover>
        ) : (
          <>
            <ToolbarPicker
              value={kind}
              ariaLabel={t("Kind")}
              onChange={(v) => {
                setKind(v);
                setPages([""]);
              }}
              options={kindOptions}
            />
            <ToolbarPicker
              value={status}
              ariaLabel={t("Health")}
              onChange={(v) => {
                setStatus(v);
                setPages([""]);
              }}
              options={healthOptions}
            />
            <Button variant="secondary" onClick={() => setImporting(true)}>
              <Upload size={15} />
              {t("Import an existing setup")}
            </Button>
          </>
        )}
      </div>
      {list.error ? (
        <div className="p-4">
          <ErrorPanel error={list.error} onRetry={list.reload} />
        </div>
      ) : list.loading && !list.data ? (
        <div className="p-4">
          <LoadingRows />
        </div>
      ) : compact ? (
        list.data?.rows?.length ? (
          <ul className="divide-y divide-border">
            {list.data.rows.map((r) => {
              const source = sourceLabel(r);
              return (
                <li key={r.titleKey || r.key}>
                  <button
                    type="button"
                    className={cn(
                      "block w-full space-y-1.5 p-4 text-left",
                      (r.titleKey || r.key) === selectedRowKey && "bg-primary/5",
                    )}
                    onClick={() => openTitle(r)}
                  >
                    <span className="block truncate font-medium">{r.title || r.name}</span>
                    <span className="flex flex-wrap items-center gap-2 text-xs text-fg-muted">
                      <span>
                        {r.kind === "usenet" ? t("Usenet") : t("Torrent")} · {formatBytes(r.size)}
                        {source !== "—" ? <> · {source}</> : null}
                      </span>
                      <Badge variant="secondary">{health(r.health)}</Badge>
                    </span>
                    <span className="flex flex-wrap items-center justify-between gap-2 text-xs text-fg-subtle">
                      <span>{formatLastUsed(r.lastUsed)}</span>
                      <span className="tabular-nums">
                        {t("Uses")}: {formatNumber(r.uses)}
                      </span>
                    </span>
                  </button>
                </li>
              );
            })}
          </ul>
        ) : (
          <div className="px-4 py-10 text-center text-sm text-fg-muted">
            {t("No releases found")}
          </div>
        )
      ) : (
        <Table containerClassName="rounded-none border-0 shadow-none">
          <TableHeader>
            <TableRow noAnimate>
              {columns.map((col) => {
                const active = sort.key === col.key;
                return (
                  <TableHead
                    key={col.key}
                    aria-sort={active ? (sort.dir === "asc" ? "ascending" : "descending") : "none"}
                  >
                    <button
                      type="button"
                      onClick={() => toggleSort(col.key)}
                      aria-label={t("Sort by {column}", { column: col.label })}
                      className={cn(
                        "inline-flex items-center gap-1 whitespace-nowrap rounded-sm uppercase tracking-wide transition-colors hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50",
                        active && "text-fg",
                      )}
                    >
                      {col.label}
                      {active ? (
                        sort.dir === "asc" ? (
                          <ArrowUp className="size-3" aria-hidden />
                        ) : (
                          <ArrowDown className="size-3" aria-hidden />
                        )
                      ) : null}
                    </button>
                  </TableHead>
                );
              })}
            </TableRow>
          </TableHeader>
          <TableBody>
            {list.data?.rows?.map((r) => (
              <TableRow
                aria-selected={(r.titleKey || r.key) === selectedRowKey || undefined}
                className={cn(
                  "cursor-pointer",
                  (r.titleKey || r.key) === selectedRowKey && "bg-primary/5",
                )}
                key={r.titleKey || r.key}
                onClick={() => openTitle(r)}
              >
                {fields(r).map(([h, v], i) => (
                  <TableCell key={h} className="whitespace-nowrap">
                    {i === 0 ? (
                      <button
                        type="button"
                        className="max-w-96 truncate font-medium"
                        title={r.title || r.name}
                      >
                        {r.title || r.name}
                      </button>
                    ) : (
                      v
                    )}
                  </TableCell>
                ))}
              </TableRow>
            ))}
            {!list.data?.rows?.length && (
              <TableRow>
                <TableCell colSpan={8} className="py-10 text-center text-fg-muted">
                  {t("No releases found")}
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
      )}
      {list.data?.searchTruncated && (
        <p className="border-t border-border px-4 py-3 text-sm text-fg-muted">
          {t("Refine your search")}
        </p>
      )}
      {(pages.length > 1 || list.data?.nextCursor) && (
        <div className="flex justify-end gap-2 border-t border-border p-3">
          <Button
            disabled={list.loading || pages.length === 1}
            onClick={() => setPages(pages.slice(0, -1))}
          >
            {t("Previous")}
          </Button>
          <Button
            disabled={list.loading || !list.data?.nextCursor}
            onClick={() => setPages([...pages, list.data!.nextCursor!])}
          >
            {t("Next")}
          </Button>
        </div>
      )}
      <Drawer
        open={!!row}
        onClose={() => {
          if (!busy) setRow(null);
        }}
        title={drawerTitle}
        footer={
          release && releaseReady ? (
            <>
              {release.kind !== "usenet" ? (
                <Button
                  variant="secondary"
                  size="sm"
                  disabled={busy}
                  onClick={() =>
                    confirm === release.key ? void act("remove", release) : setConfirm(release.key)
                  }
                >
                  {confirm === release.key ? t("Confirm removal") : t("Remove")}
                </Button>
              ) : null}
              <Button size="sm" disabled={busy} onClick={() => void act("check", release)}>
                {t("Check now")}
              </Button>
            </>
          ) : undefined
        }
      >
        <div className="space-y-4">
          {row?.titleKey && releases.loading ? (
            <LoadingRows />
          ) : releases.error && row?.titleKey ? (
            <ErrorPanel error={releases.error} onRetry={releases.reload} />
          ) : release ? (
            <>
              {releaseRows.length > 1 ? (
                <label className="grid gap-1 text-sm">
                  {t("Release")}
                  <Select
                    value={release.key}
                    disabled={busy}
                    onChange={(event) => {
                      reset();
                      setReleaseKey(event.currentTarget.value);
                    }}
                  >
                    {releaseRows.map((entry) => (
                      <option key={entry.key} value={entry.key}>
                        {entry.name}
                      </option>
                    ))}
                  </Select>
                </label>
              ) : release.name !== drawerTitle ? (
                <h3 className="break-words text-sm font-medium">{release.name}</h3>
              ) : null}
              <dl className="space-y-2 text-sm">
                {fields(release)
                  .slice(1)
                  .map(([label, value]) => (
                    <div key={label} className="flex flex-wrap justify-between gap-2">
                      <dt className="text-fg-muted">{label}</dt>
                      <dd className="min-w-0 break-words">{value}</dd>
                    </div>
                  ))}
              </dl>
            </>
          ) : null}
          {row?.titleKey && (releasePages.length > 1 || releases.data?.nextCursor) && (
            <div className="flex justify-end gap-2">
              <Button
                disabled={busy || releases.loading || releasePages.length === 1}
                onClick={() => changeReleasePage(releasePages.slice(0, -1))}
              >
                {t("Previous")}
              </Button>
              <Button
                disabled={busy || releases.loading || !releases.data?.nextCursor}
                onClick={() => changeReleasePage([...releasePages, releases.data!.nextCursor!])}
              >
                {t("Next")}
              </Button>
            </div>
          )}
          <ErrorPanel error={error} />
        </div>
      </Drawer>
      <Drawer
        open={importing}
        onClose={() => {
          if (!busy) setImporting(false);
        }}
        title={t("Import an existing setup")}
      >
        <div className="space-y-5">
          <label className="block space-y-2 text-sm">
            <span>{t("SABnzbd, NZBGet or folder path")}</span>
            <Input value={path} disabled={!!file} onChange={(e) => setPath(e.target.value)} />
          </label>
          <label className="block space-y-2 text-sm">
            <span>{t("ZIP file")}</span>
            <Input
              type="file"
              accept=".zip"
              onChange={(e) => setFile(e.target.files?.[0] ?? null)}
            />
          </label>
          <Button
            disabled={busy || (!file && !path.trim()) || tracking}
            onClick={() => void act("import")}
          >
            {t("Import")}
          </Button>
          <ErrorPanel error={error || progress.error} />
          {job && !jobExpired && (
            <p role="status">
              {current?.state === "done"
                ? t("Complete")
                : current?.state === "failed"
                  ? t("Failed")
                  : t("Importing…")}{" "}
              {current &&
                t("{imported} imported · {failed} failed", {
                  imported: current.imported,
                  failed: current.failed,
                })}
            </p>
          )}
        </div>
      </Drawer>
    </section>
  );
}
