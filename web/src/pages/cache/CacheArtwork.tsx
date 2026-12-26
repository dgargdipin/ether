import {
  Button,
  SettingsRow as CompactRow,
  SettingsSection,
  Spinner,
  toast,
} from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { SettingsRow } from "../../components/SettingsRow";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { ErrorPanel } from "../../components/feedback";
import { NumberInput } from "../../components/fields";
import { t } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import { formatBytes, formatNumber } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import type { OverlayCacheStats } from "../metadata/model";
import { environmentLockNote } from "../settings/SchemaForm";

const GiB = 1024 ** 3;

export type ArtworkStorage = {
  totalBytes: number;
  keptBytes: number;
  workingBytes: number;
  images: number;
  packs: number;
  budgetBytes: number;
  fixedBytes: number;
  locked: boolean;
};

export function useArtworkStorage(active: boolean) {
  const storage = useAsync(
    (signal) =>
      active ? apiFetch<ArtworkStorage>("/cache/artwork", { signal }) : Promise.resolve(null),
    [active],
  );
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  async function change(path: string, init: RequestInit) {
    setBusy(true);
    setError(null);
    try {
      await apiFetch(path, init);
      await storage.reload();
      return true;
    } catch (err) {
      setError(err);
      return false;
    } finally {
      setBusy(false);
    }
  }

  return { storage, change, busy, error };
}

export function CacheArtwork({ artwork }: { artwork: ReturnType<typeof useArtworkStorage> }) {
  const { storage, change, busy, error } = artwork;
  const [draft, setDraft] = useState<number | null>(null);
  const [clearing, setClearing] = useState(false);
  const rendered = useAsync(
    (signal) => apiFetch<OverlayCacheStats>("/discovery/overlays/cache", { signal }),
    [],
  );

  async function clearRenderedPosters() {
    setClearing(true);
    try {
      const stats = await apiFetch<OverlayCacheStats>("/discovery/overlays/cache", {
        method: "DELETE",
      });
      rendered.setData(stats);
      toast.success(t("Rendered poster cache cleared"));
    } catch (err) {
      toast.error(t("Couldn't clear cache"), { description: errorMessage(err) });
    } finally {
      setClearing(false);
    }
  }

  const data = storage.data;
  if (!data) {
    return storage.error ? (
      <ErrorPanel error={storage.error} onRetry={() => void storage.reload()} />
    ) : (
      <Spinner />
    );
  }

  const budget = draft ?? data.fixedBytes;
  const automatic = budget === 0;
  const counts = [
    [t("Total on disk"), formatBytes(data.totalBytes)],
    [t("Kept artwork"), formatBytes(data.keptBytes)],
    [t("Working artwork"), formatBytes(data.workingBytes)],
    [t("Images"), formatNumber(data.images)],
  ];

  return (
    <div className="mx-auto w-full max-w-[1600px] space-y-5 p-4 sm:p-5">
      {error ? <ErrorPanel error={error} /> : null}
      <SettingsSection title={t("Storage used")}>
        {counts.map(([label, value]) => (
          <CompactRow key={label} title={label} control={<span>{value}</span>} />
        ))}
        <CompactRow
          title={t("Rendered posters")}
          control={
            <div className="flex items-center gap-2">
              <span aria-live="polite" className="tabular-nums">
                {rendered.data
                  ? formatBytes(rendered.data.diskBytes + rendered.data.memoryBytes)
                  : "—"}
              </span>
              <Button
                size="sm"
                variant="ghost"
                aria-label={clearing ? t("Clearing cache…") : t("Clear rendered posters")}
                disabled={clearing || rendered.loading}
                onClick={() => void clearRenderedPosters()}
              >
                {clearing ? t("Clearing cache…") : t("Clear")}
              </Button>
            </div>
          }
        />
      </SettingsSection>
      <SettingsSection
        title={t("Budget")}
        footer={
          draft !== null && draft !== data.fixedBytes ? (
            <Button
              disabled={busy}
              onClick={async () => {
                if (
                  await change("/cache/artwork", {
                    method: "PUT",
                    body: JSON.stringify({ fixedBytes: budget }),
                  })
                ) {
                  setDraft(null);
                }
              }}
            >
              {t("Save budget")}
            </Button>
          ) : undefined
        }
      >
        <SettingsRow
          setting="artwork-budget"
          title={t("Artwork budget")}
          description={data.locked ? environmentLockNote("ETHER_ARTWORK_BUDGET_BYTES") : undefined}
          control={
            <ToolbarPicker
              ariaLabel={t("Artwork budget")}
              value={automatic ? "automatic" : "fixed"}
              searchable={false}
              disabled={data.locked || busy}
              onChange={(mode) =>
                setDraft(mode === "automatic" ? 0 : Math.max(GiB / 4, data.budgetBytes))
              }
              options={[
                { value: "automatic", label: t("Automatic") },
                { value: "fixed", label: t("Fixed size") },
              ]}
            />
          }
        />
        {!automatic && (
          <SettingsRow
            setting="artwork-fixed-budget"
            title={<label htmlFor="artwork-fixed-size">{t("Fixed size")}</label>}
            control={
              <span className="flex items-center gap-2">
                <NumberInput
                  id="artwork-fixed-size"
                  className="w-28"
                  min={0.01}
                  step={0.25}
                  disabled={data.locked || busy}
                  value={budget / GiB}
                  onChange={(value) => setDraft(Math.max(1, Math.round(value * GiB)))}
                />
                <span className="text-xs text-fg-muted">GiB</span>
              </span>
            }
          />
        )}
        <CompactRow
          title={t("Current budget")}
          description={
            data.keptBytes > data.budgetBytes ? t("Kept artwork is over the budget.") : undefined
          }
          control={<span>{formatBytes(data.budgetBytes)}</span>}
        />
      </SettingsSection>
    </div>
  );
}
