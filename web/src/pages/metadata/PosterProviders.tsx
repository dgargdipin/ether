import { Button, Spinner, toast } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { MutationError } from "../../components/feedback";
import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { SourceOrder, type SourceChoice } from "./SourceOrder";

export type PosterSourceRegistry = {
  order: string[];
  sources: (SourceChoice & { configured: boolean; setup: string })[];
};

function posterSourceLabel(id: string, fallback: string): string {
  switch (id) {
    case "owner":
      return t("Your posters");
    case "custom":
      return t("Custom posters");
    case "tmdb":
      return "TMDB";
    case "tvdb":
      return "TVDB";
    case "fanart":
      return "Fanart.tv";
    default:
      return fallback;
  }
}

export function PosterProviders({
  onSaved,
  hideHeading = false,
}: {
  onSaved: () => void;
  hideHeading?: boolean;
}) {
  const registry = useAsync(
    () => apiFetch<PosterSourceRegistry>("/discovery/overlays/poster-sources"),
    [],
  );
  const [error, setError] = useState<unknown>(null);
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState(false);

  async function save(order: string[]) {
    setSaving(true);
    setError(null);
    try {
      await apiFetch("/config/posters", {
        method: "PUT",
        body: JSON.stringify({ order }),
      });
      registry.setData({ ...registry.data!, order });
      setSaved(true);
      onSaved();
      toast.success(t("Poster provider saved"));
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  }

  return (
    <section
      className={hideHeading ? "min-w-0 space-y-2" : "metadata-control-section"}
      data-setting={hideHeading ? "poster-source" : undefined}
    >
      {!hideHeading ? (
        <div className="metadata-section-title">
          <h3 data-setting="poster-source">{t("Poster source")}</h3>
        </div>
      ) : null}
      {registry.loading && !registry.data ? <Spinner /> : null}
      {registry.data ? (
        <>
          <p className="mb-2 text-sm text-fg-muted">{t("Posters are tried from top to bottom.")}</p>
          <SourceOrder
            label={t("Poster source")}
            sources={registry.data.sources.map((source) => ({
              ...source,
              label: posterSourceLabel(source.id, source.label),
              setup:
                source.id === "custom" && !source.configured
                  ? `/services/overview?search=${encodeURIComponent(t("Custom posters"))}`
                  : source.configured
                    ? undefined
                    : source.setup,
            }))}
            order={registry.data.order}
            onChange={(order) => void save(order)}
            disabled={saving}
            keepOne
          />
        </>
      ) : null}
      {saved ? (
        <p className="mt-2 text-xs text-fg-muted" role="status">
          {t(
            "Apps reload posters the next time they open a library; some may need to be restarted.",
          )}
        </p>
      ) : null}
      {error || registry.error ? (
        <>
          <MutationError error={error || registry.error} />
          <Button
            onClick={() => {
              setError(null);
              void registry.reload();
            }}
          >
            {t("Retry")}
          </Button>
        </>
      ) : null}
    </section>
  );
}
