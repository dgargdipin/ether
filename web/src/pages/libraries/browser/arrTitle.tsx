import { Button, toast } from "@braedonsaunders/appkit-ui";
import { t } from "../../../i18n";
import { apiFetch, errorMessage } from "../../../lib/api";
import { useAsync } from "../../../lib/hooks";
import { useState } from "react";

const endpoint = "/arr-integrations/title";

interface ArrFact {
  connection: string;
  name: string;
  kind: "radarr" | "sonarr";
  canAdd: boolean;
  member: boolean;
  writable: boolean;
  monitored: boolean;
  downloaded: boolean;
  profile?: string;
  tags?: string[];
  seasons?: { seasonNumber: number; monitored: boolean }[];
  episodes?: { seasonNumber: number; episodeNumber: number; monitored: boolean }[];
}

export function useArrTitle(titleKey?: string) {
  const state = useAsync(
    (signal) =>
      titleKey
        ? apiFetch<ArrFact[]>(endpoint + "/state", {
            body: JSON.stringify({ titleKey }),
            method: "POST",
            signal,
          }).then((facts) => ({ titleKey, facts }))
        : Promise.resolve(undefined),
    [titleKey],
  );
  const [busy, setBusy] = useState(false);
  return {
    facts: state.data?.titleKey === titleKey ? (state.data?.facts ?? []) : [],
    busy,
    async apply(
      connection: string,
      options?: { season: number; episode?: number; monitored: boolean },
    ) {
      setBusy(true);
      try {
        await apiFetch(endpoint, {
          method: "POST",
          body: JSON.stringify({ titleKey, connection, ...options }),
        });
        await state.reload();
        toast.success(t("Changes saved"));
        return true;
      } catch (error) {
        toast.error(t("Couldn't save the change"), { description: errorMessage(error) });
        return false;
      } finally {
        setBusy(false);
      }
    },
  };
}

export type ArrTitle = ReturnType<typeof useArrTitle>;

export function ArrTitleFacts({ arr }: { arr: ArrTitle }) {
  return arr.facts
    .filter((fact) => fact.member)
    .map((fact) => (
      <section
        key={fact.connection}
        className="rounded-lg border border-border bg-elevated/50 p-3.5 space-y-2.5"
      >
        <h3>
          {fact.kind === "radarr" ? "Radarr" : "Sonarr"} · {fact.name}
        </h3>
        <p className="text-sm text-fg-muted">
          {[
            fact.monitored ? t("Monitored") : t("Unmonitored"),
            fact.downloaded ? t("Downloaded") : t("Missing"),
            fact.profile,
            ...(fact.tags ?? []),
          ]
            .filter(Boolean)
            .join(" · ")}
        </p>
      </section>
    ));
}

export function ArrMonitorButtons({
  arr,
  season,
  episode,
}: {
  arr?: ArrTitle;
  season: number;
  episode?: number;
}) {
  return arr?.facts
    .filter((fact) => fact.kind === "sonarr" && fact.member && fact.writable)
    .map((fact) => {
      const current =
        episode == null
          ? fact.seasons?.find((row) => row.seasonNumber === season)
          : fact.episodes?.find(
              (row) => row.seasonNumber === season && row.episodeNumber === episode,
            );
      if (!current) return null;
      return (
        <Button
          key={fact.connection}
          size="sm"
          variant="outline"
          disabled={arr.busy}
          onClick={() =>
            void arr.apply(fact.connection, { season, episode, monitored: !current.monitored })
          }
        >
          {current.monitored
            ? t("Stop monitoring in {name}", { name: fact.name })
            : t("Monitor in {name}", { name: fact.name })}
        </Button>
      );
    });
}
