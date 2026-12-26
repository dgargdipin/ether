import { SearchSelect } from "@braedonsaunders/appkit-ui";
import { X } from "lucide-react";
import { useState } from "react";
import { SaveBar, useDraft } from "../../components/SaveBar";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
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
  const label = t("Preferred original languages");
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
    <>
      <SettingsRow
        setting="viewer-recommendation-languages"
        title={label}
        control={
          <div className="w-full space-y-2 sm:w-72">
            {saved.error ? (
              <ErrorPanel error={saved.error} onRetry={() => void saved.reload()} />
            ) : !saved.data ? (
              <LoadingRows rows={1} />
            ) : (
              <>
                {selected.length > 0 ? (
                  <ul aria-label={label} className="flex flex-wrap gap-1.5">
                    {selected.map((code) => (
                      <li
                        key={code}
                        className="inline-flex items-center gap-1 rounded-full border border-border bg-bg-subtle py-0.5 pe-1.5 ps-2.5 text-xs text-fg"
                      >
                        <span className="font-medium">{name(code)}</span>
                        <button
                          type="button"
                          className="rounded p-0.5 text-fg-muted hover:bg-surface-hover hover:text-fg disabled:opacity-35 max-md:inline-flex max-md:min-h-10 max-md:min-w-10 max-md:items-center max-md:justify-center"
                          aria-label={t("Remove {name}", { name: name(code) })}
                          disabled={saving}
                          onClick={() => draft.setDraft(selected.filter((item) => item !== code))}
                        >
                          <X size={12} />
                        </button>
                      </li>
                    ))}
                  </ul>
                ) : null}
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
              </>
            )}
          </div>
        }
      />
      <SaveBar
        dirty={draft.dirty}
        saving={saving}
        error={error}
        onSave={save}
        onDiscard={() => {
          draft.reset();
          setError(null);
        }}
      />
    </>
  );
}
