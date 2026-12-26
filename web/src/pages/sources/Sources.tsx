import { localized, t } from "../../i18n";
import { Button } from "@braedonsaunders/appkit-ui";
import { Import, Plus } from "lucide-react";
import { useEffect, useState } from "react";
import { useNavigate, useParams, useSearchParams } from "react-router-dom";
import { DomainPage } from "../../components/layout";
import { PageSections } from "../../components/PageHeader";
import { ResponsiveActions } from "../../components/ResponsiveActions";
import { ProwlarrImportDrawer } from "../../components/ProwlarrImport";
import { IPTVProviders } from "./IPTV";
import { DebridSources } from "./Debrid";
import { AddonStreamsSection, IndexerList } from "./Indexers";
import { NewReleaseBudgetSection } from "../libraries/browser/NewReleasesSettings";
import { ReleaseHealthSection } from "./ReleaseHealthSettings";
import { TitlePageSettings } from "./TitlePageSettings";
import { UsenetProviders } from "./Usenet";
import { ProviderImportDrawer } from "./ProviderImport";
import { SourceStatistics, StatisticsPeriod } from "./statistics/Statistics";
import { AddSourceGallery, type GalleryChoice } from "./cards";
import type { DebridKind } from "../../lib/types";
import { debridHealth, iptvHealth, type HealthItem } from "../../lib/health";
import { useApp } from "../../app-context";
import { tv, type Source as TVSource } from "../livetv/model";

const TABS = localized(
  () =>
    [
      { key: "debrid", label: t("Debrid") },
      { key: "usenet", label: t("Usenet") },
      { key: "iptv", label: t("IPTV") },
      { key: "indexers", label: t("Indexers") },
      { key: "statistics", label: t("Statistics") },
      { key: "usage", label: t("Usage") },
    ] as const,
);

type AddDebrid = { nonce: number; kind: DebridKind };
type AddIndexer = { nonce: number; type: "site" | "newznab" | "stremio" };

/**
 * Where playback comes from: one tab per source type, plus Statistics and Usage.
 * An unknown address opens Debrid.
 * Adding one starts from a gallery, then a drawer.
 */
export default function Sources() {
  const { tab: raw } = useParams();
  const navigate = useNavigate();
  const top = TABS.find((item) => item.key === raw)?.key ?? "debrid";
  const stats = top === "statistics" || top === "usage";
  const [params, setParams] = useSearchParams();
  const releaseHealth = params.get("section") === "release-health";
  const period = stats ? params.get("days") : null;
  const [importing, setImporting] = useState(false);
  const [providerImport, setProviderImport] = useState(false);
  const [providerVersion, setProviderVersion] = useState(0);
  const { refreshDashboard } = useApp();
  const [gallery, setGallery] = useState(false);
  const [version, setVersion] = useState(0);
  const [debridAdd, setDebridAdd] = useState<AddDebrid | null>(null);
  const [usenetAdd, setUsenetAdd] = useState<number | null>(null);
  const [indexerAdd, setIndexerAdd] = useState<AddIndexer | null>(null);

  function pick(choice: GalleryChoice) {
    const nonce = Date.now();
    setGallery(false);
    if (choice.type === "iptv") {
      navigate(`/sources/iptv?new=${choice.kind}`);
    } else if (choice.type === "debrid") {
      navigate("/sources/debrid");
      setDebridAdd({ nonce, kind: choice.kind });
    } else if (choice.type === "usenet") {
      navigate("/sources/usenet");
      setUsenetAdd(nonce);
    } else if (choice.type === "prowlarr") {
      navigate("/sources/indexers");
      setImporting(true);
    } else {
      navigate("/sources/indexers");
      setIndexerAdd({ nonce, type: choice.type });
    }
  }

  return (
    <DomainPage
      title={t("Sources")}
      base="/sources"
      tabs={TABS}
      active={top}
      status={useSourcesHealth()}
      // Statistics and Usage share one period, so switching between them keeps it.
      tabHref={(key) =>
        period && (key === "statistics" || key === "usage")
          ? `/sources/${key}?days=${period}`
          : `/sources/${key}`
      }
      actions={
        stats ? (
          <StatisticsPeriod />
        ) : (
          <ResponsiveActions
            breakpoint="md"
            primary={
              <Button size="sm" onClick={() => setGallery(true)}>
                <Plus size={14} /> {t("Add a source")}
              </Button>
            }
            secondary={
              top === "debrid" || (top === "usenet" && !releaseHealth) ? (
                <Button size="sm" variant="outline" onClick={() => setProviderImport(true)}>
                  <Import size={14} /> {t("Import")}
                </Button>
              ) : null
            }
            menuItems={
              top === "debrid" || (top === "usenet" && !releaseHealth)
                ? [
                    {
                      key: "import",
                      label: t("Import"),
                      icon: Import,
                      onSelect: () => setProviderImport(true),
                    },
                  ]
                : []
            }
          />
        )
      }
    >
      {top === "debrid" ? (
        <DebridSources addKind={debridAdd} importVersion={providerVersion} />
      ) : null}
      {top === "iptv" ? <IPTVProviders /> : null}
      {top === "usenet" ? (
        <>
          <PageSections
            ariaLabel={t("Usenet")}
            active={releaseHealth ? "release-health" : "providers"}
            tabs={[
              { key: "providers", label: t("Providers") },
              { key: "release-health", label: t("Release health") },
            ]}
            onSelect={(key) => {
              const next = new URLSearchParams(params);
              if (key === "release-health") next.set("section", key);
              else next.delete("section");
              setParams(next);
            }}
          />
          {releaseHealth ? (
            <ReleaseHealthSection part="hub" />
          ) : (
            <UsenetProviders addNonce={usenetAdd} importVersion={providerVersion} />
          )}
        </>
      ) : null}
      {top === "indexers" ? (
        <>
          <TitlePageSettings />
          <IndexerList version={version} addRequest={indexerAdd} />
          <AddonStreamsSection />
          <NewReleaseBudgetSection />
        </>
      ) : null}
      {stats ? <SourceStatistics view={top} /> : null}
      <AddSourceGallery open={gallery} onClose={() => setGallery(false)} onPick={pick} />
      <ProviderImportDrawer
        open={providerImport}
        onClose={() => setProviderImport(false)}
        onImported={() => {
          setProviderVersion((v) => v + 1);
          void refreshDashboard();
        }}
      />
      <ProwlarrImportDrawer
        open={importing}
        onClose={() => setImporting(false)}
        onImported={() => setVersion((v) => v + 1)}
      />
    </DomainPage>
  );
}

/** Debrid, Usenet, IPTV and indexer health, one item per tab. Only what the owner uses. */
function useSourcesHealth(): HealthItem[] {
  const { health, dashboard } = useApp();
  const [iptv, setIptv] = useState<TVSource[] | null>(null);
  useEffect(() => {
    let live = true;
    tv.sources()
      .then((list) => live && setIptv(list))
      .catch(() => live && setIptv(null));
    return () => {
      live = false;
    };
  }, [dashboard]);
  if (!dashboard) return [];
  // Debrid health shows here only; it does not count toward server health.
  return [
    debridHealth(dashboard.sections?.debrid),
    health.find((h) => h.id === "usenet"),
    iptvHealth(iptv),
    health.find((h) => h.id === "indexers"),
  ].filter((h): h is HealthItem => !!h && h.level !== "off");
}
