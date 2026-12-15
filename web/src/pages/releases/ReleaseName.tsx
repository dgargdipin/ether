import { cn } from "@braedonsaunders/appkit-ui";
import { Fragment } from "react";

export function ReleaseName({ name, className }: { name: string; className?: string }) {
  return (
    <span className={cn("block font-mono text-xs text-fg [overflow-wrap:anywhere]", className)}>
      {name.split(/([._-]+)/).map((part, index) =>
        index % 2 === 0 ? (
          part
        ) : (
          <Fragment key={index}>
            {part}
            <wbr />
          </Fragment>
        ),
      )}
    </span>
  );
}
