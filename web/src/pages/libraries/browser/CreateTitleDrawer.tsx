import { Button, Input, Select, SubtabNav, toast } from "@braedonsaunders/appkit-ui";
import { Film } from "lucide-react";
import { useEffect, useRef, useState, type FormEvent } from "react";
import { Artwork } from "../../../components/Artwork";
import { Drawer } from "../../../components/Drawer";
import { t } from "../../../i18n";
import { api, apiFetch, apiStream } from "../../../lib/api";
import type { TitleCard } from "../../../lib/contract";
import { useAsync } from "../../../lib/hooks";
import { FillTitleFromLink } from "./FillTitleFromLink";
import {
  hasInvalidEpisodes,
  ManualEpisodes,
  seasonPayload,
  type Season,
  type SeasonInput,
} from "./ManualEpisodes";
import {
  initialFields,
  ManualTitleFields,
  ManualVideoType,
  type Fields,
  type ManualType,
} from "./ManualTitleFields";
import type { FolderSelection } from "./UnmatchedFiles";

export type AttachedSource = { plugin: string; kind: "file" | "lazy"; ref: string };
export type ManualTitleSeed = {
  title?: string;
  year?: number;
  libraryId?: number;
  source?: AttachedSource;
  type?: ManualType;
  folder?: FolderSelection;
  libraryType?: "movie" | "show";
};
type ArtKind = "poster" | "backdrop" | "logo";
type ArtValue = { url?: string; file?: Blob };
const kinds: ArtKind[] = ["poster", "backdrop", "logo"];
type ImportedNFO = {
  fields: Fields & {
    type: ManualType;
    rating?: number;
    seasons?: SeasonInput[];
    cast?: string[];
    studios?: string[];
    ids: { imdb?: string; tmdb?: number; tvdb?: number };
  };
  artwork?: ("poster" | "backdrop")[];
  match?: { source: string; id: string; type: "movie" | "show" };
};
type Child = { key: string; season: number; episode?: number };

export function CreateTitleDrawer({
  seed,
  onClose,
  onCreated,
}: {
  seed: ManualTitleSeed;
  onClose: () => void;
  onCreated: (key: string, source?: AttachedSource) => void;
}) {
  const [tab, setTab] = useState("details");
  const [fields, setFields] = useState({
    ...initialFields,
    title: seed.title ?? "",
    year: seed.year ?? 0,
    contentRating: "Unrated",
  });
  const [type, setType] = useState<ManualType>(seed.type ?? "movie");
  const [seasons, setSeasons] = useState<Season[]>([]);
  const [rating, setRating] = useState(0);
  const [studios, setStudios] = useState("");
  const [match, setMatch] = useState<ImportedNFO["match"]>();
  const [imported, setImported] = useState(false);
  const [savedChildren, setSavedChildren] = useState<string[]>([]);
  const rowId = useRef(0);
  const nextID = () => ++rowId.current;
  const [tags, setTags] = useState("");
  const [cast, setCast] = useState<string | string[]>("");
  const [imdb, setImdb] = useState("");
  const [tmdb, setTmdb] = useState("");
  const [tvdb, setTvdb] = useState("");
  const [collectionIds, setCollectionIds] = useState<string[]>([]);
  const collections = useAsync(() => api.collections(), []);
  const collectionOptions =
    collections.data?.filter(
      (item) =>
        !item.builtIn &&
        !item.ownerUserId &&
        (item.mediaType === (type === "show" ? "show" : "movie") || item.mediaType === "mixed"),
    ) ?? [];
  const [source, setSource] = useState<AttachedSource>(
    seed.source ?? { plugin: "", kind: "file", ref: "" },
  );
  const [search, setSearch] = useState(false);
  const [art, setArt] = useState<Partial<Record<ArtKind, ArtValue>>>({});
  const [artSaved, setArtSaved] = useState<ArtKind[]>([]);
  const [created, setCreated] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [preview, setPreview] = useState("");
  const poster = art.poster?.file;
  useEffect(() => {
    if (!poster) {
      setPreview("");
      return;
    }
    const url = URL.createObjectURL(poster);
    setPreview(url);
    return () => URL.revokeObjectURL(url);
  }, [poster]);
  const tabs = [
    { key: "details", label: t("Details") },
    ...(type === "show" ? [{ key: "episodes", label: t("Episodes") }] : []),
    { key: "artwork", label: t("Artwork") },
    { key: "playback", label: t("Playback") },
  ];
  const labels = { poster: t("Poster"), backdrop: t("Backdrop"), logo: t("Logo") };
  const split = (value: string) =>
    value
      .split(",")
      .map((part) => part.trim())
      .filter(Boolean);

  const changeType = (value: ManualType) => {
    setType(value);
    setCollectionIds([]);
    setMatch(undefined);
  };

  async function importNFO() {
    if (!seed.folder) return;
    setBusy(true);
    setError("");
    try {
      const q = new URLSearchParams({ ...seed.folder, directory: String(seed.folder.directory) });
      const draft = await apiFetch<ImportedNFO>(`/metadata/manual-nfo?${q}`);
      const {
        seasons: episodes,
        cast,
        studios,
        ids,
        rating,
        type: importedType,
        ...details
      } = draft.fields;
      const images = await Promise.all(
        (draft.artwork ?? []).map(async (kind) => {
          q.set("artwork", kind);
          const response = await apiStream(`/metadata/manual-nfo?${q}`);
          if (!response.ok) throw new Error();
          return [kind, { file: await response.blob() }] as const;
        }),
      );
      changeType(importedType);
      setFields((old) => ({
        ...old,
        ...details,
        title: details.title || old.title,
        genres: details.genres ?? [],
        contentRating: details.contentRating || "Unrated",
      }));
      if (episodes)
        setSeasons(
          episodes.map((row) => ({
            ...row,
            id: nextID(),
            episodes: row.episodes.map((episode) => ({ ...episode, id: nextID() })),
          })),
        );
      setCast(cast ?? "");
      setStudios(studios?.join(", ") ?? "");
      setRating(rating ?? 0);
      setImdb(ids.imdb ?? "");
      setTmdb(String(ids.tmdb ?? ""));
      setTvdb(String(ids.tvdb ?? ""));
      setArt((old) => ({ ...old, ...Object.fromEntries(images) }));
      setMatch(draft.match);
      setImported(true);
      setTab("details");
    } catch {
      setError(t("Could not import NFO"));
    } finally {
      setBusy(false);
    }
  }

  async function useMatched() {
    if (!match) return;
    if (match.type === "show" && hasInvalidEpisodes(seasons)) {
      setTab("episodes");
      setError(t("Enter unique season and episode numbers and a title for every episode."));
      return;
    }
    setBusy(true);
    setError("");
    try {
      const { key } = await apiFetch<{ key: string }>("/metadata/manual-files/match", {
        method: "PUT",
        body: JSON.stringify({
          source: match.source,
          providerId: match.id,
          type: match.type,
          ...(match.type === "show"
            ? { seasons: seasonPayload(seasons) }
            : source.plugin
              ? { file: source }
              : {}),
        }),
      });
      onCreated(key, match.type === "movie" ? source : undefined);
    } catch {
      setError(t("Could not apply match"));
    } finally {
      setBusy(false);
    }
  }

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (busy) return;
    if (type === "show" && hasInvalidEpisodes(seasons)) {
      setTab("episodes");
      setError(t("Enter unique season and episode numbers and a title for every episode."));
      return;
    }
    if (!fields.title.trim()) {
      setTab("details");
      setError(t("Enter a title"));
      return;
    }
    if (search && !fields.searchTerms.trim()) {
      setTab("playback");
      return;
    }
    setError("");
    setBusy(true);
    let key = created;
    try {
      if (!key) {
        const title = await apiFetch<TitleCard>("/metadata/manual-titles", {
          method: "POST",
          body: JSON.stringify({
            ...fields,
            type,
            libraryId:
              !seed.libraryType || seed.libraryType === (type === "show" ? "show" : "movie")
                ? (seed.libraryId ?? 0)
                : 0,
            studios: split(studios),
            rating,
            seasons: type === "show" ? seasonPayload(seasons) : undefined,
            tags: split(tags),
            cast: typeof cast === "string" ? split(cast) : cast,
            collections: collectionIds,
            ids: { imdb, tmdb: Number(tmdb), tvdb: Number(tvdb) },
            source: type !== "show" && (source.plugin || source.ref) ? source : undefined,
            searchTerms: search ? fields.searchTerms : "",
          }),
        });
        key = title.key;
        setCreated(key);
      }
      for (const kind of kinds) {
        if (artSaved.includes(kind)) continue;
        const image = art[kind];
        if (!image?.file && !image?.url) continue;
        const query = image.url ? `?url=${encodeURIComponent(image.url)}` : "";
        await apiFetch(`/catalog/title/${encodeURIComponent(key)}/manual-artwork/${kind}${query}`, {
          method: "POST",
          headers: image.file ? { "Content-Type": "application/octet-stream" } : undefined,
          body: image.file,
        });
        setArtSaved((old) => [...old, kind]);
      }
      if (
        type === "show" &&
        seasons.some((row) => row.poster || row.episodes.some((ep) => ep.still))
      ) {
        const children = await apiFetch<Child[]>(`/catalog/title/${key}/manual-hierarchy`);
        for (const child of children) {
          if (savedChildren.includes(child.key)) continue;
          const season = seasons.find((row) => row.number === child.season);
          const image = child.episode
            ? season?.episodes.find((ep) => ep.number === child.episode)?.still
            : season?.poster;
          if (!image) continue;
          await apiFetch(
            `/catalog/title/${child.key}/manual-artwork/${child.episode ? "still?initial=1" : "poster"}`,
            {
              method: "POST",
              headers: { "Content-Type": "application/octet-stream" },
              body: image,
            },
          );
          setSavedChildren((old) => [...old, child.key]);
        }
      }
      toast.success(t("Title created"));
      onCreated(key, type !== "show" && source.plugin ? source : undefined);
    } catch {
      setError(key ? t("Could not save artwork") : t("Could not create title"));
      if (key) setTab("artwork");
    } finally {
      setBusy(false);
    }
  }

  return (
    <Drawer
      open
      title={t("Create title")}
      size="lg"
      onClose={() => {
        if (!busy) {
          if (created) onCreated(created, type !== "show" && source.plugin ? source : undefined);
          else onClose();
        }
      }}
      subtabs={
        <SubtabNav ariaLabel={t("Title sections")} tabs={tabs} active={tab} onSelect={setTab} />
      }
      footer={
        <div className="flex w-full flex-wrap justify-end gap-2">
          <Button
            variant="outline"
            disabled={busy}
            onClick={() =>
              created
                ? onCreated(created, type !== "show" && source.plugin ? source : undefined)
                : onClose()
            }
          >
            {created ? t("Done") : t("Cancel")}
          </Button>
          <Button type="submit" form="manual-title-create" disabled={busy}>
            {created ? t("Retry") : t("Create title")}
          </Button>
        </div>
      }
    >
      <form id="manual-title-create" onSubmit={(event) => void save(event)} className="space-y-5">
        {!created ? (
          <div className="flex flex-wrap items-start gap-2">
            {seed.folder ? (
              <Button
                type="button"
                size="sm"
                variant="outline"
                disabled={busy || !!created}
                onClick={() => void importNFO()}
              >
                {t("Import NFO")}
              </Button>
            ) : null}
            {match ? (
              <Button
                type="button"
                size="sm"
                variant="outline"
                disabled={busy || !!created}
                onClick={() => void useMatched()}
              >
                {t("Use the matched title instead")}
              </Button>
            ) : null}
            <fieldset disabled={busy} className="min-w-0 max-w-full has-[section]:w-full">
              <FillTitleFromLink
                current={{
                  title: fields.title,
                  originalTitle: fields.originalTitle,
                  year: fields.year,
                  releaseDate: fields.releaseDate,
                  summary: fields.summary,
                  runtimeMinutes: fields.runtimeMinutes,
                  language: fields.language,
                  genres: fields.genres,
                  contentRating: fields.contentRating,
                  cast: typeof cast === "string" ? split(cast) : cast,
                  imdb,
                  tmdb,
                  tvdb,
                }}
                currentArtwork={
                  art.poster?.file instanceof File
                    ? art.poster.file.name
                    : art.poster?.file
                      ? t("Local file")
                      : art.poster?.url
                }
                onApply={(
                  { cast: names, imdb: imdbId, tmdb: tmdbId, tvdb: tvdbId, ...draft },
                  artwork,
                ) => {
                  setFields((old) => ({ ...old, ...draft }));
                  if (names !== undefined) setCast(names);
                  if (imdbId !== undefined) setImdb(imdbId);
                  if (tmdbId !== undefined) setTmdb(tmdbId);
                  if (tvdbId !== undefined) setTvdb(tvdbId);
                  if (artwork) setArt((old) => ({ ...old, poster: { url: artwork } }));
                  setError("");
                  setTab("details");
                }}
              />
            </fieldset>
          </div>
        ) : null}
        {imported ? (
          <p role="status" className="text-sm text-fg-muted">
            {t("NFO imported. Review the details before saving.")}
          </p>
        ) : null}
        <div className="flex gap-4 rounded-lg border border-border bg-surface p-3">
          <div className="grid aspect-[2/3] w-14 shrink-0 place-items-center overflow-hidden rounded bg-bg-subtle">
            {preview ? (
              <Artwork src={preview} alt="" className="size-full" />
            ) : (
              <Film size={22} aria-hidden="true" />
            )}
          </div>
          <div className="min-w-0 space-y-1">
            <p className="text-xs text-fg-muted">{t("Preview")}</p>
            <p className="break-words font-semibold">{fields.title || t("Untitled")}</p>
            <p className="text-xs text-fg-muted">
              {[
                type === "show" ? t("Show") : type === "other" ? t("Other video") : t("Movie"),
                fields.year,
                fields.contentRating === "Unrated" ? t("Unrated") : fields.contentRating,
              ]
                .filter(Boolean)
                .join(" · ")}
            </p>
            {fields.summary ? (
              <p className="line-clamp-2 break-words text-sm">{fields.summary}</p>
            ) : null}
          </div>
        </div>
        {error ? (
          <p role="alert" className="text-sm text-danger">
            {error}
          </p>
        ) : null}
        {tab === "details" ? (
          <fieldset className="space-y-3" disabled={busy || !!created}>
            <ManualVideoType value={type} onChange={changeType} />
            <ManualTitleFields
              fields={fields}
              onChange={(key, value) => setFields((old) => ({ ...old, [key]: value }))}
            />
            <div className="grid gap-3 sm:grid-cols-2">
              <label className="grid gap-1 text-sm">
                {t("Tags")}
                <Input
                  value={tags}
                  onChange={(e) => setTags(e.target.value)}
                  placeholder={t("Separate with commas")}
                />
              </label>
              <label className="grid gap-1 text-sm">
                {t("Cast")}
                <Input
                  value={typeof cast === "string" ? cast : cast.join(", ")}
                  onChange={(e) => setCast(e.target.value)}
                  placeholder={t("Separate with commas")}
                />
              </label>
              <label className="grid gap-1 text-sm">
                {t("Studios")}
                <Input
                  value={studios}
                  onChange={(e) => setStudios(e.target.value)}
                  placeholder={t("Separate with commas")}
                />
              </label>
              <label className="grid gap-1 text-sm">
                {t("Rating")}
                <Input
                  type="number"
                  min={0}
                  max={10}
                  step="any"
                  value={rating || ""}
                  onChange={(e) => setRating(Number(e.target.value))}
                />
              </label>
              {collectionOptions.length ? (
                <fieldset className="grid gap-1 text-sm sm:col-span-2">
                  <legend className="pb-1">{t("Collections")}</legend>
                  <div className="grid gap-1 rounded border border-border p-2 sm:grid-cols-2 md:max-h-32 md:overflow-auto">
                    {collectionOptions.map((item) => {
                      const id = item.id!;
                      return (
                        <label key={id} className="flex min-w-0 items-center gap-2 max-md:min-h-10">
                          <input
                            type="checkbox"
                            checked={collectionIds.includes(id)}
                            onChange={(event) =>
                              setCollectionIds((current) =>
                                event.target.checked
                                  ? [...current, id]
                                  : current.filter((value) => value !== id),
                              )
                            }
                          />
                          <span className="truncate">{item.name}</span>
                        </label>
                      );
                    })}
                  </div>
                </fieldset>
              ) : null}
            </div>
            <div className="grid gap-3 sm:grid-cols-3">
              <label className="grid gap-1 text-sm">
                {t("IMDb ID")}
                <Input value={imdb} onChange={(e) => setImdb(e.target.value)} />
              </label>
              <label className="grid gap-1 text-sm">
                {t("TMDB ID")}
                <Input
                  type="number"
                  min={0}
                  value={tmdb}
                  onChange={(e) => setTmdb(e.target.value)}
                />
              </label>
              <label className="grid gap-1 text-sm">
                {t("TVDB ID")}
                <Input
                  type="number"
                  min={0}
                  value={tvdb}
                  onChange={(e) => setTvdb(e.target.value)}
                />
              </label>
            </div>
          </fieldset>
        ) : tab === "episodes" && type === "show" ? (
          <fieldset disabled={busy || !!created}>
            <ManualEpisodes
              seasons={seasons}
              onChange={setSeasons}
              nextID={nextID}
              folder={seed.folder}
              source={seed.source}
            />
          </fieldset>
        ) : tab === "artwork" ? (
          <div className="grid gap-3">
            {kinds.map((kind) => (
              <fieldset
                key={kind}
                disabled={busy || artSaved.includes(kind)}
                className="grid gap-2 rounded-lg border border-border p-3"
              >
                <legend className="px-1 text-sm font-medium">{labels[kind]}</legend>
                <label className="grid gap-1 text-sm">
                  {t("Upload image")}
                  <Input
                    type="file"
                    accept="image/jpeg,image/png,image/webp"
                    onChange={(e) =>
                      setArt((old) => ({ ...old, [kind]: { file: e.target.files?.[0] } }))
                    }
                  />
                </label>
                <label className="grid gap-1 text-sm">
                  {t("Image URL")}
                  <Input
                    type="url"
                    value={art[kind]?.url ?? ""}
                    onChange={(e) => setArt((old) => ({ ...old, [kind]: { url: e.target.value } }))}
                  />
                </label>
              </fieldset>
            ))}
          </div>
        ) : (
          <fieldset disabled={busy || !!created} className="grid gap-3">
            {type === "show" ? (
              <p className="text-sm text-fg-muted">{t("Attach files on the Episodes tab.")}</p>
            ) : (
              <>
                <label className="grid gap-1 text-sm">
                  {t("Source type")}
                  <Select
                    searchable={false}
                    value={source.kind}
                    onChange={(e) =>
                      setSource({
                        ...source,
                        kind: e.target.value === "lazy" ? "lazy" : "file",
                        ref: "",
                      })
                    }
                  >
                    <option value="file">{t("Local file")}</option>
                    <option value="lazy">{t("Plugin source")}</option>
                  </Select>
                </label>
                <label className="grid gap-1 text-sm">
                  {t("Plugin ID")}
                  <Input
                    value={source.plugin}
                    onChange={(e) => setSource({ ...source, plugin: e.target.value })}
                  />
                </label>
                <label className="grid gap-1 text-sm">
                  {source.kind === "file" ? t("File path") : t("Stream ID")}
                  <Input
                    value={source.ref}
                    onChange={(e) => setSource({ ...source, ref: e.target.value })}
                  />
                </label>
              </>
            )}
            <label className="flex items-center gap-2 text-sm">
              <input
                type="checkbox"
                checked={search}
                onChange={(e) => setSearch(e.target.checked)}
              />
              {t("Enable release search")}
            </label>
            {search ? (
              <label className="grid gap-1 text-sm">
                {t("Search terms")}
                <Input
                  required
                  value={fields.searchTerms}
                  onChange={(e) => setFields({ ...fields, searchTerms: e.target.value })}
                />
              </label>
            ) : null}
          </fieldset>
        )}
      </form>
    </Drawer>
  );
}
