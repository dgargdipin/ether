import { ChipGroup } from "../../components/fields";
import { t } from "../../i18n";
import type { CollectionSpec, PluginCollectionKind } from "../../lib/contract";
import { useAsync } from "../../lib/hooks";
import { librariesApi } from "../libraries/api";

export function useCollectionLibraries() {
  const { data } = useAsync((signal) => librariesApi.list(signal), []);
  return (data ?? []).flatMap((library) => {
    const mediaType =
      library.pluginId && library.kindKey
        ? (`plugin:${library.pluginId}:${library.kindKey}` as PluginCollectionKind)
        : library.mediaType;
    if (
      !mediaType ||
      (library.source !== "plugin" && mediaType !== "movie" && mediaType !== "show")
    ) {
      return [];
    }
    return [
      {
        value:
          library.source === "builtin" || library.source === "plugin"
            ? mediaType
            : `library:${library.id}`,
        label: library.name,
        mediaType,
        collectionId: library.collectionId,
      },
    ];
  });
}

export function scopeForType(type: string) {
  return type === "mixed" ? ["movie", "show"] : [type];
}

export function ContentScopePicker({
  spec,
  onChange,
}: {
  spec: Pick<CollectionSpec, "id" | "contentScope" | "mediaType">;
  onChange: (patch: Pick<CollectionSpec, "contentScope" | "mediaType">) => void;
}) {
  const selected = spec.contentScope ?? scopeForType(spec.mediaType);
  // A library made from a collection is that collection's output, not a pool
  // of titles: collections draw from content libraries only. One saved
  // before this rule stays listed so it can be removed.
  const libraries = useCollectionLibraries().filter(
    (library) =>
      !library.collectionId ||
      (String(library.collectionId) !== spec.id && selected.includes(library.value)),
  );
  return (
    <ChipGroup
      ariaLabel={t("Contains")}
      value={selected}
      options={[{ value: "all", label: t("All") }, ...libraries]}
      onChange={(next) => {
        // A template's "movie" or "show" scope has no chip when Movies and TV
        // Shows are catalogue libraries, so it could not be turned off.
        const shown = next.filter(
          (v) => v === "all" || libraries.some((library) => library.value === v),
        );
        const contentScope =
          shown.length === 0 || shown.at(-1) === "all" ? ["all"] : shown.filter((v) => v !== "all");
        const types = new Set(
          libraries
            .filter((library) => contentScope.includes(library.value))
            .map((library) => library.mediaType),
        );
        const [kind] = types;
        const mediaType =
          types.size === 1 && (kind === "movie" || kind === "show" || kind?.startsWith("plugin:"))
            ? (kind as CollectionSpec["mediaType"])
            : "mixed";
        onChange({ contentScope, mediaType });
      }}
    />
  );
}
