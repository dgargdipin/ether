import { t } from "../i18n";
import { api, apiFetch } from "./api";

export interface MetadataSource {
  id: string;
  name: string;
  configured: boolean;
  hasDefault?: boolean;
  /** This build carries a key the owner can turn on (TheTVDB). */
  bundled?: boolean;
  enabled: boolean;
  keySource: "environment" | "owner" | "built-in" | "none";
  movies: boolean;
  shows: boolean;
  mediaTypes?: string[];
}

export interface MetadataEndpointOverride {
  variable: string;
  url: string;
}

export type MetadataEndpoints = Partial<
  Record<"tmdb" | "tvdb" | "fanart" | "mdblist" | "cinemeta", MetadataEndpointOverride>
>;

export interface MetadataSourcesResponse {
  sources: MetadataSource[];
  endpoints?: MetadataEndpoints;
}

export interface EpisodeOrder {
  source: string;
  kind: string;
  label?: string;
}

export interface EpisodeOrderProvenance {
  effective: EpisodeOrder;
  override?: EpisodeOrder | null;
  libraryDefault: EpisodeOrder;
  libraryName?: string;
}

export interface EpisodeOrderDetails extends EpisodeOrderProvenance {
  options: EpisodeOrder[];
  gap?: { order: EpisodeOrder; count: number };
}

export const builtinMetadataSources = {
  tmdb: {
    name: "TMDB",
    key: "tmdbKey",
    environment: "ETHER_TMDB_API_KEY",
    label: () => t("TMDB API key"),
    description: () => t("Movie and TV details, artwork and people."),
    keyURL: "https://www.themoviedb.org/settings/api",
    test: api.testTMDB,
  },
  tvdb: {
    name: "TheTVDB",
    key: "tvdbKey",
    environment: "ETHER_TVDB_API_KEY",
    label: () => t("TheTVDB API key"),
    description: () => t("Movie and TV details, artwork and people."),
    keyURL: "https://www.thetvdb.com/api-information/signup",
    test: api.testTVDB,
  },
  fanart: {
    name: "Fanart.tv",
    key: "fanartKey",
    environment: "ETHER_FANART_API_KEY",
    label: () => t("API key"),
    description: () => t("Movie and TV posters and backdrops."),
    keyURL: "https://fanart.tv/get-an-api-key/",
    test: api.testFanart,
  },
} as const;

export type BuiltinMetadataSource = keyof typeof builtinMetadataSources;

export const metadataSourcesOverview = (signal?: AbortSignal) =>
  apiFetch<MetadataSourcesResponse>("/metadata/sources", { signal });

export const metadataSources = (signal?: AbortSignal) =>
  metadataSourcesOverview(signal).then((r) => r.sources);

export function supportsMetadata(source: MetadataSource, mediaType?: string) {
  if (mediaType && source.mediaTypes) {
    return source.mediaTypes.includes(mediaType);
  }
  if (mediaType === "movie") return source.movies;
  if (mediaType === "show") return source.shows;
  return source.movies && source.shows;
}
