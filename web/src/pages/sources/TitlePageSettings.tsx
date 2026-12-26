import { Select, toast } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { useApp } from "../../app-context";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { SaveBar } from "../../components/SaveBar";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { api } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import type { EtherConfig } from "../../lib/types";

export function TitlePageSettings() {
  const { boot } = useApp();
  const config = useAsync(() => api.getSection<EtherConfig["resolver"]>("resolver"), []);
  const [draft, setDraft] = useState<boolean>();
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  if (config.error) return <ErrorPanel error={config.error} onRetry={() => void config.reload()} />;
  if (!config.data) return <LoadingRows rows={1} />;

  const field = "resolver.searchAllOnTitleOpen";
  const environment = boot.environmentLocks?.[field];
  const locked = Boolean(environment || boot.locked?.includes(field));
  const saved = config.data.value.searchAllOnTitleOpen ?? false;
  const searchAll = draft ?? saved;
  const title = t("When a title page opens");

  return (
    <div className="rounded-xl border border-border bg-surface px-1 sm:px-4">
      <SettingsRow
        setting="title-page-sources"
        title={title}
        description={environment ? t("Managed by an environment variable") : undefined}
        control={
          <Select
            aria-label={title}
            disabled={locked || saving}
            value={searchAll ? "all" : "free"}
            onChange={(event) => {
              setDraft(event.currentTarget.value === "all");
              setError(null);
            }}
          >
            <option value="free">{t("Check free sources (default)")}</option>
            <option value="all">{t("Search all sources")}</option>
          </Select>
        }
      />
      <SaveBar
        dirty={!locked && searchAll !== saved}
        saving={saving}
        error={error}
        onDiscard={() => {
          setDraft(undefined);
          setError(null);
        }}
        onSave={async () => {
          setSaving(true);
          setError(null);
          try {
            await api.putSection("resolver", { searchAllOnTitleOpen: searchAll });
            await config.reload();
            setDraft(undefined);
            toast.success(t("Changes saved"));
          } catch (err) {
            setError(err);
          } finally {
            setSaving(false);
          }
        }}
      />
    </div>
  );
}
