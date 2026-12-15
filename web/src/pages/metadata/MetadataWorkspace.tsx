import { Button } from "@braedonsaunders/appkit-ui";
import type { ComponentProps, ReactNode } from "react";
import { useNavigate } from "react-router-dom";
import {
  PageTabBar,
  useRouteTab,
  SettingsViewBar,
  SettingsViewProvider,
} from "../../components/layout";
import { Workspace } from "../../components/workspace";
import { localized, t } from "../../i18n";
import "./metadata.css";

const sections = localized(() => [
  { key: "artwork" as const, label: t("Artwork") },
  { key: "ratings" as const, label: t("Ratings") },
  { key: "episodes" as const, label: t("Episode order") },
  { key: "manual-titles" as const, label: t("Manual titles") },
]);

export function MetadataWorkspace(props: ComponentProps<typeof MetadataWorkspaceBody>) {
  return (
    <SettingsViewProvider>
      <MetadataWorkspaceBody {...props} />
    </SettingsViewProvider>
  );
}

function MetadataWorkspaceBody({
  aside,
  main,
  actions,
  fitPreview = false,
  fullWidth = false,
}: {
  aside: ReactNode;
  main: ReactNode;
  actions?: ReactNode;
  fitPreview?: boolean;
  fullWidth?: boolean;
}) {
  const active = useRouteTab(sections);
  const navigate = useNavigate();
  return (
    <Workspace
      title={t("Metadata")}
      actions={actions}
      tabs={
        <>
          <PageTabBar
            ariaLabel={t("Metadata sections")}
            active={active}
            onSelect={(next) => navigate(`/metadata/${next}`)}
            tabs={sections}
            actions={
              !fullWidth ? (
                <Button
                  size="sm"
                  variant="ghost"
                  className="lg:hidden"
                  onClick={() =>
                    document.querySelector(".metadata-canvas")?.scrollIntoView({ block: "start" })
                  }
                >
                  {t("Preview ↓")}
                </Button>
              ) : null
            }
          />
          <SettingsViewBar inline />
        </>
      }
      asideLabel={t("Metadata controls")}
      mainLabel={t("Metadata preview")}
      mainClassName={`metadata-canvas ${fitPreview ? "metadata-canvas-fit" : ""}`}
      aside={<div className="metadata-controls">{aside}</div>}
      main={main}
      children={
        fullWidth ? (
          <div className="app-scroll min-h-0 flex-1 overflow-y-auto">{main}</div>
        ) : undefined
      }
    />
  );
}
