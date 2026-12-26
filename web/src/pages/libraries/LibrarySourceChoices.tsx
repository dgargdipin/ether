import { Film, Folder, Link2, Tv } from "lucide-react";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { t } from "../../i18n";
import { sourceName, SourceIcon } from "./CatalogueSources";
import { BreakablePath } from "./FolderSourceBrowser";
import { LibrarySourcePicker, LibrarySourceRow, pickerDescription } from "./LibrarySourceRow";
import type { CatalogueSource } from "./api";

const LEGACY_LOCAL_FOLDER_PLUGINS = new Set([
  "community.local.folders",
  "tv.ether.examples.local-folders",
  "community.studio.localfiles",
]);

export function LibrarySourceChoices({
  heading,
  search,
  onSearch,
  sources: available,
  loading,
  error,
  onRetry,
  onClose,
  onPick,
  picked = [],
  busy,
  isDisabled = () => false,
  folderPaths = [],
  onFolders,
  onRemoveFolder,
  onAnime,
  showIntegrations = false,
}: {
  heading?: string;
  search: string;
  onSearch: (search: string) => void;
  sources?: CatalogueSource[];
  loading: boolean;
  error: unknown;
  onRetry: () => void;
  onClose: () => void;
  onPick: (source: CatalogueSource) => void;
  picked?: CatalogueSource[];
  busy?: boolean;
  isDisabled?: (source: CatalogueSource) => boolean;
  folderPaths?: string[];
  onFolders?: () => void;
  onRemoveFolder?: (path: string) => void;
  onAnime?: () => void;
  showIntegrations?: boolean;
}) {
  const sources = (available ?? []).filter(
    (source) => !(source.pluginId && LEGACY_LOCAL_FOLDER_PLUGINS.has(source.pluginId)),
  );
  const query = search.trim().toLocaleLowerCase();
  const localFoldersTitle = t("Folder on this server");
  const showLocalFolders = localFoldersTitle.toLocaleLowerCase().includes(query);
  return (
    <LibrarySourcePicker heading={heading} search={search} onSearch={onSearch}>
      {loading && !available ? <LoadingRows rows={2} /> : null}
      {error ? <ErrorPanel error={error} onRetry={onRetry} /> : null}
      {[
        { label: t("Included with Ether"), groups: ["builtin", "collection"] },
        { label: t("Lists and discovery"), groups: ["list"] },
        { label: t("Integrations"), groups: ["arr"] },
        { label: t("IPTV"), groups: ["iptv"] },
        { label: t("Plugins"), groups: ["plugin", "stremio"] },
      ].map(({ label, groups }) => {
        if (!available) return null;
        const rows = sources.filter(
          (source) =>
            groups.includes(source.group) &&
            !source.parameters &&
            `${sourceName(source)} ${source.owner} ${pickerDescription(source)}`
              .toLocaleLowerCase()
              .includes(query),
        );
        const includeLocalRow = groups.includes("builtin") && onFolders && showLocalFolders;
        const includeAnime =
          groups.includes("builtin") &&
          onAnime &&
          sources.some((source) => source.id === "tmdb-tv" && source.enabled !== false) &&
          t("Anime").toLocaleLowerCase().includes(query);
        const connectHint = t("Connect in Integrations");
        const missing =
          showIntegrations && groups.includes("arr")
            ? [
                { title: "Radarr", mediaType: "movie", icon: <Film size={18} /> },
                { title: "Sonarr", mediaType: "show", icon: <Tv size={18} /> },
              ].filter(
                ({ title, mediaType }) =>
                  `${title} ${connectHint}`.toLocaleLowerCase().includes(query) &&
                  !sources.some(
                    (source) => source.group === "arr" && source.mediaTypes.includes(mediaType),
                  ),
              )
            : [];
        if (!rows.length && !missing.length && !includeLocalRow && !includeAnime) return null;
        return (
          <section key={label} aria-label={label} className="space-y-2">
            <h3 className="text-sm font-medium text-fg-muted">{label}</h3>
            {includeAnime ? (
              <LibrarySourceRow
                icon={<Tv size={18} />}
                title={t("Anime")}
                description={t("Start with rules for anime movies or TV shows")}
                disabled={busy}
                onClick={onAnime}
              />
            ) : null}
            {includeLocalRow ? (
              <LibrarySourceRow
                icon={<Folder size={18} />}
                title={localFoldersTitle}
                description=""
                disabled={busy}
                onClick={onFolders}
              />
            ) : null}
            {groups.includes("builtin")
              ? folderPaths.map((path) => (
                  <LibrarySourceRow
                    key={path}
                    icon={<Folder size={18} />}
                    title={<BreakablePath path={path} />}
                    description=""
                    current
                    onClick={() => onRemoveFolder?.(path)}
                  />
                ))
              : null}
            {rows.map((source) => {
              const row = {
                icon: <SourceIcon source={source} />,
                title: sourceName(source),
                description: pickerDescription(source),
              };
              return source.group === "builtin" && source.enabled === false ? (
                <LibrarySourceRow
                  key={source.id}
                  {...row}
                  to={source.id === "tvdb" ? "/services/overview" : "/services/tmdb"}
                  onClick={onClose}
                />
              ) : (
                <LibrarySourceRow
                  key={source.id}
                  {...row}
                  disabled={busy || isDisabled(source)}
                  current={picked.some((item) => item.id === source.id)}
                  onClick={() => onPick(source)}
                />
              );
            })}
            {missing.map(({ title, icon }) => (
              <LibrarySourceRow
                key={title}
                icon={icon}
                title={title}
                description={connectHint}
                to="/services/overview"
                onClick={onClose}
              />
            ))}
          </section>
        );
      })}
      {showIntegrations ? (
        <LibrarySourceRow
          icon={<Link2 size={18} />}
          title={t("Stremio add-on")}
          description={t("Open in Plugins")}
          to="/plugins?add=link"
          onClick={onClose}
        />
      ) : null}
    </LibrarySourcePicker>
  );
}
