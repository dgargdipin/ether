import { Badge, SettingsSection, Switch } from "@braedonsaunders/appkit-ui";
import { useCallback, useEffect, useState } from "react";
import { SEASON_CHANGED, type Season } from "../../components/SeasonLayer";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";

/** One occasion a seasons plugin lets the viewer switch off. */
export interface SeasonChoice {
  key: string;
  pluginId: string;
  id: string;
  name: string;
  accent?: string;
  active: boolean;
  /** Always on: shown, but the viewer cannot switch it off. */
  locked?: boolean;
}

export interface SeasonPrefs {
  allOff: boolean;
  off: string[];
  choices: SeasonChoice[];
  season?: Season | null;
}

async function call(
  token: string,
  body?: { allOff: boolean; off: string[] },
): Promise<SeasonPrefs> {
  const res = await fetch("/ether/api/me/season/prefs", {
    method: body ? "PUT" : "GET",
    headers: {
      Authorization: `Bearer ${token}`,
      "X-Ether-Request": "1",
      ...(body ? { "Content-Type": "application/json" } : {}),
    },
    body: body ? JSON.stringify(body) : undefined,
  });
  if (!res.ok) throw new Error(String(res.status));
  const data = (await res.json()) as Partial<SeasonPrefs> | null;
  // An older server, or anything that is not this shape, means no choice.
  return {
    allOff: data?.allOff === true,
    off: Array.isArray(data?.off) ? data.off : [],
    choices: Array.isArray(data?.choices) ? data.choices : [],
    season: data?.season ?? null,
  };
}

/**
 * The viewer's own seasonal theme switch on /ether/me: every theme off, or
 * single occasions. Hidden when no installed plugin lets viewers choose.
 */
export function SeasonalThemes({ token }: { token: string }) {
  const [prefs, setPrefs] = useState<SeasonPrefs | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState(false);

  useEffect(() => {
    let active = true;
    setPrefs(null);
    void call(token)
      .then((next) => active && setPrefs(next))
      .catch(() => {
        // Keep the portal clean when themes are unavailable.
      });
    return () => {
      active = false;
    };
  }, [token]);

  const save = useCallback(
    async (allOff: boolean, off: string[]) => {
      if (!prefs || busy) return;
      setBusy(true);
      setError(false);
      try {
        const next = await call(token, { allOff, off });
        setPrefs(next);
        window.dispatchEvent(new CustomEvent(SEASON_CHANGED, { detail: next.season ?? null }));
      } catch {
        setError(true);
      } finally {
        setBusy(false);
      }
    },
    [prefs, busy, token],
  );

  if (!prefs || prefs.choices.length === 0) return null;
  const off = new Set(prefs.off);
  // Locked occasions stay on, so they are listed even with every theme off.
  const listed = prefs.allOff ? prefs.choices.filter((c) => c.locked) : prefs.choices;
  const toggle = (key: string, show: boolean) => {
    const next = new Set(off);
    if (show) next.delete(key);
    else next.add(key);
    void save(false, [...next]);
  };

  return (
    <SettingsSection title={t("Seasonal themes")}>
      <SettingsRow
        setting="me-seasonal-themes"
        className="max-sm:flex-row max-sm:items-center"
        title={t("Show seasonal themes")}
        control={
          <Switch
            aria-label={t("Show seasonal themes")}
            checked={!prefs.allOff}
            disabled={busy}
            onChange={() => void save(!prefs.allOff, prefs.off)}
          />
        }
      />
      {listed.length > 0 ? (
        <div className="px-5 py-4">
          <fieldset className="min-w-0 space-y-2" disabled={busy}>
            <legend className="text-sm font-medium text-fg">{t("Occasions")}</legend>
            <div className="grid gap-2 sm:grid-cols-2">
              {listed.map((c) => (
                <label key={c.key} className="flex items-center gap-2 text-sm text-fg">
                  <input
                    type="checkbox"
                    checked={c.locked === true || !off.has(c.key)}
                    disabled={c.locked === true}
                    title={c.locked ? t("Always on") : undefined}
                    onChange={(e) => toggle(c.key, e.currentTarget.checked)}
                  />
                  {c.accent ? (
                    <span
                      aria-hidden="true"
                      className="inline-block h-2.5 w-2.5 rounded-full"
                      style={{ background: c.accent }}
                    />
                  ) : null}
                  <span>{c.name}</span>
                  {c.active ? <Badge variant="success">{t("Now")}</Badge> : null}
                  {c.locked ? <Badge variant="secondary">{t("Always on")}</Badge> : null}
                </label>
              ))}
            </div>
          </fieldset>
        </div>
      ) : null}
      {error ? <p role="alert">{t("The request could not be completed. Try again.")}</p> : null}
    </SettingsSection>
  );
}
