import { Select } from "@braedonsaunders/appkit-ui";
import { useId } from "react";
import { Field } from "../../components/fields";
import { t } from "../../i18n";
import { releaseIndexerLabel } from "../../lib/releases";
import type { ReleaseOrigin } from "../../lib/types";

export function OriginFilter({
  sources,
  value,
  onChange,
}: {
  sources: ReadonlyArray<{ indexer: string; origin?: ReleaseOrigin }>;
  value: string;
  onChange: (id: string) => void;
}) {
  const id = useId();
  const choices = new Map<string, string>();
  for (const { indexer, origin } of sources) {
    if (origin) choices.set(origin.id, releaseIndexerLabel(indexer, origin));
  }
  if (!choices.size && !value) return null;
  return (
    <Field label={t("Original indexer")} htmlFor={id}>
      <Select id={id} value={value} onChange={(event) => onChange(event.target.value)}>
        <option value="">{t("Any indexer")}</option>
        {[...choices]
          .sort(([, a], [, b]) => a.localeCompare(b))
          .map(([key, label]) => (
            <option key={key} value={key}>
              {label}
            </option>
          ))}
      </Select>
    </Field>
  );
}
