import { Button, EmptyState, Spinner, toast } from "@braedonsaunders/appkit-ui";
import { Film, LockKeyhole, Plus } from "lucide-react";
import { useState } from "react";
import { Artwork } from "../../components/Artwork";
import { ErrorPanel } from "../../components/feedback";
import { PageTabBar } from "../../components/layout";
import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import type { TitleCard } from "../../lib/contract";
import { useAsync } from "../../lib/hooks";
import { CreateTitleDrawer } from "../libraries/browser/CreateTitleDrawer";
import { editTitleDetails } from "../libraries/browser/EditTitleDetails";
import { fieldLabels, type Fields } from "../libraries/browser/ManualTitleFields";
import { TitleInspector } from "../libraries/browser/TitleInspector";
import { MetadataWorkspace } from "./MetadataWorkspace";

type List = "manual" | "edited" | "suggestions";
type Match = TitleCard & { source: string; providerId: string };
type Title = TitleCard & { locked?: string[]; match?: Match };
type Page = { items: Title[]; next?: string };

export function ManualTitles() {
  const [list, setList] = useState<List>("manual");
  const [cursor, setCursor] = useState("");
  const [selected, setSelected] = useState<string[]>([]);
  const [open, setOpen] = useState("");
  const [creating, setCreating] = useState(false);
  const [busy, setBusy] = useState(false);
  const [confirm, setConfirm] = useState<Title>();
  const query = new URLSearchParams({ list, after: cursor });
  const titles = useAsync(
    (signal) => apiFetch<Page>(`/metadata/manual-titles?${query}`, { signal }),
    [query.toString()],
  );
  const labels = fieldLabels();
  const tabs = [
    { key: "manual", label: t("Manual titles") },
    { key: "edited", label: t("Edited titles") },
    { key: "suggestions", label: t("Suggested matches") },
  ];
  async function reset() {
    setBusy(true);
    try {
      for (const key of selected) await editTitleDetails(key, { resetAll: true });
      toast.success(t("Changes saved"));
    } catch {
      toast.error(t("Could not save changes"));
    } finally {
      setBusy(false);
      setSelected([]);
      void titles.reload();
    }
  }
  async function match(title: Title) {
    if (!title.match) return;
    setBusy(true);
    try {
      const { key } = await apiFetch<{ key: string }>(
        `/catalog/title/${encodeURIComponent(title.key)}/match`,
        {
          method: "PUT",
          body: JSON.stringify({ source: title.match.source, providerId: title.match.providerId }),
        },
      );
      setOpen(key);
      setConfirm(undefined);
      void titles.reload();
    } catch {
      toast.error(t("Could not apply match"));
    } finally {
      setBusy(false);
    }
  }
  return (
    <>
      <MetadataWorkspace
        fullWidth
        aside={null}
        actions={
          <Button size="sm" onClick={() => setCreating(true)}>
            <Plus size={15} />
            {t("Add title")}
          </Button>
        }
        main={
          <div className="mx-auto w-full max-w-4xl space-y-4 p-4 sm:p-6">
            <PageTabBar
              ariaLabel={t("Title sections")}
              tabs={tabs}
              active={list}
              onSelect={(key) => {
                setList(key as List);
                setCursor("");
                setSelected([]);
                setConfirm(undefined);
              }}
              actions={
                list === "edited" && selected.length ? (
                  <Button size="sm" variant="outline" disabled={busy} onClick={() => void reset()}>
                    {t("Reset selected to source")}
                  </Button>
                ) : null
              }
            />
            {titles.loading ? (
              <Spinner label={t("Loading…")} />
            ) : titles.error ? (
              <ErrorPanel error={titles.error} onRetry={() => void titles.reload()} />
            ) : titles.data?.items.length ? (
              <ul className="divide-y divide-border rounded-lg border border-border bg-surface">
                {titles.data.items.map((title) => (
                  <li key={title.key} className="grid gap-2 p-3">
                    <div className="flex flex-wrap items-center gap-3">
                      {list === "edited" ? (
                        <input
                          type="checkbox"
                          aria-label={title.title}
                          checked={selected.includes(title.key)}
                          disabled={busy}
                          onChange={(event) =>
                            setSelected(
                              event.target.checked
                                ? [...selected, title.key]
                                : selected.filter((key) => key !== title.key),
                            )
                          }
                        />
                      ) : null}
                      <Artwork
                        src={title.poster}
                        alt=""
                        className="aspect-[2/3] w-9 shrink-0 rounded"
                      />
                      <div className="min-w-0 flex-1">
                        <button
                          className="break-words text-left font-medium hover:underline"
                          onClick={() => setOpen(title.key)}
                        >
                          {title.title}
                        </button>
                        {title.year ? <p className="text-xs text-fg-muted">{title.year}</p> : null}
                        {title.locked?.length ? (
                          <p className="flex items-center gap-1 text-xs text-fg-muted">
                            <LockKeyhole size={12} aria-label={t("Locked")} />
                            {title.locked
                              .map((field) =>
                                field === "stillImage"
                                  ? t("Still image")
                                  : labels[field as keyof Fields],
                              )
                              .filter(Boolean)
                              .join(" · ")}
                          </p>
                        ) : null}
                      </div>
                      {title.match ? (
                        <Button
                          size="sm"
                          variant="outline"
                          disabled={busy}
                          onClick={() => setConfirm(title)}
                        >
                          {t("Match now")}
                        </Button>
                      ) : null}
                    </div>
                    {confirm?.key === title.key && title.match ? (
                      <div className="grid gap-2 rounded bg-bg-subtle p-3">
                        <p className="text-sm">
                          {t(
                            "Watch history, favourites, collections and saved releases move to {title}.",
                            {
                              title: title.match.year
                                ? `${title.match.title} (${title.match.year})`
                                : title.match.title,
                            },
                          )}
                        </p>
                        <div className="flex justify-end gap-2">
                          <Button
                            size="sm"
                            variant="ghost"
                            disabled={busy}
                            onClick={() => setConfirm(undefined)}
                          >
                            {t("Cancel")}
                          </Button>
                          <Button size="sm" disabled={busy} onClick={() => void match(title)}>
                            {t("Apply match")}
                          </Button>
                        </div>
                      </div>
                    ) : null}
                  </li>
                ))}
              </ul>
            ) : (
              <EmptyState icon={<Film />} title={t("No titles found")} />
            )}
            {titles.data?.next ? (
              <div className="flex justify-end">
                <Button
                  size="sm"
                  variant="outline"
                  disabled={busy}
                  onClick={() => {
                    setCursor(titles.data?.next ?? "");
                    setSelected([]);
                  }}
                >
                  {t("Next page")}
                </Button>
              </div>
            ) : null}
          </div>
        }
      />
      {creating ? (
        <CreateTitleDrawer
          seed={{}}
          onClose={() => setCreating(false)}
          onCreated={(key) => {
            setCreating(false);
            setOpen(key);
            void titles.reload();
          }}
        />
      ) : null}
      {open ? (
        <TitleInspector
          key={open}
          titleKey={open}
          onClose={() => setOpen("")}
          onMatch={setOpen}
          onLibraryChange={() => void titles.reload()}
        />
      ) : null}
    </>
  );
}
