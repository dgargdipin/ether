import { Button, Spinner } from "@braedonsaunders/appkit-ui";
import { MutationError } from "../../components/feedback";
import { localized, t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { SourceOrder, type SourceChoice } from "./SourceOrder";

const ratingLabels = localized((): Record<string, string> => ({
  tomatoes: t("Rotten Tomatoes critics"),
  popcorn: t("Rotten Tomatoes audience"),
}));

export type RatingSourceRegistry = { sources: SourceChoice[]; defaultOrder: string[] };

export function RatingBadgeSources({
  order,
  onChange,
  disabled,
  hideHeading = false,
}: {
  order: string[] | null;
  onChange: (order: string[] | null) => void;
  disabled?: boolean;
  hideHeading?: boolean;
}) {
  const registry = useAsync(
    () => apiFetch<RatingSourceRegistry>("/discovery/overlays/rating-sources"),
    [],
  );
  return (
    <div className="space-y-2">
      {!hideHeading ? <h4 className="text-sm font-medium">{t("Rating sources")}</h4> : null}
      {registry.loading && !registry.data ? <Spinner /> : null}
      {registry.error ? (
        <>
          <MutationError error={registry.error} />
          <Button onClick={() => void registry.reload()}>{t("Retry")}</Button>
        </>
      ) : null}
      {registry.data?.sources.length ? (
        <>
          <SourceOrder
            label={t("Rating sources")}
            sources={registry.data.sources.map((source) => ({
              ...source,
              label: ratingLabels[source.id] ?? source.label,
            }))}
            order={order ?? registry.data.defaultOrder}
            onChange={onChange}
            disabled={disabled}
          />
          {order !== null ? (
            <Button
              type="button"
              size="sm"
              variant="ghost"
              disabled={disabled}
              onClick={() => onChange(null)}
            >
              {t("Use Ratings page choices")}
            </Button>
          ) : null}
        </>
      ) : registry.data ? (
        <p className="text-sm text-fg-muted">{t("No rating sources are available.")}</p>
      ) : null}
    </div>
  );
}
