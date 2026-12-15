import { Field, Segmented } from "../../components/fields";
import { t } from "../../i18n";
import type { Source } from "../../lib/contract";
import { textOf } from "../../lib/extend";
import { SourceEditor } from "../collections/SourceEditor";
import { libraryKindLabel, type CatalogueSource, type LibraryKind } from "./api";

export function libraryListSourceID(mediaType: string, source: Source) {
  return `list:${mediaType}:${JSON.stringify(source)}`;
}

export function LibraryListSourceFields({
  choice,
  source,
  onChange,
  type,
  onType,
  kinds,
}: {
  choice: CatalogueSource;
  source: Source;
  onChange: (source: Source) => void;
  type: string;
  onType?: (type: string) => void;
  kinds?: LibraryKind[];
}) {
  const descriptor = choice.descriptor;
  if (!descriptor) return null;
  const kindOptions = (kinds ?? [])
    .filter((kind) => choice.mediaTypes.includes(kind.key))
    .map((kind) => ({ value: kind.key, label: libraryKindLabel(kind) }));
  return (
    <>
      {onType && kindOptions.length > 1 && descriptor.meta?.editor !== "tmdbChart" ? (
        <Field label={t("Media type")}>
          <Segmented
            ariaLabel={t("Media type")}
            value={type}
            onChange={onType}
            options={kindOptions}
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
            if ("mediaType" in next && typeof next.mediaType === "string") {
              onType?.(next.mediaType);
              if (!onType && next.mediaType !== type) return;
            }
          }
          onChange(next);
        }}
        mediaType={onType ? undefined : type === "movie" || type === "show" ? type : undefined}
        label={textOf(descriptor.label)}
      />
    </>
  );
}
