import { useCallback } from "react";
import { useLocale } from "../../i18n/react";
import { apiFetch } from "../../lib/api";
import { selectFieldsNeedingOptions } from "./types";

type PluginOption = { value: string; label: string; hint?: string };

async function fetchPluginOptions(
  plugin: string,
  field: string,
  locale: string,
  query?: string,
  signal?: AbortSignal,
) {
  const params = new URLSearchParams();
  if (query !== undefined) params.set("q", query);
  params.set("locale", locale);
  const result = await apiFetch<{ options?: PluginOption[] }>(
    `/plugins/${encodeURIComponent(plugin)}/options/${encodeURIComponent(field)}?${params}`,
    { method: "POST", signal },
  );
  return result.options ?? [];
}

export async function loadPluginStaticOptions(
  plugin: string,
  schema: Record<string, unknown>,
  locale: string,
  signal?: AbortSignal,
) {
  const entries = await Promise.all(
    selectFieldsNeedingOptions(schema).map(async (field) => {
      try {
        return [field, await fetchPluginOptions(plugin, field, locale, undefined, signal)] as const;
      } catch {
        return [field, []] as const;
      }
    }),
  );
  return Object.fromEntries(entries);
}

export function usePluginOptions(plugin: string) {
  const { locale } = useLocale();
  return useCallback(
    async (field: string, query?: string, signal?: AbortSignal) => {
      if (!plugin) return [];
      const options = await fetchPluginOptions(plugin, field, locale, query, signal);
      return options.map((option) => ({
        value: String(option.value),
        label: String(option.label),
        description: option.hint,
      }));
    },
    [plugin, locale],
  );
}
