import { t } from "../i18n";
import { settingHref } from "../components/SettingFocus";
import { settingsIndex } from "./settings-index";
import type { FieldError } from "./types";

const sectionPages: Record<string, string> = {
  availability: "/services/tmdb",
  cache: "/cache",
  catalog: "/services/tmdb",
  clientIdentity: "/sources/indexers",
  clients: "/playback/devices",
  debrid: "/sources/debrid",
  downloads: "/apps/plex/downloads",
  frontends: "/apps/overview",
  indexers: "/sources/indexers",
  indexerSites: "/sources/indexers",
  liveTV: "/livetv",
  llm: "/services/overview",
  outbound: "/server",
  plex: "/apps/plex/remote",
  posters: "/metadata/artwork",
  quality: "/releases/profiles",
  remuxdb: "/services/overview",
  resolver: "/releases/searching",
  server: "/server",
  sharedCache: "/cache",
  simkl: "/services/overview",
  subtitles: "/playback/subtitles",
  trakt: "/services/overview",
  transcode: "/playback/transcoding",
  updates: "/maintenance/updates",
  usenet: "/sources/usenet",
};

function readable(key: string): string {
  const text = key.replace(/([a-z\d])([A-Z])/g, "$1 $2").replace(/[_-]/g, " ");
  return text.charAt(0).toUpperCase() + text.slice(1).replace(/\bUrl\b/i, "URL");
}

export function configFieldTarget(field: string, index = settingsIndex(), item?: string) {
  const section = field.split(/[.\[]/, 1)[0]!;
  const page = sectionPages[section];
  const provider = /^debrid\.providers\[(\d+)\]\.(\w+)$/.exec(field);
  if (provider) {
    const [, position, key] = provider;
    const label =
      key === "baseUrl" ? t("Service address") : key === "apiKey" ? t("API key") : readable(key!);
    return {
      page,
      href:
        key === "id"
          ? `${page}?provider=${position}`
          : settingHref(`${page}?provider=${position}`, `debrid-${key}`),
      label: `${item || `${t("Provider")} ${Number(position) + 1}`} · ${label}`,
    };
  }

  const key = field.slice(section.length + 1);
  const pageGroup = section === "plex" ? "/apps/plex" : section === "resolver" ? "/releases" : page;
  const aliases: Record<string, string> = {
    "server.port": "server-port",
    "indexerSites.definitionsUrl": "definitions-source",
    "indexerSites.flareSolverrUrl": "flaresolverr",
    "availability.homeReleaseOffsetDays": "home-release-offset",
  };
  const setting = pageGroup
    ? index.find(
        (hit) =>
          hit.key === (aliases[field] ?? key) &&
          (hit.href === pageGroup || hit.href.startsWith(`${pageGroup}/`)),
      )
    : undefined;
  const editor =
    section === "clientIdentity"
      ? "/sources/indexers?identity=1"
      : section === "liveTV"
        ? "/livetv?settings=1"
        : page;
  const listField = /^(.*?)\[(\d+)\](?:\.(.*))?$/.exec(key);
  const label =
    setting?.title ??
    (listField
      ? `${item || `${readable(listField[1]!).replace(/s$/, "")} ${Number(listField[2]) + 1}`} · ${readable(listField[3] ?? listField[1]!)}`
      : key
        ? readable(key.replaceAll(".", " · "))
        : readable(section));
  return {
    page: setting?.href ?? page,
    href: setting ? settingHref(setting.href, setting.key, setting.more) : editor,
    label,
  };
}

export function configFieldMessage(problem: FieldError): string {
  switch (problem.message) {
    case "is required for this service":
      return t("This service requires an address.");
    default:
      return problem.message;
  }
}
