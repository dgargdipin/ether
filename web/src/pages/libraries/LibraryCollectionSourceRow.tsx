import { Layers } from "lucide-react";
import { tn } from "../../i18n";
import type { CollectionSource } from "./api";
import { LibrarySourceRow } from "./LibrarySourceRow";

export function collectionSupportsKind(collection: CollectionSource, type: string) {
  return collection.mediaTypes
    ? collection.mediaTypes.includes(type)
    : collection.mediaType === type || collection.mediaType === "mixed";
}

export function LibraryCollectionSourceRow({
  collection,
  ...control
}: {
  collection: CollectionSource;
  current?: boolean;
  disabled?: boolean;
  onClick: () => void;
}) {
  return (
    <LibrarySourceRow
      icon={<Layers size={18} />}
      title={collection.name}
      description={tn(collection.itemCount, "{count} title", "{count} titles")}
      {...control}
    />
  );
}
