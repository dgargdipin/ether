import { Button, Input } from "@braedonsaunders/appkit-ui";
import { Link2 } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { t } from "../../../i18n";
import { ApiError, apiFetch } from "../../../lib/api";
import { useMediaQuery } from "../../../lib/hooks";
import { fieldLabels, type Fields } from "./ManualTitleFields";

type LinkFields = Omit<Fields, "searchTerms"> & {
  cast: string[];
  imdb: string;
  tmdb: string;
  tvdb: string;
};

type LinkPreview = {
  fields: Partial<Omit<LinkFields, "imdb" | "tmdb" | "tvdb">> & {
    ids?: { imdb?: string; tmdb?: number; tvdb?: number };
  };
  artworkUrl?: string;
  ai: "used" | "unconfigured" | "unavailable";
};

const format = (value: LinkFields[keyof LinkFields]) =>
  Array.isArray(value) ? value.join(", ") : value === "Unrated" ? t("Unrated") : value || "";

export function FillTitleFromLink({
  current,
  currentArtwork,
  onApply,
}: {
  current: LinkFields;
  currentArtwork?: string;
  onApply: (fields: Partial<LinkFields>, artworkUrl?: string) => void;
}) {
  const compact = useMediaQuery("(max-width: 767px)");
  const [open, setOpen] = useState(false);
  const [url, setUrl] = useState("");
  const [preview, setPreview] = useState<LinkPreview>();
  const [includeArtwork, setIncludeArtwork] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<"invalid" | "fetch">();
  const pending = useRef<AbortController>(null);
  useEffect(() => () => pending.current?.abort(), []);

  async function read() {
    if (pending.current) return;
    const controller = new AbortController();
    pending.current = controller;
    setBusy(true);
    setPreview(undefined);
    setIncludeArtwork(false);
    setError(undefined);
    try {
      const draft = await apiFetch<LinkPreview>("/metadata/manual-titles/link-preview", {
        method: "POST",
        body: JSON.stringify({ url: url.trim() }),
        signal: controller.signal,
      });
      if (!controller.signal.aborted) setPreview(draft);
    } catch (err) {
      if (!controller.signal.aborted) {
        setError(
          err instanceof ApiError && err.code === "invalid_title_link" ? "invalid" : "fetch",
        );
      }
    } finally {
      if (pending.current === controller) {
        pending.current = null;
        setBusy(false);
      }
    }
  }

  function close() {
    pending.current?.abort();
    pending.current = null;
    setBusy(false);
    setOpen(false);
    setUrl("");
    setPreview(undefined);
    setIncludeArtwork(false);
    setError(undefined);
  }

  if (!open) {
    return (
      <Button type="button" variant="outline" size="sm" onClick={() => setOpen(true)}>
        <Link2 size={16} aria-hidden="true" />
        {t("Fill from a link")}
      </Button>
    );
  }

  const labels = {
    ...fieldLabels(),
    cast: t("Cast"),
    imdb: t("IMDb ID"),
    tmdb: t("TMDB ID"),
    tvdb: t("TVDB ID"),
  };
  const { ids, ...suggestions } = preview?.fields ?? {};
  const next: Partial<LinkFields> = {
    ...suggestions,
    imdb: ids?.imdb,
    tmdb: ids?.tmdb ? String(ids.tmdb) : undefined,
    tvdb: ids?.tvdb ? String(ids.tvdb) : undefined,
  };
  // A release date determines the saved year. Show its removal if the
  // draft changes the year without supplying a replacement date.
  if (
    next.year &&
    !next.releaseDate &&
    current.releaseDate &&
    Number(current.releaseDate.slice(0, 4)) !== next.year
  ) {
    next.releaseDate = "";
  }
  const changes = (Object.keys(current) as (keyof LinkFields)[]).filter((key) => {
    const value = next[key];
    return value !== undefined && format(value) !== format(current[key]);
  });
  const patch = Object.fromEntries(changes.map((key) => [key, next[key]]));
  const artwork = preview?.artworkUrl !== currentArtwork ? preview?.artworkUrl : undefined;

  return (
    <section
      aria-label={t("Fill from a link")}
      className="w-full space-y-3 rounded-lg border border-border bg-surface p-3"
    >
      <div className="flex flex-wrap items-end gap-2">
        <label className="grid min-w-0 flex-1 basis-56 gap-1.5 text-sm font-medium">
          {t("Page link")}
          <Input
            autoFocus
            inputMode="url"
            autoComplete="off"
            maxLength={4096}
            value={url}
            disabled={busy}
            placeholder="https://"
            onChange={(event) => {
              setUrl(event.target.value);
              setPreview(undefined);
              setIncludeArtwork(false);
              setError(undefined);
            }}
            onKeyDown={(event) => {
              if (event.key === "Enter" && !event.nativeEvent.isComposing) {
                event.preventDefault();
                if (url.trim()) void read();
              }
            }}
          />
        </label>
        <Button
          type="button"
          variant="outline"
          disabled={busy || !url.trim()}
          onClick={() => void read()}
        >
          {busy ? t("Reading page…") : t("Read page")}
        </Button>
      </div>
      {busy ? (
        <span className="sr-only" role="status">
          {t("Reading page…")}
        </span>
      ) : null}
      {error ? (
        <p role="alert" className="text-sm text-danger">
          {error === "invalid"
            ? t("Enter a public web link.")
            : t("Could not read this page. Try another public link.")}
        </p>
      ) : null}
      {preview ? (
        <div className="space-y-3">
          <div role="status" className="space-y-1 text-sm">
            <h3 className="font-medium">{t("Review suggested changes")}</h3>
            {preview.ai === "unconfigured" ? (
              <p className="text-fg-muted">
                {t("With AI configured, Ether can fill in more from the page.")}
              </p>
            ) : preview.ai === "unavailable" ? (
              <p className="text-fg-muted">
                {t("AI could not read this page. Suggestions use the page’s structured data.")}
              </p>
            ) : null}
            {!changes.length && !artwork ? (
              <p className="text-fg-muted">{t("No changes")}</p>
            ) : null}
          </div>
          {changes.length || artwork ? (
            compact ? (
              <div className="divide-y divide-border rounded-md border border-border text-sm">
                {changes.map((key) => (
                  <div key={key} className="space-y-1.5 p-3">
                    <p className="break-words font-medium">{labels[key]}</p>
                    <p className="break-words rounded bg-danger/5 px-2 py-1 text-fg-muted">
                      <span className="text-xs font-medium">{t("Current")}: </span>
                      {format(current[key]) || "—"}
                    </p>
                    <p className="break-words rounded bg-success/10 px-2 py-1">
                      <span className="text-xs font-medium">{t("Suggested")}: </span>
                      {format(next[key]!) || "—"}
                    </p>
                  </div>
                ))}
                {artwork ? (
                  <div className="space-y-1.5 p-3">
                    <p className="break-words font-medium">{t("Poster")}</p>
                    <p className="break-words rounded bg-danger/5 px-2 py-1 text-fg-muted">
                      <span className="text-xs font-medium">{t("Current")}: </span>
                      {currentArtwork || "—"}
                    </p>
                    <p className="break-all rounded bg-success/10 px-2 py-1">
                      <span className="text-xs font-medium">{t("Suggested")}: </span>
                      {artwork}
                    </p>
                  </div>
                ) : null}
              </div>
            ) : (
              <div className="max-h-72 overflow-auto rounded-md border border-border">
                <table className="w-full table-fixed text-left text-sm">
                  <thead className="sticky top-0 bg-surface text-xs text-fg-muted">
                    <tr>
                      <th scope="col" className="w-1/4 p-2">
                        {t("Field")}
                      </th>
                      <th scope="col" className="p-2">
                        {t("Current")}
                      </th>
                      <th scope="col" className="p-2">
                        {t("Suggested")}
                      </th>
                    </tr>
                  </thead>
                  <tbody>
                    {changes.map((key) => (
                      <tr key={key} className="border-t border-border align-top">
                        <th scope="row" className="break-words p-2 font-medium">
                          {labels[key]}
                        </th>
                        <td className="break-words bg-danger/5 p-2 text-fg-muted">
                          {format(current[key]) || "—"}
                        </td>
                        <td className="break-words bg-success/10 p-2">
                          {format(next[key]!) || "—"}
                        </td>
                      </tr>
                    ))}
                    {artwork ? (
                      <tr className="border-t border-border align-top">
                        <th scope="row" className="break-words p-2 font-medium">
                          {t("Poster")}
                        </th>
                        <td className="break-words bg-danger/5 p-2 text-fg-muted">
                          {currentArtwork || "—"}
                        </td>
                        <td className="break-all bg-success/10 p-2">{artwork}</td>
                      </tr>
                    ) : null}
                  </tbody>
                </table>
              </div>
            )
          ) : null}
          {artwork ? (
            <label className="flex items-start gap-2 text-sm max-md:min-h-10 max-md:items-center">
              <input
                className="mt-0.5"
                type="checkbox"
                checked={includeArtwork}
                onChange={(event) => setIncludeArtwork(event.target.checked)}
              />
              {t("Download this poster when I create the title")}
            </label>
          ) : null}
        </div>
      ) : null}
      <div className="flex flex-wrap justify-end gap-2">
        <Button type="button" variant="ghost" onClick={close}>
          {t("Cancel")}
        </Button>
        {preview ? (
          <Button
            type="button"
            disabled={!changes.length && !includeArtwork}
            onClick={() => {
              onApply(patch, includeArtwork ? artwork : undefined);
              close();
            }}
          >
            {t("Apply to form")}
          </Button>
        ) : null}
      </div>
    </section>
  );
}
