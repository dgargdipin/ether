import type { ContextMenuEntry } from "@braedonsaunders/appkit-ui";
import type { ReactNode } from "react";
import { t } from "../i18n";
import { useMediaQuery } from "../lib/hooks";
import { ActionMenu } from "./ActionMenu";

const COMPACT_QUERY = {
  sm: "(max-width: 639px)",
  md: "(max-width: 767px)",
  lg: "(max-width: 1023px)",
} as const;

/**
 * Keep page and toolbar action bars single-row on phones by collapsing
 * secondary actions into a ⋯ menu while rendering all controls inline on desktop.
 * Renders only one variant at a time so screen readers never see duplicate actions.
 */
export function ResponsiveActions({
  primary,
  secondary,
  menuItems,
  menuLabel = t("More actions"),
  breakpoint = "md",
}: {
  /** Primary action(s) kept directly visible on phones and desktop. */
  primary?: ReactNode;
  /** Secondary buttons rendered inline on desktop (unchanged). */
  secondary?: ReactNode;
  /** Secondary actions collapsed into a ⋯ menu on phones. */
  menuItems: ContextMenuEntry[];
  menuLabel?: string;
  breakpoint?: "sm" | "md" | "lg";
}) {
  const isCompact = useMediaQuery(COMPACT_QUERY[breakpoint]);
  return (
    <>
      {isCompact ? (
        menuItems.length > 0 ? (
          <ActionMenu
            variant="outline"
            size="icon"
            label={menuLabel}
            items={menuItems}
            className="size-10"
          />
        ) : null
      ) : (
        secondary
      )}
      {primary}
    </>
  );
}
