import { useSearchParams } from "react-router-dom";
import { WhoGetsWhat } from "./WhoGetsWhat";
import { localized, t } from "../../i18n";
import { ConfigSection } from "../../components/ConfigSection";
import { DomainPage, useRouteTab } from "../../components/layout";
import { PageSections } from "../../components/PageHeader";
import { RELEASE_SEARCH } from "../settings/schema";
import { StartSpeed } from "../playback/StartSpeed";
import { BlocklistSettings, BlocklistTab } from "./Blocklist";
import { HistoryTab } from "./History";
import { PinnedSettings, PinnedTab } from "./Pinned";
import { QualityTab } from "./Quality";
import { RulesTab } from "./Rules";
import { SourceOverrides } from "./SourceOverrides";

const TABS = localized(
  () =>
    [
      { key: "profiles", label: t("Profiles") },
      { key: "rules", label: t("Rules") },
      { key: "check", label: t("Who gets what") },
      { key: "searching", label: t("Searching") },
      { key: "blocklist", label: t("Blocklist") },
      { key: "pinned", label: t("Pinned") },
      { key: "source-overrides", label: t("Source overrides") },
      { key: "history", label: t("History") },
    ] as const,
);

/** Which release Ether picks for each play, and why. */
export default function Releases() {
  const tab = useRouteTab(TABS);
  const [params, setParams] = useSearchParams();
  const settings = params.get("section") === "settings";
  return (
    <DomainPage title={t("Releases")} base="/releases" tabs={TABS} active={tab}>
      {tab === "check" ? <WhoGetsWhat /> : null}
      {tab === "profiles" ? <QualityTab /> : null}
      {tab === "rules" ? <RulesTab /> : null}
      {tab === "searching" ? (
        <>
          <StartSpeed />
          <ConfigSection
            configKey="resolver"
            endpoint="resolver"
            groups={RELEASE_SEARCH}
            label={t("Searching")}
          />
        </>
      ) : null}
      {tab === "blocklist" || tab === "pinned" ? (
        <PageSections
          ariaLabel={tab === "blocklist" ? t("Blocklist") : t("Pinned")}
          active={settings ? "settings" : "list"}
          onSelect={(key) => {
            const next = new URLSearchParams(params);
            if (key === "settings") next.set("section", "settings");
            else next.delete("section");
            setParams(next);
          }}
          tabs={[
            { key: "settings", label: t("Settings") },
            {
              key: "list",
              label: tab === "blocklist" ? t("Blocked releases") : t("Pinned releases"),
            },
          ]}
        />
      ) : null}
      {tab === "blocklist" ? <BlocklistSettings hidden={!settings} /> : null}
      {tab === "blocklist" && !settings ? <BlocklistTab /> : null}
      {tab === "pinned" ? <PinnedSettings hidden={!settings} /> : null}
      {tab === "pinned" && !settings ? <PinnedTab /> : null}
      {tab === "source-overrides" ? <SourceOverrides /> : null}
      {tab === "history" ? <HistoryTab /> : null}
    </DomainPage>
  );
}
