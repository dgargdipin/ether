import { Button, Switch } from "@braedonsaunders/appkit-ui";
import { Flame } from "lucide-react";
import { useState } from "react";
import { ErrorPanel } from "../../components/feedback";
import { TitleSearch } from "../../components/pickers";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import type { TitleCard } from "../../lib/contract";
import { useAsync } from "../../lib/hooks";

type Warming = { titles: { key: number; title: string }[]; speculative: boolean };
const path = "/cache/warming";

export function saveWarmingPin(key: number, pinned: boolean) {
  return apiFetch(path, { method: "POST", body: JSON.stringify({ key, pinned }) });
}

function canPin(title: TitleCard) {
  const key = Number(title.key);
  return (title.type === "movie" || title.type === "show") && Number.isSafeInteger(key) && key > 0;
}

export function WarmingControls({ titleKey }: { titleKey: string }) {
  const state = useAsync(() => apiFetch<Warming>(path), [titleKey]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  async function save(key: number, pinned: boolean) {
    setBusy(true);
    setError(null);
    try {
      await saveWarmingPin(key, pinned);
      await state.reload();
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  }
  const data = state.data;
  const pinned = data?.titles.some((x) => x.key === Number(titleKey)) ?? false;
  const problem =
    state.error || error ? (
      <ErrorPanel
        error={error ?? state.error}
        onRetry={() => {
          setError(null);
          void state.reload();
        }}
      />
    ) : null;
  return (
    <>
      <Button
        size="sm"
        variant="ghost"
        className="justify-start"
        aria-pressed={pinned}
        disabled={!data || busy}
        onClick={() => void save(Number(titleKey), !pinned)}
      >
        <Flame size={14} fill={pinned ? "currentColor" : "none"} />
        {t("Keep warm")}
      </Button>
      {problem}
    </>
  );
}

/** Rows inside the Managed local shelf section. New pins save on selection. */
export function WarmingPolicy({
  keys,
  speculative,
  disabled,
  pinningKey,
  onPin,
  onRemove,
  onSpeculativeChange,
}: {
  keys: number[];
  speculative: boolean;
  disabled: boolean;
  pinningKey: string | null;
  onPin: (key: string) => Promise<void>;
  onRemove: (key: number) => void;
  onSpeculativeChange: (value: boolean) => void;
}) {
  const state = useAsync((signal) => apiFetch<Warming>(path, { signal }), []);
  const [pinFailed, setPinFailed] = useState(false);
  async function pin(title: TitleCard) {
    setPinFailed(false);
    try {
      await onPin(title.key);
      await state.reload();
    } catch {
      setPinFailed(true);
    }
  }
  return (
    <>
      <SettingsRow
        setting="keep-warm"
        stacked
        title={t("Pinned titles")}
        description={
          <>
            {t("These titles stay ready to start instantly.")}{" "}
            {t(
              "Choose Keep warm on any movie or show to add it. Pinned titles use your cache budget after next episodes.",
            )}
          </>
        }
      >
        <div className="space-y-3">
          {keys.length ? (
            <ul className="divide-y divide-border rounded-lg border border-border bg-bg-subtle/40 px-3 md:max-h-40 md:overflow-y-auto">
              {keys.map((key) => (
                <li key={key} className="flex items-center justify-between gap-3 py-2 text-sm">
                  <span className="min-w-0 truncate text-fg">
                    {state.data?.titles.find((title) => title.key === key)?.title ?? key}
                  </span>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    disabled={disabled}
                    onClick={() => onRemove(key)}
                  >
                    {t("Remove")}
                  </Button>
                </li>
              ))}
            </ul>
          ) : (
            <p className="text-sm text-fg-muted">{t("No titles yet")}</p>
          )}
          <TitleSearch
            action="add"
            placeholder={t("Find a movie or show…")}
            includeUnbrowsable
            filterResults={canPin}
            excludeKeys={new Set(keys.map(String))}
            disabled={disabled}
            busyKey={pinningKey ?? undefined}
            onPick={(title) => void pin(title)}
          />
          {pinFailed ? (
            <p className="text-sm text-danger" role="alert">
              {t("Couldn't save")}
            </p>
          ) : null}
        </div>
      </SettingsRow>
      <SettingsRow
        setting="speculative-warming"
        title={<label htmlFor="speculative-warming">{t("Speculative warming")}</label>}
        description={
          speculative
            ? t("Warms other likely plays when cache space is available.")
            : t("Off: only pins, watchlists and what people are watching.")
        }
        control={
          <Switch
            id="speculative-warming"
            aria-label={t("Speculative warming")}
            checked={speculative}
            disabled={disabled}
            onChange={(e) => onSpeculativeChange(e.currentTarget.checked)}
          />
        }
      />
      {state.error ? (
        <div className="px-5 py-3">
          <ErrorPanel error={state.error} onRetry={() => void state.reload()} />
        </div>
      ) : null}
    </>
  );
}
