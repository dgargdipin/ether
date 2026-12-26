import { createContext, useContext, useEffect, useRef, useState, type ReactNode } from "react";
import { Popover } from "@braedonsaunders/appkit-ui";
import { Check, ChevronDown, Tv } from "lucide-react";
import { apiFetch, CONFIG_SAVED, WEB_PLAYER_CHANGED } from "../lib/api";
import { Link, useLocation } from "react-router-dom";
import { t } from "../i18n";
import {
  openWebPlayer,
  preferredWebPlayer,
  webPlayerPreferenceKey,
  type WebPlayer,
  type WebPlayerID,
  type WebPlayers,
} from "../lib/webPlayer";

const playerName = (id: WebPlayerID) => (id === "vela" ? t("Vela") : t("Jellyfin web"));

const AvailabilityContext = createContext<{ players: WebPlayer[] | undefined } | null>(null);

export function useAvailableWebPlayers() {
  return useContext(AvailabilityContext)?.players;
}

function usePlayerAvailability(enabled: boolean, page = "") {
  const [players, setPlayers] = useState<WebPlayer[]>();
  const request = useRef<{ page: string; result: Promise<WebPlayers> } | null>(null);

  useEffect(() => {
    if (!enabled) {
      request.current = null;
      return;
    }
    let active = true;
    const load = (refresh = false) => {
      if (refresh || request.current?.page !== page) {
        request.current = { page, result: apiFetch<WebPlayers>("/web-player") };
      }
      const current = request.current;
      void current.result.then(
        (result) => {
          if (active && request.current === current)
            setPlayers(result.available ? result.players : []);
        },
        () => {
          if (active && request.current === current) setPlayers(undefined);
        },
      );
    };
    const refresh = () => load(true);
    load();
    window.addEventListener(CONFIG_SAVED, refresh);
    window.addEventListener(WEB_PLAYER_CHANGED, refresh);
    return () => {
      active = false;
      window.removeEventListener(CONFIG_SAVED, refresh);
      window.removeEventListener(WEB_PLAYER_CHANGED, refresh);
    };
  }, [enabled, page]);

  return enabled ? players : undefined;
}

export function WebPlayerAvailability({
  children,
  enabled,
}: {
  children: ReactNode;
  enabled: boolean;
}) {
  const { pathname } = useLocation();
  const players = usePlayerAvailability(enabled, pathname);
  return (
    <AvailabilityContext.Provider value={{ players }}>{children}</AvailabilityContext.Provider>
  );
}

export function WatchButton({
  app,
  popoverSide = "bottom",
  variant = "ghost",
  showSetupLink = false,
}: {
  app?: "vela";
  showSetupLink?: boolean;
  popoverSide?: "top" | "bottom";
  variant?: "ghost" | "outline";
} = {}) {
  const availability = useContext(AvailabilityContext);
  const standalonePlayers = usePlayerAvailability(!availability);
  const players = availability ? availability.players : standalonePlayers;
  const [preferred, setPreferred] = useState(preferredWebPlayer);
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState(false);
  const offered = players?.filter((player) => !app || player.id === app) ?? [];
  const hasMenu = offered.length > 1 || showSetupLink;
  const selected = offered.find((player) => player.id === preferred) ?? offered[0];
  if (!selected) {
    return !app && players ? (
      <span className="px-3 text-sm text-fg-muted">{t("No web player available")}</span>
    ) : null;
  }

  async function launch(id: WebPlayerID) {
    setOpen(false);
    setPreferred(id);
    if (!app) {
      try {
        localStorage.setItem(webPlayerPreferenceKey, id);
      } catch {
        /* Storage can be disabled. */
      }
    }
    setBusy(true);
    setError(false);
    const opened = await openWebPlayer(id);
    setError(!opened);
    setBusy(false);
  }

  const buttonClass =
    variant === "outline"
      ? "inline-flex h-9 items-center justify-center gap-2 border border-border bg-surface text-sm font-medium text-fg transition-colors hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 disabled:opacity-50"
      : "inline-flex h-9 items-center justify-center gap-2 text-sm font-medium hover:bg-bg-muted focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 disabled:opacity-50";
  return (
    <div className="inline-flex items-center">
      <button
        type="button"
        disabled={busy}
        className={`${buttonClass} px-3 ${hasMenu ? "rounded-l-md" : "rounded-md"}`}
        title={error ? t("Could not open the web player. Try again.") : playerName(selected.id)}
        aria-label={t("Open the web player")}
        onClick={() => void launch(selected.id)}
      >
        <Tv size={16} aria-hidden />
        {t("Watch")}
      </button>
      {hasMenu && (
        <Popover
          open={open}
          onOpenChange={setOpen}
          align="end"
          side={popoverSide}
          trigger={
            <button
              type="button"
              disabled={busy}
              className={`${buttonClass} rounded-r-md ${variant === "outline" ? "-ml-px" : "border-l border-border"} px-1.5`}
              aria-label={t("Choose web player")}
              aria-haspopup="menu"
              aria-expanded={open}
              onClick={() => setOpen(!open)}
            >
              <ChevronDown size={14} aria-hidden />
            </button>
          }
        >
          <div role="menu" aria-label={t("Choose web player")} className="min-w-40 p-1">
            {offered.map((player) => (
              <button
                key={player.id}
                type="button"
                role="menuitemradio"
                aria-checked={selected.id === player.id}
                disabled={busy}
                className="flex w-full items-center gap-2 rounded-md px-3 py-2 text-left text-sm text-fg hover:bg-bg-muted focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
                onClick={() => void launch(player.id)}
              >
                <Check
                  size={14}
                  aria-hidden
                  className={selected.id === player.id ? "" : "invisible"}
                />
                {playerName(player.id)}
              </button>
            ))}
            {showSetupLink ? (
              <Link
                role="menuitem"
                to="/recommendations"
                onClick={() => setOpen(false)}
                className="block rounded-md border-t border-border px-3 py-2 text-sm text-primary hover:bg-surface-hover"
              >
                {t("Change what viewers see first → Home Screens")}
              </Link>
            ) : null}
          </div>
        </Popover>
      )}
    </div>
  );
}
