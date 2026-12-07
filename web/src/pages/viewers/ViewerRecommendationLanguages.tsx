import { Button, SearchSelect, SettingsSection } from "@braedonsaunders/appkit-ui";
import { X } from "lucide-react";
import { useState } from "react";
import { Link } from "react-router-dom";
import { useDraft } from "../../components/SaveBar";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { t, tx } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import { useLocale } from "../../i18n/react";
import { api, apiFetch } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { LANGUAGE_TAGS } from "../libraries/browser/CatalogPickers";
import { baseLanguage } from "../setup/language";
import { trackLanguageName } from "./shared";

export function ViewerRecommendationLanguages({ id }: { id: number }) {
  const endpoint = `/viewers/${id}/recommendation-languages`;
  const saved = useAsync((signal) => apiFetch<{ languages: string[] }>(endpoint, { signal }), [id]);
  const facets = useAsync(() => api.facets("mixed", "language"), []);
  const draft = useDraft(saved.data?.languages);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const { locale } = useLocale();
  const selected = draft.draft ?? [];
  const label = t("Languages I'd like more of");
  const name = (code: string) => trackLanguageName(code === "cn" ? "yue" : code, locale);
  const options = [
    ...new Set([...LANGUAGE_TAGS.map(baseLanguage), ...(facets.data ?? []).map((f) => f.key)]),
  ]
    .filter((code) => !selected.includes(code))
    .map((code) => ({ value: code, label: name(code) }))
    .sort((a, b) => a.label.localeCompare(b.label, locale));
  const save = async () => {
    setSaving(true);
    setError(null);
    try {
      saved.setData(
        await apiFetch(endpoint, { method: "PUT", body: JSON.stringify({ languages: selected }) }),
      );
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  };
  return (
    <SettingsSection
      title={label}
      description={t(
        "Titles originally made in these languages can appear higher in recommendations. Other languages still appear.",
      )}
    >
      <div className="space-y-3 px-5 py-4">
        <p className="text-sm text-fg-muted">
          {tx("To limit what appears, use {collections} for a row or {rules} for this viewer.", {
            collections: (
              <Link className="text-primary underline" to="/collections">
                {t("collection rules")}
              </Link>
            ),
            rules: (
              <Link className="text-primary underline" to={`/viewers/${id}/limits`}>
                {t("Catalogue rules")}
              </Link>
            ),
          })}
        </p>
        {saved.error ? (
          <ErrorPanel error={saved.error} onRetry={() => void saved.reload()} />
        ) : !saved.data ? (
          <LoadingRows rows={1} />
        ) : (
          <div className="space-y-3">
            {selected.length > 0 ? (
              <ul aria-label={label} className="flex flex-wrap gap-2">
                {selected.map((code) => (
                  <li key={code}>
                    <Button
                      size="sm"
                      variant="outline"
                      aria-label={t("Remove {name}", { name: name(code) })}
                      disabled={saving}
                      onClick={() => draft.setDraft(selected.filter((item) => item !== code))}
                    >
                      {name(code)} <X size={14} />
                    </Button>
                  </li>
                ))}
              </ul>
            ) : null}
            <div className="flex flex-wrap items-center gap-2">
              <SearchSelect
                {...searchSelectLabels()}
                ariaLabel={label}
                placeholder={t("Add language…")}
                options={options}
                value=""
                searchable
                disabled={saving}
                onChange={(code) => code && draft.setDraft([...selected, code])}
              />
              <Button disabled={saving || !draft.dirty} onClick={() => void save()}>
                {t("Save changes")}
              </Button>
            </div>
          </div>
        )}
        {error ? <ErrorPanel error={error} /> : null}
      </div>
    </SettingsSection>
  );
}
