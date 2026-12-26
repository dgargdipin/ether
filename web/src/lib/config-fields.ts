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
  return translateConfigMessage(problem.message);
}

export function translateConfigMessage(message: string): string {
  const unreachable = /^Can't reach the NAS at (.+)\.$/.exec(message);
  if (unreachable) return t("Can't reach the NAS at {host}.", { host: unreachable[1] });
  switch (message) {
    case "list a public server name with a port, or let the owner enter addresses":
      return t("List a public server name with a port, or let the owner enter addresses.");
    case "must name a text setting with no starting value for the certificate":
      return t("Choose a text setting for the certificate and leave its starting value empty.");
    case "The NAS rejected that username or password.":
      return t("The NAS rejected that username or password.");
    case "That share doesn't exist.":
      return t("That share doesn't exist.");
    case "Enter a NAS address like smb://nas/share/folder.":
      return t("Enter a NAS address like smb://nas/share/folder.");
    case "Ether can't open this folder on the NAS.":
      return t("Ether can't open this folder on the NAS.");
    case "Ether couldn't sign in to the NAS. Check its file sharing settings.":
      return t("Ether couldn't sign in to the NAS. Check its file sharing settings.");
    case "The NAS cache is still connecting.":
      return t("The NAS cache is still connecting.");
    case "shared cache mount is unavailable or belongs to a different pool":
      return t("Ether couldn't find the original shared cache folder.");

    case "is required for this service":
      return t("This service requires an address.");
    case "Ether runs as a Windows service and can't see mapped drives. Use the network path, such as \\\\nas\\share\\folder.":
      return t(
        "Ether runs as a Windows service and can't see mapped drives. Use the network path, such as \\\\nas\\share\\folder.",
      );
    case "The Ether service account can't sign in to this share. It needs an account the NAS accepts.":
      return t(
        "The Ether service account can't sign in to this share. It needs an account the NAS accepts.",
      );
    case "This folder doesn't exist on this server or in its container. Mount the share there first.":
      return t(
        "This folder doesn't exist on this server or in its container. Mount the share there first.",
      );
    case "Choose a folder for the cache.":
      return t("Choose a folder for the cache.");
    case "Ether can't open this folder. Check the path and make sure the folder is available.":
      return t(
        "Ether can't open this folder. Check the path and make sure the folder is available.",
      );
    case "Ether can't write to this folder. Check its write permissions.":
      return t("Ether can't write to this folder. Check its write permissions.");
    case "Choose an empty folder for the shared cache.":
      return t("Choose an empty folder for the shared cache.");
    case "shared cache database is unavailable":
      return t("shared cache database is unavailable");
    case "cannot verify the shared cache database":
      return t("cannot verify the shared cache database");
    case "this directory does not expose this server's cache pool marker; mount the original NAS share":
      return t(
        "this directory does not expose this server's cache pool marker; mount the original NAS share",
      );
    case "Save the Shared NAS settings before starting Ether with this folder.":
      return t("Save the Shared NAS settings before starting Ether with this folder.");
    case "Ether opened the configured cache folder":
      return t("Ether opened the configured cache folder");
    default:
      return message;
  }
}
