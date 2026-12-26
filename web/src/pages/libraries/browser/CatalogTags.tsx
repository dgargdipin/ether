import { Badge, Button, Input } from "@braedonsaunders/appkit-ui";
import { useId, useState } from "react";
import { t } from "../../../i18n";
import { apiFetch } from "../../../lib/api";
import { useAsync } from "../../../lib/hooks";
import { Drawer } from "../../../components/Drawer";
import { ErrorPanel, LoadingInline } from "../../../components/feedback";

const tagsPath = (key: string) => `/catalog/title/${encodeURIComponent(key)}/tags`;

export function useCatalogTags(titleKey: string | undefined) {
  return useAsync(
    (signal) =>
      titleKey
        ? apiFetch<{ tags: string[] }>(tagsPath(titleKey), { signal })
        : Promise.resolve(undefined),
    [],
    titleKey,
  );
}

export function CatalogTags({ state }: { state: ReturnType<typeof useCatalogTags> }) {
  const tags = state.data?.tags ?? [];
  return (
    <section>
      <h3>{t("Tags")}</h3>
      {state.error ? (
        <ErrorPanel error={state.error} onRetry={state.reload} />
      ) : tags.length ? (
        <div className="flex flex-wrap gap-2">
          {tags.map((tag) => (
            <Badge key={tag} variant="outline" className="max-w-full whitespace-normal break-all">
              {tag}
            </Badge>
          ))}
        </div>
      ) : state.loading ? (
        <LoadingInline />
      ) : (
        <p>{t("No tags")}</p>
      )}
    </section>
  );
}

export function EditCatalogTags({
  titleKey,
  tags,
  onSaved,
  onClose,
}: {
  titleKey: string;
  tags: string[];
  onSaved: () => Promise<void>;
  onClose: () => void;
}) {
  const formId = useId();
  const [draft, setDraft] = useState(tags.join(", "));
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  return (
    <Drawer
      open
      size="sm"
      title={t("Edit tags")}
      onClose={() => {
        if (!saving) onClose();
      }}
      footer={
        <>
          <Button variant="outline" disabled={saving} onClick={onClose}>
            {t("Cancel")}
          </Button>
          <Button type="submit" form={formId} disabled={saving}>
            {t("Save")}
          </Button>
        </>
      }
    >
      <form
        id={formId}
        className="grid gap-3"
        onSubmit={async (event) => {
          event.preventDefault();
          if (saving) return;
          setSaving(true);
          setError(null);
          try {
            const tags = [
              ...new Set(
                draft
                  .split(",")
                  .map((tag) => tag.trim())
                  .filter(Boolean),
              ),
            ];
            await apiFetch(tagsPath(titleKey), {
              method: "PUT",
              body: JSON.stringify({ tags }),
            });
            await onSaved();
            onClose();
          } catch (error) {
            setError(error);
          } finally {
            setSaving(false);
          }
        }}
      >
        {error ? <ErrorPanel error={error} onRetry={() => setError(null)} /> : null}
        <label className="grid gap-1 text-sm font-medium">
          {t("Tags")}
          <Input
            value={draft}
            placeholder={t("Separate with commas")}
            onChange={(event) => setDraft(event.currentTarget.value)}
            autoFocus
            disabled={saving}
            maxLength={1040}
          />
        </label>
      </form>
    </Drawer>
  );
}
