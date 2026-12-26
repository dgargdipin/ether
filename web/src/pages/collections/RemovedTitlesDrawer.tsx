import { Button } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { Drawer } from "../../components/Drawer";
import { t } from "../../i18n";
import { useTitle } from "../../lib/titles";

const PAGE_SIZE = 20;

export function RemovedTitlesDrawer({
  keys,
  disabled,
  onRestore,
  onClose,
}: {
  keys: string[];
  disabled?: boolean;
  onRestore: (key: string) => void;
  onClose: () => void;
}) {
  const [requestedPage, setPage] = useState(0);
  const page = Math.min(requestedPage, Math.max(0, Math.ceil(keys.length / PAGE_SIZE) - 1));
  return (
    <Drawer open title={t("Removed titles")} onClose={onClose}>
      {keys.length > 0 ? (
        <ul className="divide-y divide-border">
          {keys.slice(page * PAGE_SIZE, (page + 1) * PAGE_SIZE).map((key) => (
            <RemovedTitle
              key={key}
              titleKey={key}
              disabled={disabled}
              onRestore={() => onRestore(key)}
            />
          ))}
        </ul>
      ) : (
        <p>{t("No removed titles")}</p>
      )}
      {keys.length > PAGE_SIZE ? (
        <div className="mt-3 flex flex-wrap justify-between gap-2">
          <Button
            variant="outline"
            size="sm"
            disabled={page === 0}
            onClick={() => setPage(page - 1)}
          >
            {t("Previous page")}
          </Button>
          <Button
            variant="outline"
            size="sm"
            disabled={(page + 1) * PAGE_SIZE >= keys.length}
            onClick={() => setPage(page + 1)}
          >
            {t("Next page")}
          </Button>
        </div>
      ) : null}
    </Drawer>
  );
}

function RemovedTitle({
  titleKey,
  onRestore,
  disabled,
}: {
  titleKey: string;
  onRestore: () => void;
  disabled?: boolean;
}) {
  const title = useTitle(titleKey);
  return (
    <li className="flex items-center justify-between gap-2 py-2">
      <span className="min-w-0 flex-1 break-words">{title?.title ?? titleKey}</span>
      <Button size="sm" variant="outline" disabled={disabled} onClick={onRestore}>
        {t("Restore")}
      </Button>
    </li>
  );
}
