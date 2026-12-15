import { ActionMenu } from "../../../components/ActionMenu";
import { nameTemplateScenes } from "./editor/scene-names";
import { useEffect, useState } from "react";
import { Badge, Button } from "@braedonsaunders/appkit-ui";
import { useSearchParams } from "react-router-dom";
import { SubtabNav } from "../../../components/layout";
import { Drawer } from "../../../components/Drawer";
import { t, tn } from "../../../i18n";
import { useAsync } from "../../../lib/hooks";
import { tv } from "../model";
import { onair, type Reel } from "./model";
import { studio, type Style, type Template } from "./studio-model";
import { StyleThumbnail } from "./editor/RemixPanel";
import { LookDrawer } from "./LookDrawer";
import { ReelDrawer } from "./ReelDrawer";
import { Copy, Download, Trash2, Play, ArrowUpRight } from "lucide-react";
import { apiBlob, errorMessage, uuid } from "../../../lib/api";
export function useLooks(showStyles: boolean, showReels: boolean) {
  const styles = useAsync(
    (signal) => (showStyles ? studio.styles(signal) : Promise.resolve([])),
    [showStyles],
  );
  const reels = useAsync(
    (signal) => (showReels ? onair.reels(signal) : Promise.resolve([])),
    [showReels],
  );
  return {
    looks: showStyles ? (styles.data ?? []) : [],
    reels: showReels ? (reels.data ?? []) : [],
    reload: () => {
      if (showStyles) void styles.reload();
      if (showReels) void reels.reload();
    },
  };
}
function useTemplates() {
  const [templates, setTemplates] = useState<Template[]>([]);
  useEffect(() => {
    void studio.templates().then(setTemplates);
  }, []);
  return templates;
}
export function blankStyle(): Style {
  return {
    id: "",
    name: t("Untitled style"),
    template: "",
    brand: {
      palette: { background: "#101827", accent: "#65d7ee", text: "#ffffff", glow: "#b9a4ff" },
      type: { display: "inter", body: "inter" },
      tagline: "",
      energy: 0.5,
      textures: [],
      language: "en",
    },
    roles: { ident: { duration: 8 } },
    scenes: [
      {
        id: uuid(),
        name: t("Ident"),
        role: "ident",
        enabled: true,
        weight: 1,
        document: { v: 1, moment: "ident", duration: 8, poster: 4, layers: [] },
        sounds: [],
      },
    ],
    controls: [],
    channelIds: [],
  };
}
const DECADES = ["retro", "grunge", "aqua", "flat"];
/** Which styles or templates the gallery shows; the lineup panel and gallery share it. */
export function styleFilter(params: URLSearchParams, owned: number) {
  const view = params.get("view") ?? (owned ? "yours" : "make");
  return { view, show: params.get("show") ?? "all" };
}
export function LooksAside({
  looks,
}: {
  looks: Style[];
  reels: Reel[];
  query: string;
  onSelect(kind: string, id: string): void;
}) {
  const templates = useTemplates();
  const [params, setParams] = useSearchParams();
  const { view, show } = styleFilter(params, looks.length);
  const onAir = looks.filter((l) => (l.channelCount ?? l.channelIds.length) > 0).length;
  const decades = templates.filter((x) => DECADES.includes(x.id)).length;
  const groups: { label: string; rows: [string, string, string, number][] }[] = [
    {
      label: t("Your styles"),
      rows: [
        ["yours", "all", t("All styles"), looks.length],
        ["yours", "onair", t("On air"), onAir],
        ["yours", "unused", t("Not on air"), looks.length - onAir],
      ],
    },
    {
      label: t("Make it yours"),
      rows: [
        ["make", "all", t("All templates"), templates.length],
        ["make", "decades", t("Decades"), decades],
        ["make", "timeless", t("Timeless"), templates.length - decades],
      ],
    },
  ];
  return (
    <nav aria-label={t("Styles")} className="space-y-4 p-3">
      {groups.map((group) => (
        <div key={group.label} className="space-y-1">
          <p className="px-3 text-xs font-medium uppercase tracking-wide text-fg-subtle">
            {group.label}
          </p>
          {group.rows.map(([v, k, label, count]) => (
            <button
              key={v + k}
              type="button"
              aria-current={view === v && show === k ? "page" : undefined}
              onClick={() =>
                setParams((p) => {
                  p.set("view", v);
                  if (k === "all") p.delete("show");
                  else p.set("show", k);
                  return p;
                })
              }
              className={`flex w-full items-center gap-3 rounded-md px-3 py-2 text-left text-sm transition-colors ${
                view === v && show === k
                  ? "bg-primary-subtle text-primary"
                  : "text-fg-muted hover:bg-surface-hover hover:text-fg"
              }`}
            >
              <span className="flex-1">{label}</span>
              <span className="text-xs tabular-nums">{count}</span>
            </button>
          ))}
        </div>
      ))}
    </nav>
  );
}
export function LooksGallery({
  looks,
  onSelect,
  query = "",
  inDrawer = false,
  toolbarActions,
}: {
  looks: Style[];
  /** The lineup panel's search text. */
  query?: string;
  inDrawer?: boolean;
  toolbarActions?: React.ReactNode;
  onNew(): void;
  onSelect(id: string): void;
}) {
  const templates = useTemplates(),
    [working, setWorking] = useState(false),
    [error, setError] = useState(""),
    [deleted, setDeleted] = useState<string[]>([]),
    [deleting, setDeleting] = useState<Style | null>(null);
  const channels = useAsync((signal) => tv.channelSummaries(signal), []);
  const preview = useAsync((signal) => onair.bindings({}, signal), []);
  const [params, setParams] = useSearchParams();
  const owned = looks.filter((l) => !deleted.includes(l.id));
  // Owners with styles land on their styles; a fresh install lands on templates.
  const { view, show } = styleFilter(params, owned.length);
  const heading =
    view === "yours"
      ? show === "onair"
        ? t("On air")
        : show === "unused"
          ? t("Not on air")
          : t("Your styles")
      : show === "decades"
        ? t("Decades")
        : show === "timeless"
          ? t("Timeless")
          : t("Make it yours");
  const subtitle =
    view === "yours"
      ? t("Your channel identities, ready for their next moment on air.")
      : t("Choose an era. Set the mood. Make every frame your own.");
  const matches = (name: string) => name.toLowerCase().includes(query.trim().toLowerCase());
  const create = async (style: Style) => {
    setWorking(true);
    setError("");
    try {
      const saved = await studio.createStyle(
        nameTemplateScenes({ ...structuredClone(style), id: "", channelIds: [] }),
      );
      onSelect(saved.id);
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setWorking(false);
    }
  };
  const exportPack = async (style: Style) => {
    try {
      const blob = await apiBlob(studio.exportPack(style.id));
      const url = URL.createObjectURL(blob),
        a = document.createElement("a");
      a.href = url;
      a.download = style.name + ".etherpkg";
      a.click();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
    } catch (e) {
      setError(errorMessage(e));
    }
  };
  return (
    <div className={inDrawer ? "space-y-6" : "mx-auto max-w-[1600px] space-y-6 p-4 sm:p-6"}>
      {error ? (
        <p role="alert" className="rounded-lg bg-danger-subtle p-4 text-danger">
          {error}
        </p>
      ) : null}
      {inDrawer ? (
        <div className="flex flex-wrap items-end justify-between gap-4">
          <SubtabNav
            ariaLabel={t("Styles")}
            active={view}
            onSelect={(next) =>
              setParams((p) => {
                p.set("view", next);
                p.delete("show");
                return p;
              })
            }
            tabs={[
              { key: "yours", label: t("Your styles") },
              { key: "make", label: t("Make it yours") },
            ]}
          />
          <Button disabled={working} onClick={() => void create(blankStyle())}>
            {t("Start from blank")}
          </Button>
        </div>
      ) : (
        <div className="flex flex-wrap items-center justify-between gap-3">
          <h2 className="text-lg font-semibold text-fg">{heading}</h2>
          {toolbarActions}
          <Button size="sm" disabled={working} onClick={() => void create(blankStyle())}>
            {t("Start from blank")}
          </Button>
        </div>
      )}
      {view === "yours" ? (
        <section className="space-y-6">
          {inDrawer ? <p className="text-sm text-fg-muted">{subtitle}</p> : null}
          {owned.length === 0 ? (
            <div className="rounded-2xl border border-dashed border-border p-10 text-center">
              <p className="font-medium">{t("No styles yet")}</p>
              <p className="mt-1 text-sm text-fg-muted">
                {t("Start from a template and make it yours in a minute.")}
              </p>
              <Button
                className="mt-4"
                onClick={() =>
                  setParams((p) => {
                    p.set("view", "make");
                    return p;
                  })
                }
              >
                {t("Browse templates")}
              </Button>
            </div>
          ) : null}
          <div className="grid gap-6 sm:grid-cols-2 xl:grid-cols-3">
            {looks
              .filter((l) => !deleted.includes(l.id) && matches(l.name))
              .filter((l) => {
                const used = (l.channelCount ?? l.channelIds.length) > 0;
                return show === "onair" ? used : show === "unused" ? !used : true;
              })
              .map((l) => (
                <article
                  key={l.id}
                  data-card-actions
                  className="overflow-hidden rounded-2xl border border-border bg-surface shadow-sm"
                >
                  <button className="block w-full text-left" onClick={() => onSelect(l.id)}>
                    <StyleThumbnail
                      style={l}
                      bindings={preview.data}
                      slots={{ "channel.name": l.name }}
                    />
                  </button>
                  <div className="space-y-3 p-4">
                    <div className="flex items-start justify-between gap-4">
                      <button
                        className="min-w-0 text-left font-semibold hover:text-primary"
                        onClick={() => onSelect(l.id)}
                      >
                        {l.name}
                      </button>
                      <ActionMenu
                        card
                        scrollable
                        size="sm"
                        label={t("Actions for {name}", { name: l.name })}
                        items={[
                          {
                            key: "duplicate",
                            label: t("Duplicate"),
                            icon: Copy,
                            disabled: working,
                            onSelect: () =>
                              void create({ ...l, name: t("{name} copy", { name: l.name }) }),
                          },
                          {
                            key: "export",
                            label: t("Export as plugin"),
                            icon: Download,
                            onSelect: () => void exportPack(l),
                          },
                          {
                            key: "delete",
                            label: t("Delete"),
                            icon: Trash2,
                            danger: true,
                            onSelect: () => setDeleting(l),
                          },
                        ]}
                      />
                    </div>
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="text-xs text-fg-muted">
                        {tn(
                          l.channelCount ?? l.channelIds.length,
                          "Used by {count} channel",
                          "Used by {count} channels",
                        )}
                      </span>
                      {channels.data?.some(
                        (c) =>
                          c.enabled && (c.look?.lookId === l.id || l.channelIds.includes(c.id)),
                      ) ? (
                        <Badge>
                          <span className="mr-1 inline-block h-1.5 w-1.5 rounded-full bg-success" />
                          {t("On air")}
                        </Badge>
                      ) : null}
                      {l.pack ? <Badge>{t("From {pack}", { pack: l.pack.name })}</Badge> : null}
                    </div>
                  </div>
                </article>
              ))}
          </div>
        </section>
      ) : (
        <section className="space-y-6">
          {inDrawer ? <p className="text-sm text-fg-muted">{subtitle}</p> : null}
          <div className="grid gap-6 sm:grid-cols-2 xl:grid-cols-3">
            {templates
              .filter((x) => matches(x.name))
              .filter((x) =>
                show === "decades"
                  ? DECADES.includes(x.id)
                  : show === "timeless"
                    ? !DECADES.includes(x.id)
                    : true,
              )
              .map((template) => (
                <article
                  key={template.id}
                  className="group overflow-hidden rounded-2xl border border-border bg-surface"
                >
                  <div className="relative">
                    <StyleThumbnail
                      style={template.style}
                      bindings={preview.data}
                      slots={{ "channel.name": template.name }}
                    />
                    <span
                      aria-hidden="true"
                      className="pointer-events-none absolute right-2.5 top-2.5 grid size-7 place-items-center rounded-full bg-black/55 text-white/90 backdrop-blur-xs transition-opacity group-hover:opacity-0"
                    >
                      <Play size={12} fill="currentColor" className="translate-x-[0.5px]" />
                    </span>
                  </div>
                  <div className="space-y-4 p-5">
                    <div className="flex flex-wrap gap-2">
                      {templateTags(template.id, template.tags).map((tag) => (
                        <Badge key={tag}>{t(tag)}</Badge>
                      ))}
                    </div>
                    <div>
                      <h3 className="text-lg font-semibold">{template.name}</h3>
                      <p className="mt-2 min-h-12 text-sm leading-relaxed text-fg-muted">
                        {templateBlurb(template.id, template.blurb)}
                      </p>
                    </div>
                    <Button
                      variant="outline"
                      className="w-full justify-between"
                      disabled={working}
                      onClick={() =>
                        void create({
                          ...template.style,
                          brand: {
                            ...template.style.brand,
                            tagline: template.style.brand.tagline || templateTagline(template.id),
                          },
                        })
                      }
                    >
                      {t("Use template")}
                      <ArrowUpRight size={16} />
                    </Button>
                  </div>
                </article>
              ))}
          </div>
        </section>
      )}
      <Drawer
        open={!!deleting}
        size="sm"
        title={t("Delete style")}
        onClose={() => setDeleting(null)}
      >
        <div className="space-y-4">
          <p>
            {t("Delete {name}? Channels using this style must be reassigned first.", {
              name: deleting?.name ?? "",
            })}
          </p>
          <Button
            variant="destructive"
            disabled={working}
            onClick={async () => {
              if (!deleting) return;
              setWorking(true);
              try {
                await onair.deleteLook(deleting.id);
                setDeleted((v) => [...v, deleting.id]);
                setDeleting(null);
              } catch (e) {
                setError(errorMessage(e));
              } finally {
                setWorking(false);
              }
            }}
          >
            {t("Delete style")}
          </Button>
        </div>
      </Drawer>
    </div>
  );
}
function templateTagline(id: string) {
  const lines: Record<string, string> = {
    clean: t("A little more to discover"),
    kids: t("Totally gooey TV"),
    "late-night": t("Stay a little longer"),
    cinema: t("Every evening, a premiere"),
    retro: t("Stay tuned to the future"),
    grunge: t("Turn it up"),
    aqua: t("A brighter kind of television"),
    flat: t("Right here. Right now."),
    personal: t("This channel is made for you."),
  };
  return lines[id] ?? "";
}
function templateTags(id: string, other: string[]) {
  const tags: Record<string, string[]> = {
    clean: [t("Minimal"), t("Calm")],
    kids: [t("Playful"), t("Colourful")],
    "late-night": [t("After dark"), t("Atmospheric")],
    cinema: [t("Cinematic"), t("Elegant")],
    retro: [t("80s"), t("Synthwave")],
    grunge: [t("90s"), t("Rebellious")],
    aqua: [t("00s"), t("Optimistic")],
    flat: [t("10s"), t("Graphic")],
    personal: [t("Personal"), t("Welcoming")],
  };
  return tags[id] ?? other;
}
export function templateBlurb(id: string, other: string) {
  const blurbs: Record<string, string> = {
    clean: t("Crisp type, quiet motion and room for the programmes to shine."),
    kids: t("Bouncy lettering, gooey shapes and big colours for little adventures."),
    "late-night": t("Moonlit hills, drifting fog and a station that stays up with you."),
    cinema: t("Golden light, velvet shadows and a premiere every evening."),
    retro: t("Chrome type, a synthwave sun and a neon grid: Saturday-night 1984."),
    grunge: t("Torn edges, acid colours and restless type straight from the 90s."),
    aqua: t("Glassy panels, cool blue light and the bright promise of the 2000s."),
    flat: t("Bold colour blocks, sharp geometry and the confident rhythm of the 2010s."),
    personal: t("Aurora skies, a familiar greeting and a channel that feels like home."),
  };
  return blurbs[id] ?? other;
}
export function LookSurfaces({ looks, reload }: { looks: Style[]; reload(): void }) {
  const [params, setParams] = useSearchParams();
  const selected = looks.find((l) => l.id === params.get("look"));
  const close = () => {
    const next = new URLSearchParams(params);
    next.delete("look");
    next.delete("reel");
    setParams(next);
  };
  return (
    <>
      {params.get("look") === "new" ? (
        <Drawer
          open
          size="2xl"
          title={t("New style")}
          documentTitle={t("New style")}
          onClose={close}
        >
          <LooksGallery
            inDrawer
            looks={looks}
            onNew={() => {}}
            onSelect={(id) => {
              reload();
              setParams((p) => {
                p.set("look", id);
                return p;
              });
            }}
          />
        </Drawer>
      ) : null}
      {selected ? (
        <LookDrawer
          key={selected.id}
          look={selected}
          initialTab="remix"
          stacked={params.has("channel")}
          onClose={close}
          onSaved={() => reload()}
        />
      ) : null}
      {params.has("reel") ? (
        <ReelDrawer open reelId={params.get("reel") || "new"} onClose={close} onSaved={reload} />
      ) : null}
    </>
  );
}
