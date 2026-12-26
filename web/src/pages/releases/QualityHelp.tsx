import { Tooltip } from "@braedonsaunders/appkit-ui";
import { CircleHelp } from "lucide-react";
import { t } from "../../i18n";
export function QualityHelp({ summary, detail }: { summary: string; detail: string }) {
  return (
    <span className="inline-flex items-center gap-2">
      {summary}
      <Tooltip content={detail}>
        <button
          type="button"
          aria-label={t("More information")}
          className="inline-flex items-center justify-center rounded text-fg-muted max-md:min-h-10 max-md:min-w-10"
        >
          <CircleHelp size={14} />
        </button>
      </Tooltip>
    </span>
  );
}
