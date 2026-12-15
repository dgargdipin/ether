import { ArrReleasePolicy } from "./ArrReleasePolicy";
import { LibraryListSourceFields, libraryListSourceID } from "./LibraryListSource";
import { isSourceComplete } from "../../lib/rules";
import type { Source } from "../../lib/contract";
import { sourceName, sourceLabel, tvdbSourceError } from "./CatalogueSources";
import {
  Badge,
  Button,
  Checkbox,
  SettingsSection,
  buttonVariants,
  toast,
} from "@braedonsaunders/appkit-ui";
import { useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { SettingsRow } from "../../components/SettingsRow";
import { ErrorPanel } from "../../components/feedback";
import { t } from "../../i18n";
import { formatNumber } from "../../lib/format";
import { errorMessage } from "../../lib/api";
import { useAsync, useInterval } from "../../lib/hooks";
import { librariesApi, type Library } from "./api";
import { SourceIcon, catalogueCapNote, catalogueCountLabel, sourceOwner } from "./CatalogueSources";
export function TitlesComeFrom({
  library,
  sources,
  onChange,
  children,
}: {
  library: Library;
  sources: string[];
  onChange: (sources: string[]) => void;
  children?: ReactNode;
}) {
  const pluginCatalogue =
    library.source === "plugin" && Boolean(library.kind?.library.catalogueField);
  const registry = useAsync(
    (signal) => librariesApi.catalogueSources(signal, { librarySources: pluginCatalogue }),
    [JSON.stringify(sources), pluginCatalogue],
  );
  const [draft, setDraft] = useState<string[] | null>(null);
  const [edited, setEdited] = useState<Record<string, Source>>({});
  const busy = false;
  const [syncing, setSyncing] = useState(false);
  const ids = sources;
  const attached = registry.data?.filter((source) => ids.includes(source.id)) ?? [];
  const failedAttached = attached.filter((source) => Boolean(source.lastError));
  // A list cut off at its "Titles per list" limit is never silent.
  const cappedAttached = attached.filter(
    (source) => !source.lastError && Boolean(catalogueCapNote(source)),
  );
  const plugin = ids.length === 1 ? attached[0] : undefined;
  const arr = ids.some((id) => id.startsWith("arr:"));
  const arrSource = arr ? attached[0] : undefined;
  const refreshable = arrSource || attached.some((source) => source.parameters);
  const arrRunning = arrSource?.health === "loading";
  const listPending = attached.some((source) => source.parameters && source.health === "unknown");
  useInterval(() => void registry.reload(), arrRunning || listPending ? 3000 : arr ? 15000 : null);
  const sync = async () => {
    setSyncing(true);
    try {
      await librariesApi.sync(library.id);
      await registry.reload();
      toast.success(t("Sync started in the background."));
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setSyncing(false);
    }
  };
  const manageHref = arrSource?.integrationId
    ? `/services/overview?arr=${encodeURIComponent(arrSource.integrationId)}`
    : plugin?.pluginId && !pluginCatalogue
      ? `/plugins/installed?plugin=${encodeURIComponent(plugin.pluginId)}&tab=setup`
      : ids.length > 0 && ids.every((id) => id === "tmdb-movies" || id === "tmdb-tv")
        ? "/services/tmdb"
        : "/services/overview";
  const manageLabel =
    plugin?.pluginId && !pluginCatalogue
      ? t("Manage {app}", { app: plugin.owner })
      : t("Manage in Integrations");
  const mediaType = String(library.mediaType ?? "movie");
  const save = () => {
    if (draft) {
      onChange(draft.map((id) => (edited[id] ? libraryListSourceID(mediaType, edited[id]) : id)));
      setEdited({});
      setDraft(null);
    }
  };
  if (library.source === "collection")
    return <SettingsSection title={t("Titles come from")}>{children}</SettingsSection>;
  return (
    <>
      <SettingsSection title={t("Titles come from")}>
        <SettingsRow
          setting="library-catalogue-sources"
          title={t("Catalogue sources")}
          description={
            library.source === "builtin" ? (
              attached[0] ? (
                t("Always {source}.", { source: sourceLabel(attached[0]) })
              ) : undefined
            ) : library.source === "plugin" && !pluginCatalogue ? (
              t("Comes from the {plugin} plugin.", {
                plugin: attached[0]?.owner ?? library.pluginName ?? t("Plugin"),
              })
            ) : arr ? (
              <ArrReleasePolicy
                kind={mediaType === "show" ? "sonarr" : "radarr"}
                status={
                  arrRunning
                    ? arrSource?.listed
                      ? t("Syncing… Added {count} of {total}", {
                          count: formatNumber(arrSource.itemCount ?? 0, 0),
                          total: formatNumber(arrSource.listed, 0),
                        })
                      : t("Syncing…")
                    : arrSource?.health === "ok"
                      ? arrSource.listed
                        ? t("Sync complete. Added {count} of {total}", {
                            count: formatNumber(arrSource.itemCount ?? 0, 0),
                            total: formatNumber(arrSource.listed, 0),
                          })
                        : t("Sync complete")
                      : undefined
                }
              />
            ) : (
              t("Choose sources for this library.")
            )
          }
          control={
            <div className="flex flex-wrap items-center justify-end gap-2">
              {ids.map((id) => {
                const source = registry.data?.find((item) => item.id === id);
                return (
                  <Badge key={id} variant={source?.lastError ? "warning" : "secondary"}>
                    {source ? sourceLabel(source) : t("Unavailable")}
                  </Badge>
                );
              })}
              {refreshable ? (
                <Button
                  size="sm"
                  variant="outline"
                  disabled={syncing || arrRunning}
                  onClick={() => void sync()}
                >
                  {syncing || arrRunning ? t("Syncing…") : t("Sync now")}
                </Button>
              ) : null}
              {!arr &&
              library.source !== "builtin" &&
              (library.source !== "plugin" || pluginCatalogue) ? (
                <Button
                  size="sm"
                  variant="outline"
                  onClick={() => {
                    setEdited({});
                    setDraft([...ids]);
                  }}
                >
                  {t("Change")}
                </Button>
              ) : null}
              <Link className={buttonVariants({ variant: "outline", size: "sm" })} to={manageHref}>
                {manageLabel}
              </Link>
            </div>
          }
        />
        {failedAttached.length ? (
          <div className="space-y-1 px-5 pb-4 text-sm text-danger">
            {failedAttached.map((source) => (
              <p key={source.id}>
                {sourceLabel(source)}:{" "}
                {source.id === "tvdb"
                  ? tvdbSourceError(source.lastError)
                  : source.group === "arr"
                    ? `${t("Sync failed")} — ${source.lastError === "Could not save changes" ? t("Could not save changes") : source.lastError}`
                    : source.lastError}
              </p>
            ))}
          </div>
        ) : null}
        {cappedAttached.length ? (
          <div
            className="space-y-1 px-5 pb-4 text-sm text-fg-muted"
            data-testid="catalogue-cap-notes"
          >
            {cappedAttached.map((source) => (
              <p key={source.id}>
                {sourceLabel(source)}: {catalogueCountLabel(source)}. {catalogueCapNote(source)}{" "}
                {source.pluginId ? (
                  <Link
                    className="text-primary underline-offset-2 hover:underline"
                    to={`/plugins/installed?plugin=${encodeURIComponent(source.pluginId)}&tab=setup`}
                  >
                    {t("Open {plugin}", { plugin: source.owner })}
                  </Link>
                ) : null}
              </p>
            ))}
          </div>
        ) : null}
        {children}
      </SettingsSection>
      {draft ? (
        <Drawer
          open
          onClose={() => setDraft(null)}
          title={t("Titles come from")}
          footer={
            <div className="flex justify-end gap-2">
              <Button variant="ghost" onClick={() => setDraft(null)}>
                {t("Cancel")}
              </Button>
              <Button
                disabled={
                  busy ||
                  !draft.length ||
                  draft.some((id) => edited[id] && !isSourceComplete(edited[id]))
                }
                onClick={() => void save()}
              >
                {t("Apply")}
              </Button>
            </div>
          }
        >
          <div className="space-y-3">
            {registry.error ? (
              <ErrorPanel error={registry.error} onRetry={() => void registry.reload()} />
            ) : null}
            {registry.data
              ?.filter((source) =>
                pluginCatalogue
                  ? source.selectable &&
                    source.pluginId === library.pluginId &&
                    source.kindKey === library.kindKey &&
                    (source.enabled || ids.includes(source.id))
                  : source.group !== "plugin" &&
                    source.group !== "arr" &&
                    !source.parameters &&
                    source.mediaTypes.includes(mediaType),
              )
              .map((source) => (
                <label
                  key={source.id}
                  className="flex cursor-pointer items-center gap-3 rounded-xl border border-border p-4 hover:bg-surface-hover"
                >
                  <SourceIcon source={source} />
                  <Checkbox
                    disabled={busy}
                    checked={draft.includes(source.id)}
                    onChange={(e) =>
                      setDraft(
                        e.target.checked
                          ? [...draft, source.id]
                          : draft.filter((id) => id !== source.id),
                      )
                    }
                  />
                  <span>
                    <span className="block font-medium">{sourceName(source)}</span>
                    <span className="block text-sm text-fg-muted">{sourceOwner(source)}</span>
                    {source.lastError ? (
                      <span className="block text-sm text-danger">
                        {source.id === "tvdb"
                          ? tvdbSourceError(source.lastError)
                          : source.lastError}
                      </span>
                    ) : null}
                  </span>
                </label>
              ))}
            {attached.map((source) =>
              source.parameters && draft.includes(source.id) ? (
                <div key={source.id} className="space-y-2">
                  <LibraryListSourceFields
                    choice={source}
                    source={edited[source.id] ?? source.parameters}
                    type={mediaType === "show" ? "show" : "movie"}
                    onChange={(next) => setEdited({ ...edited, [source.id]: next })}
                  />
                  <Button
                    variant="ghost"
                    size="sm"
                    onClick={() => setDraft(draft.filter((id) => id !== source.id))}
                  >
                    {t("Remove")}
                  </Button>
                </div>
              ) : null,
            )}
            {registry.data
              ? draft
                  .filter((id) => !registry.data?.some((source) => source.id === id))
                  .map((id) => (
                    <label
                      key={id}
                      className="flex items-center gap-3 rounded-xl border border-border p-4"
                    >
                      <Checkbox
                        checked
                        disabled={busy}
                        onChange={() => setDraft(draft.filter((value) => value !== id))}
                      />
                      {t("Unavailable")}
                    </label>
                  ))
              : null}
          </div>
        </Drawer>
      ) : null}
    </>
  );
}
