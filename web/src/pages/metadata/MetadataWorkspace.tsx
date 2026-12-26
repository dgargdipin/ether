import type { ReactNode } from "react";
import { useNavigate, useParams } from "react-router-dom";
import { Workspace } from "../../components/workspace";
import { localized, t } from "../../i18n";
import "./metadata.css";

export type MetadataTabKey = "posters" | "ratings" | "episodes" | "titles";

const sections = localized(() => [
  { key: "posters" as const, label: t("Posters") },
  { key: "ratings" as const, label: t("Ratings") },
  { key: "episodes" as const, label: t("Episode order") },
  { key: "titles" as const, label: t("Titles") },
]);

export function resolveMetadataTab(raw: string | undefined): MetadataTabKey {
  if (raw === "ratings") return "ratings";
  if (raw === "episodes") return "episodes";
  if (raw === "titles" || raw === "manual-titles") return "titles";
  return "posters";
}

export function MetadataWorkspace({
  aside,
  main,
  actions,
  toolbar,
  bottom,
  fitPreview = false,
  fullWidth = false,
  fullBleed = false,
  list = false,
  onBeforeNavigate,
}: {
  aside?: ReactNode;
  main: ReactNode;
  actions?: ReactNode;
  /** Studio controls in the page header. */
  toolbar?: ReactNode;
  bottom?: ReactNode;
  fitPreview?: boolean;
  fullWidth?: boolean;
  fullBleed?: boolean;
  list?: boolean;
  onBeforeNavigate?: () => boolean;
}) {
  const { tab } = useParams();
  const active = resolveMetadataTab(tab);
  const navigate = useNavigate();

  const selectTab = (next: string) => {
    if (next === active) return;
    if (onBeforeNavigate && !onBeforeNavigate()) return;
    navigate(`/metadata/${next}`);
  };

  return (
    <Workspace
      title={t("Metadata")}
      actions={toolbar ?? actions}
      toolbar={!!toolbar}
      bottom={bottom}
      fixed={fullBleed}
      tabs={{ ariaLabel: t("Metadata sections"), active, onSelect: selectTab, tabs: sections }}
      asideLabel={t("Metadata controls")}
      asideClassName={fitPreview ? "metadata-studio-aside" : undefined}
      mainLabel={t("Metadata preview")}
      mainClassName={`metadata-canvas ${fitPreview ? "metadata-canvas-fit" : ""}`}
      aside={<div className="metadata-controls">{aside}</div>}
      main={main}
      contentClassName={list ? "space-y-4" : undefined}
      children={
        fullBleed ? (
          <div className="metadata-studio-shell flex min-h-0 flex-1 flex-col overflow-hidden">
            {main}
          </div>
        ) : list ? (
          main
        ) : fullWidth ? (
          <div className="workspace-scroll-pane app-scroll flex-1 lg:min-h-0 lg:overflow-y-auto">
            {main}
          </div>
        ) : undefined
      }
    />
  );
}
