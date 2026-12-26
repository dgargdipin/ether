import {
  Badge,
  Button,
  EmptyState,
  Input,
  Spinner,
  toast,
  type ContextMenuEntry,
} from "@braedonsaunders/appkit-ui";
import { Check, Film, LockKeyhole, Pencil, Plus, RotateCcw, Search } from "lucide-react";
import { useState } from "react";
import { ActionMenu } from "../../components/ActionMenu";
import { Artwork } from "../../components/Artwork";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { PagedTable } from "../../components/PagedTable";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { pagedTableLabels } from "../../i18n/appkit-labels";
import { localized, t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import type { TitleCard } from "../../lib/contract";
import { useAsync } from "../../lib/hooks";
import { CreateTitleDrawer } from "../libraries/browser/CreateTitleDrawer";
import { editTitleDetails } from "../libraries/browser/EditTitleDetails";
import { fieldLabels, type Fields } from "../libraries/browser/ManualTitleFields";
import { TitleInspector } from "../libraries/browser/TitleInspector";
import { MetadataWorkspace } from "./MetadataWorkspace";

type Filter = "all" | "manual" | "edited" | "suggestions";
type Match = TitleCard & { source: string; providerId: string };
type TitleKind = "manual" | "edited" | "suggestions";
type Title = TitleCard & { locked?: string[]; match?: Match; _kind?: TitleKind };
type Page = { items: Title[]; next?: string };

const FILTERS = localized(() => [
  { key: "all" as const, label: t("All") },
  { key: "manual" as const, label: t("Added") },
  { key: "edited" as const, label: t("Edited") },
  { key: "suggestions" as const, label: t("Suggestions") },
]);

export function ManualTitles() {
  const [filter, setFilter] = useState<Filter>("all");
  const [query, setQuery] = useState("");
  const [submitted, setSubmitted] = useState("");
  const [resetting, setResetting] = useState<Title | null>(null);
  const [editTitle, setEditTitle] = useState<string>();
  const [cursor, setCursor] = useState("");
  const [selected, setSelected] = useState<string[]>([]);
  const [open, setOpen] = useState("");
  const [reviewingMatch, setReviewingMatch] = useState<Title | null>(null);
  const [creating, setCreating] = useState(false);
  const [busy, setBusy] = useState(false);

  const titles = useAsync<Page>(
    async (signal) => {
      const term = submitted.toLocaleLowerCase();
      async function load(kind: TitleKind, after: string): Promise<Page> {
        const matches: Title[] = [];
        let next: string | undefined = after;
        do {
          const params = new URLSearchParams({ list: kind, after: next ?? "" });
          const page: Page = await apiFetch(`/metadata/manual-titles?${params}`, { signal });
          for (const item of page.items ?? []) {
            const searchable = [item.title, item.year, item.match?.title, item.match?.year];
            if (
              !term ||
              searchable.some((value) =>
                String(value ?? "")
                  .toLocaleLowerCase()
                  .includes(term),
              )
            ) {
              matches.push({ ...item, _kind: kind });
            }
          }
          next = page.next;
        } while (term && next && !signal.aborted);
        return { items: matches, next };
      }

      if (filter !== "all") return load(filter, cursor);
      const [manual, edited, suggestions] = await Promise.all([
        load("manual", ""),
        load("edited", ""),
        load("suggestions", ""),
      ]);
      const seen = new Map<string, Title>();
      for (const item of [...suggestions.items, ...manual.items, ...edited.items]) {
        const existing = seen.get(item.key);
        seen.set(
          item.key,
          existing ? { ...existing, locked: item.locked ?? existing.locked } : item,
        );
      }
      return { items: [...seen.values()] };
    },
    [],
    `${filter}:${cursor}:${submitted}`,
  );

  const labels = fieldLabels();

  async function reset(keys: string[]) {
    if (!keys.length) return;
    setBusy(true);
    try {
      for (const key of keys) await editTitleDetails(key, { resetAll: true });
      setResetting(null);
      toast.success(t("Changes saved"));
    } catch {
      toast.error(t("Could not save changes"));
    } finally {
      setBusy(false);
      setSelected((prev) => prev.filter((k) => !keys.includes(k)));
      void titles.reload();
    }
  }

  async function applyMatch(title: Title) {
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
      setReviewingMatch(null);
      setOpen(key);
      void titles.reload();
    } catch {
      toast.error(t("Could not apply match"));
    } finally {
      setBusy(false);
    }
  }

  const openTitle = (title: Title) => {
    if (title.match) setReviewingMatch(title);
    else setOpen(title.key);
  };

  const rowMenuItems = (title: Title): ContextMenuEntry[] => {
    if (title.match) {
      return [
        {
          key: "apply",
          label: t("Apply match"),
          icon: Check,
          disabled: busy,
          onSelect: () => void applyMatch(title),
        },
        {
          key: "inspect",
          label: t("Inspect title"),
          icon: Pencil,
          onSelect: () => setOpen(title.key),
        },
      ];
    }
    const items: ContextMenuEntry[] = [
      {
        key: "edit",
        label: t("Edit"),
        icon: Pencil,
        onSelect: () => {
          setEditTitle(title.title);
          setOpen(title.key);
        },
      },
    ];
    if (title._kind === "edited" || Boolean(title.locked?.length)) {
      items.push(
        { key: "sep", separator: true },
        {
          key: "reset",
          label: t("Remove edits"),
          icon: RotateCcw,
          disabled: busy,
          onSelect: () => setResetting(title),
        },
      );
    }
    return items;
  };

  const kindLabel = (kind?: TitleKind) => {
    if (kind === "suggestions") return t("Suggestion");
    if (kind === "edited") return t("Edited");
    return t("Added");
  };

  return (
    <>
      <MetadataWorkspace
        list
        aside={null}
        main={
          <>
            <div className="flex flex-wrap items-center gap-2">
              <form
                role="search"
                className="flex min-w-0 items-center gap-2 max-sm:w-full"
                onSubmit={(event) => {
                  event.preventDefault();
                  setCursor("");
                  setSelected([]);
                  setSubmitted(query.trim());
                }}
              >
                <Input
                  type="search"
                  className="min-w-0 sm:w-72"
                  aria-label={t("Search titles")}
                  placeholder={t("Search titles")}
                  value={query}
                  onChange={(event) => {
                    const value = event.currentTarget.value;
                    setQuery(value);
                    if (!value.trim() && submitted) {
                      setCursor("");
                      setSelected([]);
                      setSubmitted("");
                    }
                  }}
                />
                <Button type="submit" variant="outline">
                  <Search size={14} aria-hidden /> {t("Search")}
                </Button>
              </form>
              <ToolbarPicker<Filter>
                ariaLabel={t("Filter titles")}
                value={filter}
                options={FILTERS.map(({ key, label }) => ({ value: key, label }))}
                onChange={(value) => {
                  setFilter(value);
                  setCursor("");
                  setSelected([]);
                  setReviewingMatch(null);
                }}
              />
              {filter === "edited" && selected.length > 0 ? (
                <Button
                  size="sm"
                  variant="outline"
                  disabled={busy}
                  onClick={() => void reset(selected)}
                >
                  {t("Reset selected to source")}
                </Button>
              ) : null}
              <Button size="sm" className="ms-auto" onClick={() => setCreating(true)}>
                <Plus size={15} aria-hidden /> {t("Add title")}
              </Button>
            </div>

            {titles.loading ? (
              <Spinner label={t("Loading…")} />
            ) : titles.error ? (
              <ErrorPanel error={titles.error} onRetry={() => void titles.reload()} />
            ) : (
              <PagedTable<Title>
                rows={titles.data?.items ?? []}
                rowKey={(title) => title.key}
                pageSize={25}
                labels={pagedTableLabels()}
                onRowClick={openTitle}
                rowClassName={() => "cursor-pointer"}
                empty={<EmptyState icon={<Film />} title={t("No titles found")} />}
                columns={[
                  {
                    key: "title",
                    header: t("Title"),
                    mobileRole: "primary",
                    cell: (title) => (
                      <div className="flex min-w-0 items-center gap-3">
                        {filter === "edited" ? (
                          <input
                            type="checkbox"
                            aria-label={title.title}
                            checked={selected.includes(title.key)}
                            disabled={busy}
                            onClick={(event) => event.stopPropagation()}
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
                          title={title.title}
                          className="aspect-[2/3] w-8 shrink-0 rounded"
                        />
                        <div className="min-w-0">
                          <button
                            type="button"
                            className="block max-w-full break-words text-left font-medium text-fg hover:underline focus-visible:outline-none focus-visible:underline"
                            onClick={(event) => {
                              event.stopPropagation();
                              openTitle(title);
                            }}
                          >
                            {title.title}
                          </button>
                          {title.year ? (
                            <span className="block text-xs text-fg-muted">{title.year}</span>
                          ) : null}
                        </div>
                      </div>
                    ),
                  },
                  {
                    key: "status",
                    header: t("Status"),
                    mobileRole: "badge",
                    cell: (title) => (
                      <Badge variant={title.match ? "warning" : "secondary"} className="shrink-0">
                        {kindLabel(title._kind)}
                      </Badge>
                    ),
                  },
                  {
                    key: "details",
                    header: t("Details"),
                    cell: (title) =>
                      title.match ? (
                        t("Suggested match: {title}", {
                          title: title.match.year
                            ? t("{title} ({year})", {
                                title: title.match.title,
                                year: title.match.year,
                              })
                            : title.match.title,
                        })
                      ) : title.locked?.length ? (
                        <span className="inline-flex items-center gap-1.5 text-fg-muted">
                          <LockKeyhole size={13} className="shrink-0" aria-label={t("Locked")} />
                          {title.locked
                            .map((field) =>
                              field === "stillImage"
                                ? t("Still image")
                                : labels[field as keyof Fields],
                            )
                            .filter(Boolean)
                            .join(" · ")}
                        </span>
                      ) : (
                        "—"
                      ),
                  },
                  {
                    key: "actions",
                    header: <span className="sr-only">{t("Actions")}</span>,
                    align: "right",
                    cell: (title) => (
                      <div
                        className="flex justify-end"
                        onClick={(event) => event.stopPropagation()}
                        onKeyDown={(event) => event.stopPropagation()}
                      >
                        <ActionMenu
                          label={t("More actions for {name}", { name: title.title })}
                          disabled={busy}
                          items={rowMenuItems(title)}
                        />
                      </div>
                    ),
                  },
                ]}
              />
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
          </>
        }
      />

      {resetting ? (
        <Drawer
          open
          title={t("Remove edits")}
          onClose={() => {
            if (!busy) setResetting(null);
          }}
          size="sm"
          footer={
            <div className="flex w-full justify-end gap-2">
              <Button variant="outline" disabled={busy} onClick={() => setResetting(null)}>
                {t("Cancel")}
              </Button>
              <Button
                variant="destructive"
                disabled={busy}
                onClick={() => void reset([resetting.key])}
              >
                {t("Remove edits")}
              </Button>
            </div>
          }
        >
          <p className="text-sm text-fg">{resetting.title}</p>
        </Drawer>
      ) : null}

      <Drawer
        open={reviewingMatch !== null}
        onClose={() => setReviewingMatch(null)}
        title={reviewingMatch?.title ?? t("Suggested match")}
        size="md"
        footer={
          reviewingMatch?.match ? (
            <div className="flex w-full flex-wrap items-center justify-between gap-2">
              <Button
                variant="ghost"
                disabled={busy}
                onClick={() => {
                  const key = reviewingMatch.key;
                  setReviewingMatch(null);
                  setOpen(key);
                }}
              >
                {t("Inspect title")}
              </Button>
              <div className="flex flex-wrap gap-2">
                <Button variant="outline" disabled={busy} onClick={() => setReviewingMatch(null)}>
                  {t("Cancel")}
                </Button>
                <Button disabled={busy} onClick={() => void applyMatch(reviewingMatch)}>
                  {t("Apply match")}
                </Button>
              </div>
            </div>
          ) : null
        }
      >
        {reviewingMatch?.match ? (
          <div className="space-y-4">
            <div className="flex items-center gap-3">
              <Artwork
                src={reviewingMatch.match.poster}
                alt=""
                className="aspect-[2/3] w-14 shrink-0 rounded"
              />
              <div className="min-w-0">
                <p className="text-sm font-semibold text-fg">
                  {reviewingMatch.match.title}
                  {reviewingMatch.match.year ? ` (${reviewingMatch.match.year})` : ""}
                </p>
                <p className="text-xs text-fg-muted">
                  {reviewingMatch.match.source.toUpperCase()} · {reviewingMatch.match.providerId}
                </p>
              </div>
            </div>
            <p className="text-sm leading-relaxed text-fg-muted">
              {t("Watch history, favourites, collections and saved releases move to {title}.", {
                title: reviewingMatch.match.year
                  ? `${reviewingMatch.match.title} (${reviewingMatch.match.year})`
                  : reviewingMatch.match.title,
              })}
            </p>
          </div>
        ) : null}
      </Drawer>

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
          initialEditTitle={editTitle}
          onClose={() => {
            setEditTitle(undefined);
            setOpen("");
          }}
          onMatch={(key) => {
            setEditTitle(undefined);
            setOpen(key);
            void titles.reload();
          }}
          onLibraryChange={() => void titles.reload()}
        />
      ) : null}
    </>
  );
}
