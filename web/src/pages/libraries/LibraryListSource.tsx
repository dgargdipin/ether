import { Field, Segmented } from "../../components/fields";
import { t } from "../../i18n";
import type { Source } from "../../lib/contract";
import { textOf } from "../../lib/extend";
import { SourceEditor } from "../collections/SourceEditor";
import type { CatalogueSource } from "./api";

export function libraryListSourceID(mediaType: string, source: Source) {
  return `list:${mediaType}:${JSON.stringify(source)}`;
}

export function LibraryListSourceFields({
  choice,
  source,
  onChange,
  type,
  onType,
}: {
  choice: CatalogueSource;
  source: Source;
  onChange: (source: Source) => void;
  type: "movie" | "show";
  onType?: (type: "movie" | "show") => void;
}) {
  const descriptor = choice.descriptor;
  if (!descriptor) return null;
  return (
    <>
      {onType && choice.mediaTypes.length > 1 && descriptor.meta?.editor !== "tmdbChart" ? (
        <Field label={t("Media type")}>
          <Segmented
            ariaLabel={t("Media type")}
            value={type}
            onChange={(value) => onType(value === "show" ? "show" : "movie")}
            options={[
              { value: "movie", label: t("Movies") },
              { value: "show", label: t("TV shows") },
            ]}
          />
        </Field>
      ) : null}
      <SourceEditor
        source={source}
        descriptor={descriptor}
        descriptors={[descriptor]}
        region="US"
        index={0}
        removable={false}
        onRemove={() => {}}
        onChange={(next) => {
          if (descriptor.meta?.editor === "tmdbChart") {
            onType?.("mediaType" in next && next.mediaType === "show" ? "show" : "movie");
            if (!onType && "mediaType" in next && next.mediaType !== type) return;
          }
          onChange(next);
        }}
        mediaType={onType ? undefined : type}
        label={textOf(descriptor.label)}
      />
    </>
  );
}
