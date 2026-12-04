import { Button, SearchSelect, toast } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { MutationError } from "../../components/feedback";
import { t } from "../../i18n";
import { api, apiFetch } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { normalizePosters, posterPayload, POSTER_SERVICES } from "../settings/PosterAccounts";
export function PosterProviders({ onSaved }: { onSaved: () => void }) {
  const config = useAsync(async () => normalizePosters((await api.getConfig()).posters), []);
  const [error, setError] = useState<unknown>(null);
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState(false);
  return (
    <section className="metadata-control-section">
      <div className="metadata-section-title">
        <h3 data-setting="poster-source">{t("Poster source")}</h3>
      </div>
      <SearchSelect
        className="w-full"
        ariaLabel={t("Poster source")}
        options={[
          { value: "tmdb", label: "TMDB" },
          { value: "owner", label: t("Your posters (PosterFlow/folder), then TMDB") },
          ...POSTER_SERVICES.filter((s) => config.data?.accounts?.[s.id]?.enabled).map((s) => ({
            value: s.id,
            label: s.name,
          })),
        ]}
        disabled={!config.data || saving}
        value={config.data?.source ?? "tmdb"}
        onChange={async (source) => {
          setSaving(true);
          setError(null);
          try {
            const result = await apiFetch<{ value: NonNullable<typeof config.data> }>(
              "/config/posters",
              {
                method: "PUT",
                body: JSON.stringify(posterPayload({ ...config.data!, source })),
              },
            );
            config.setData(normalizePosters(result.value));
            setSaved(true);
            onSaved();
            toast.success(t("Poster provider saved"));
          } catch (e) {
            setError(e);
          } finally {
            setSaving(false);
          }
        }}
      />
      {saved ? (
        <p className="mt-2 text-xs text-fg-muted" role="status">
          {t(
            "Apps reload posters the next time they open a library; some may need to be restarted.",
          )}
        </p>
      ) : null}
      {error || config.error ? (
        <>
          <MutationError error={error || config.error} />
          <Button onClick={() => void config.reload()}>{t("Retry")}</Button>
        </>
      ) : null}
    </section>
  );
}
