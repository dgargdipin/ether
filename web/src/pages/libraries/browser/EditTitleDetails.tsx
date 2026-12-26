import { Button, Input, Spinner, toast } from "@braedonsaunders/appkit-ui";
import { useId, useState } from "react";
import { createPortal } from "react-dom";
import { TrackLanguageSelect } from "../../viewers/shared";
import { ErrorPanel } from "../../../components/feedback";
import { t } from "../../../i18n";
import { api, apiFetch } from "../../../lib/api";
import { useAsync } from "../../../lib/hooks";
import { languageModelReady } from "../../settings/LanguageModel";
import type { DiscoverySettings } from "../../viewers/sections/WatchlistDefaults";
import { ManualTitleFields, type Fields } from "./ManualTitleFields";

type Details = { fields: Fields; locked: string[]; manualType?: string; type?: string };
type Edit = { fields?: Partial<Fields>; reset?: string[]; resetAll?: boolean };

export const titleEditsPath = (key: string) => `/catalog/title/${encodeURIComponent(key)}/edits`;
export const editTitleDetails = (key: string, edit: Edit) =>
  apiFetch<Details>(titleEditsPath(key), { method: "PATCH", body: JSON.stringify(edit) });

export function EditTitleDetails({
  titleKey,
  footer,
  onSaved,
  onClose,
}: {
  titleKey: string;
  footer: HTMLElement | null;
  onSaved: () => void;
  onClose: () => void;
}) {
  const formId = useId();
  const loaded = useAsync(
    (signal) => apiFetch<Details>(titleEditsPath(titleKey), { signal }),
    [titleKey],
  );
  const [updated, setUpdated] = useState<Details>();
  const [draft, setDraft] = useState<Partial<Fields>>({});
  const [busy, setBusy] = useState(false);
  const [still, setStill] = useState<File>();
  const [fileInput, setFileInput] = useState(0);
  const details = updated ?? loaded.data;
  if (loaded.error)
    return <ErrorPanel className="m-5" error={loaded.error} onRetry={() => void loaded.reload()} />;
  if (!details)
    return (
      <div className="grid min-h-64 place-items-center">
        <Spinner label={t("Loading title details")} />
      </div>
    );

  async function save(edit: Edit) {
    setBusy(true);
    try {
      if (edit.fields && still) {
        await apiFetch(`/catalog/title/${titleKey}/manual-artwork/still`, {
          method: "POST",
          headers: { "Content-Type": "application/octet-stream" },
          body: still,
        });
        setStill(undefined);
        setFileInput((old) => old + 1);
      }
      setUpdated(await editTitleDetails(titleKey, edit));
      if (edit.reset?.length) {
        setDraft((old) =>
          Object.fromEntries(Object.entries(old).filter(([key]) => !edit.reset?.includes(key))),
        );
      } else {
        setDraft({});
      }
      onSaved();
      toast.success(t("Changes saved"));
    } catch {
      toast.error(t("Could not save changes"));
    } finally {
      setBusy(false);
    }
  }

  const episode = details.type === "episode";
  return (
    <>
      <form
        id={formId}
        className="grid gap-4 p-5"
        onSubmit={(event) => {
          event.preventDefault();
          void save({ fields: draft });
        }}
      >
        <h2 className="text-base font-semibold">{t("Edit details")}</h2>
        <ManualTitleFields
          fields={{ ...details.fields, ...draft }}
          locked={details.locked}
          disabled={busy}
          showSearch={!!details.manualType}
          episode={episode}
          manualEpisode={details.manualType === "episode"}
          onChange={(field, value) => setDraft((old) => ({ ...old, [field]: value }))}
          onReset={(field) => void save({ reset: [field] })}
        />
        {episode ? (
          <div className="grid gap-2">
            <label className="grid gap-1 text-sm">
              {t("Still image")}
              <Input
                key={fileInput}
                type="file"
                accept="image/jpeg,image/png,image/webp"
                disabled={busy}
                onChange={(e) => setStill(e.target.files?.[0])}
              />
            </label>
            {details.locked.includes("stillImage") ? (
              <div className="flex flex-wrap items-center gap-3">
                <span className="text-xs text-fg-muted">{t("Locked")}</span>
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  disabled={busy}
                  onClick={() => void save({ reset: ["stillImage"] })}
                >
                  {t("Reset to source")}
                </Button>
              </div>
            ) : null}
          </div>
        ) : null}
        <DescriptionTranslation key={titleKey} titleKey={titleKey} />
      </form>
      {footer &&
        createPortal(
          <div className="flex flex-wrap items-center justify-end gap-2">
            {details.locked.length ? (
              <Button
                type="button"
                variant="ghost"
                className="mr-auto"
                disabled={busy}
                onClick={() => void save({ resetAll: true })}
              >
                {t("Reset all to source")}
              </Button>
            ) : null}
            <Button type="button" variant="outline" disabled={busy} onClick={onClose}>
              {t("Done")}
            </Button>
            <Button
              type="submit"
              form={formId}
              disabled={busy || (!still && !Object.keys(draft).length)}
            >
              {t("Save changes")}
            </Button>
          </div>,
          footer,
        )}
    </>
  );
}

function DescriptionTranslation({ titleKey }: { titleKey: string }) {
  const availability = useAsync(async (signal) => {
    const settings = await apiFetch<DiscoverySettings>("/discovery/settings", { signal });
    if (!settings.overviewTranslate) return false;
    return languageModelReady((await api.getConfig()).llm);
  }, []);
  const [language, setLanguage] = useState("fr");
  const [busy, setBusy] = useState(false);
  if (!availability.data) return null;
  return (
    <div className="grid gap-3 border-t border-border pt-4">
      <h2 className="text-base font-semibold">{t("Translate descriptions")}</h2>
      <div className="flex flex-wrap items-end gap-3">
        <div className="grid min-w-0 flex-1 gap-1 text-sm sm:min-w-48 sm:flex-none">
          <span>{t("Language")}</span>
          <TrackLanguageSelect
            ariaLabel={t("Language")}
            value={language}
            onChange={setLanguage}
            disabled={busy}
            allowOtherTags
          />
        </div>
        <Button
          type="button"
          variant="outline"
          disabled={busy || !language.trim()}
          onClick={async () => {
            setBusy(true);
            try {
              await apiFetch("/discovery/translate", {
                method: "POST",
                body: JSON.stringify({ key: titleKey, language: language.trim() }),
              });
              toast.success(t("Translation queued."));
            } catch (error) {
              toast.error((error as Error).message);
            } finally {
              setBusy(false);
            }
          }}
        >
          {t("Queue translation")}
        </Button>
      </div>
    </div>
  );
}
