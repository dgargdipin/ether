import { SettingsRow as AppKitSettingsRow, cn } from "@braedonsaunders/appkit-ui";
import { useContext, type ComponentProps } from "react";
import { t } from "../i18n";
import { explainEntry, explainId } from "../lib/explain";
import { useIsChanged } from "../lib/changed-settings";
import { ExplainInfoButton } from "./Explain";
import { SettingAnchor, SettingIdContext, SettingScopeContext } from "./SettingFocus";

/** Small dot before a title: the setting differs from its default. */
export function ChangedDot() {
  return (
    <span
      role="img"
      aria-label={t("Changed from the default")}
      title={t("Changed from the default")}
      data-changed-dot
      className="mr-2 inline-block h-2 w-2 rounded-full bg-primary align-middle"
    />
  );
}

/**
 * Keep labels readable beside wide controls by stacking the row on phones.
 * `setting` is the stable id a ⌘K jump uses to find this row.
 */
export function SettingsRow({
  className,
  stacked,
  setting,
  inlineTitle,
  ...props
}: ComponentProps<typeof AppKitSettingsRow> & {
  setting?: string;
  inlineTitle?: boolean;
}) {
  const inherited = useContext(SettingIdContext);
  const scope = useContext(SettingScopeContext);
  // A row with its own `setting` is not a schema field: no inherited scope.
  const rowScope = setting ? undefined : scope;
  const entry = explainEntry(setting ?? inherited, rowScope);
  const changed = useIsChanged(setting ?? inherited ?? "", rowScope);
  const title =
    entry || changed ? (
      <>
        {changed ? <ChangedDot /> : null}
        {props.title}
        {entry ? <ExplainInfoButton id={explainId(setting ?? inherited, rowScope)} /> : null}
      </>
    ) : (
      props.title
    );
  const row = (
    <AppKitSettingsRow
      {...props}
      title={
        inlineTitle ? (
          <span className="inline-flex max-w-full items-center whitespace-nowrap">{title}</span>
        ) : (
          title
        )
      }
      description={props.description || entry?.summary}
      stacked={stacked}
      className={cn(
        "max-sm:px-4",
        !stacked && "max-sm:flex-col max-sm:items-stretch max-sm:gap-2.5",
        className,
      )}
    />
  );
  return setting ? <SettingAnchor id={setting}>{row}</SettingAnchor> : row;
}
