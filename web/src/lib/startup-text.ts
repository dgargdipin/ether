import { formatNumber } from "./format";
import { t } from "../i18n";
import type { ReconnectStep } from "./reconnect";
import type { StartupFailureCode, StartupStatus } from "./ops";

/** Seconds until an ISO time, never negative. */
function secondsUntil(iso: string | undefined, now = Date.now()): number {
  if (!iso) return 0;
  return Math.max(0, Math.ceil((new Date(iso).getTime() - now) / 1000));
}

/** 75 → "1:15"; durations past an hour keep counting minutes. */
export function clock(seconds: number): string {
  const s = Math.max(0, Math.floor(seconds));
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;
}

/** The step labels of the restart, restore and startup flows. */
export function stepLabel(step: ReconnectStep): string {
  switch (step) {
    case "waiting":
      return t("Waiting for viewers");
    case "stopping":
      return t("Stopping");
    case "restoring":
      return t("Restoring");
    case "starting":
      return t("Starting");
    case "done":
      return t("Done");
    case "failed":
      return t("Couldn't start");
  }
}

function databaseName(): string {
  return t("the database server");
}

/** A sentence that may begin with a placeholder. */
function sentence(s: string): string {
  return s.charAt(0).toLocaleUpperCase() + s.slice(1);
}

/** A starting server's phase as a headline and one line of detail. */
export function phaseText(s: StartupStatus, now = Date.now()): { title: string; detail: string } {
  // A database update is counted (Step of Steps), not named.
  if (s.task && s.task !== "migration") {
    const title = workTitle(s.task);
    return {
      title,
      detail: s.total
        ? t("{operation}: {done} of {total}", {
            operation: title.replace(/…$/, ""),
            done: formatNumber(s.completed ?? 0, 0),
            total: formatNumber(s.total, 0),
          })
        : title,
    };
  }
  switch (s.phase) {
    case "starting":
      return { title: t("Starting Ether"), detail: t("Reading your settings…") };
    case "restoring":
      return {
        title: t("Restoring your backup"),
        detail: s.restoring
          ? t("Putting {backup} in place. Your current data is kept so you can undo this.", {
              backup: s.restoring,
            })
          : t("Putting the backup in place. Your current data is kept so you can undo this."),
      };
    case "waiting_database": {
      const wait = secondsUntil(s.retryAt, now);
      return {
        title: t("Waiting for the database"),
        detail:
          wait > 0
            ? t("Can't reach {host} yet. Trying again in {seconds}s (attempt {attempt}).", {
                host: databaseName(),
                seconds: wait,
                attempt: s.attempt ?? 1,
              })
            : t("Can't reach {host} yet. Trying again now…", { host: databaseName() }),
      };
    }
    case "waiting_cluster":
      return {
        title: t("Waiting for the other nodes"),
        detail: t(
          "Older nodes in the cluster must update before this one updates the shared database.",
        ),
      };
    case "backing_up":
      return {
        title: t("Saving a safety copy"),
        detail: t("Copying the database before updating it. Large databases take a little longer."),
      };
    case "migrating":
      return {
        title: t("Updating the database"),
        detail:
          s.step && s.steps
            ? t("Applying update {step} of {steps}…", { step: s.step, steps: s.steps })
            : t("Applying updates…"),
      };
    case "importing":
      return {
        title: t("Importing your data"),
        detail: t("Copying the backup's data into this server's database…"),
      };
    case "checking_integrity":
      return {
        title: t("Checking the restored database"),
        detail: t("Reading every page of the database to make sure it's intact…"),
      };
    case "starting_services":
      return { title: t("Starting services"), detail: t("Almost ready…") };
    case "stopping":
      return { title: t("Stopping Ether"), detail: t("Finishing requests in progress…") };
    case "ready":
      return { title: t("Ether is ready"), detail: "" };
    case "failed":
      return { title: t("Ether couldn't start"), detail: failureText(s).body };
    default:
      return { title: t("Starting Ether"), detail: t("Almost ready…") };
  }
}

/** What went wrong in a failed start, and what to do about it. */
export function failureText(s: StartupStatus): { title: string; body: string } {
  const host = databaseName();
  const code: StartupFailureCode = s.failure?.code ?? "unknown";
  switch (code) {
    case "database_unreachable":
      return {
        title: t("Can't reach the database"),
        body: t(
          "Ether can't connect to {host}. Check that PostgreSQL is running and reachable from this machine, and that ETHER_DATABASE_URL is correct.",
          { host },
        ),
      };
    case "database_rejected":
      return {
        title: t("The database refused the connection"),
        body: sentence(
          t(
            "{host} turned Ether away. Check the user name, password and database name in ETHER_DATABASE_URL.",
            { host },
          ),
        ),
      };
    case "database_corrupt":
      return {
        title: t("The database is damaged"),
        body: t(
          "Ether's database file can't be read. Restore a backup to get your server running again.",
        ),
      };
    case "migration_failed":
      return {
        title: t("The database couldn't be updated"),
        body: t(
          "This version of Ether couldn't update its database. Restore a backup, or reinstall the version you had before.",
        ),
      };
    case "credential_key":
      return {
        title: t("The settings key doesn't match"),
        body: t(
          "The key that unlocks saved passwords doesn't match this database. Restore a complete backup, which keeps the two together.",
        ),
      };
    case "restore_failed":
      return {
        title: t("The restore couldn't finish"),
        body: t(
          "Ether couldn't put your original files back automatically. They are safe in the rollbacks folder in Ether's data folder.",
        ),
      };
    case "config":
      return {
        title: t("The settings can't be read"),
        body: t(
          "Ether's settings file is damaged or invalid. Restore a backup, or fix config.json in the data folder.",
        ),
      };
    default:
      return {
        title: t("Something went wrong while starting"),
        body: t("Ether keeps trying by itself."),
      };
  }
}

export function workTitle(task: string): string {
  switch (task) {
    case "cluster_prepare":
      return t("Preparing the PostgreSQL database…");
    case "cluster_copy":
      return t("Copying your data to PostgreSQL…");
    case "cluster_settings":
      return t("Saving the cluster settings…");
    case "sort_titles":
      return t("Normalizing catalogue titles…");
    case "snapshot":
      return t("Saving a safety copy");
    case "release_names":
      return t("Indexing release names…");
    case "settings":
      return t("Securing saved settings…");
    case "availability_releases":
    case "availability_feed_items":
    case "blobs":
      return t("Securing cached releases…");
    case "livetv":
    case "sources":
      return t("Securing IPTV sources…");
    case "indexer sites":
    case "cookies":
      return t("Securing indexer cookies…");
    case "trakt":
    case "tokens":
      return t("Securing stored credentials…");
    case "ratings":
      return t("Securing ratings credentials…");
    case "search cache":
      return t("Removing legacy search cache…");
    case "notifications":
      return t("Securing notifications…");
    case "statistics":
    case "optimizing":
      return t("Updating database statistics…");
    case "checkpoint":
      return t("Saving database changes…");
    case "clusterconfig_secrets":
    case "secrets":
      return t("Securing stored credentials…");
    default:
      return t("Applying database update {migration}…", { migration: task });
  }
}
