import { Button } from "@braedonsaunders/appkit-ui";
import { CircleDot, ShieldCheck } from "lucide-react";
import { useCallback, useState } from "react";
import { Navigate, useNavigate, useSearchParams } from "react-router-dom";
import { useApp } from "../../app-context";
import { DomainPage, useRouteTab, type PageTab } from "../../components/layout";
import { t, tc } from "../../i18n";
import {
  canReadProblems,
  refreshProblemSummary,
  useProblemCounts,
  type ProblemList as Counts,
} from "../../lib/problems";
import AuditLog from "../AuditLog";
import Logs from "../Logs";
import { ProblemList } from "./ProblemList";
import { RecordProblem } from "./RecordProblem";
import { ServerChecksDrawer, ServerChecksStatus } from "./ServerChecks";

type ProblemsTab = "open" | "resolved" | "logs" | "audit-log";

/**
 * Problems: what Ether noticed going wrong, one entry per cause, open or
 * resolved, plus the live server logs.
 */
export default function Problems() {
  const { boot } = useApp();
  const admins = boot.admins;
  const owner = !admins;
  const canList = canReadProblems(admins);
  const canChange =
    !admins || admins.role.fullAccess || admins.role.permissions.includes("server.manage");
  const canReadLogs =
    !admins || admins.role.fullAccess || admins.role.permissions.includes("logs.view");
  const summary = useProblemCounts(canList);
  const [counts, setCounts] = useState<Counts["counts"] | null>(null);
  const onCounts = useCallback((next: Counts["counts"]) => setCounts(next), []);
  const open = counts?.open ?? summary?.open;
  const tabs: PageTab[] = [
    ...(canList
      ? [
          { key: "open", label: tc("problems tab", "Open"), count: open || undefined },
          { key: "resolved", label: tc("problems tab", "Resolved") },
        ]
      : []),
    ...(canReadLogs
      ? [
          { key: "logs", label: t("Logs") },
          { key: "audit-log", label: t("Audit log") },
        ]
      : []),
  ];
  const routeTabs = tabs as { key: ProblemsTab }[];
  const tab = useRouteTab(routeTabs, routeTabs[0]?.key ?? "open");
  const [params, setParams] = useSearchParams();
  const navigate = useNavigate();
  const checksOpen = owner && params.get("checks") === "1";
  const recordOpen = canReadLogs && params.get("record") === "1";
  const [checksRevision, setChecksRevision] = useState(0);
  const [listRevision, setListRevision] = useState(0);
  const setFlag = (key: "checks" | "record", on: boolean) =>
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        if (on) next.set(key, "1");
        else next.delete(key);
        return next;
      },
      { preventScrollReset: true },
    );
  const setChecks = (on: boolean) => {
    if (!on) setChecksRevision((r) => r + 1);
    setFlag("checks", on);
  };
  if (tabs.length === 0) return <Navigate to="/" replace />;
  return (
    <DomainPage
      title={t("Problems")}
      base="/problems"
      tabs={tabs}
      active={tab}
      actions={
        canReadLogs || owner ? (
          <>
            {canReadLogs ? (
              <Button
                variant="outline"
                size="sm"
                aria-haspopup="dialog"
                onClick={() => setFlag("record", true)}
              >
                <CircleDot size={14} /> {t("Record a problem")}
              </Button>
            ) : null}
            {owner ? (
              <Button
                variant="outline"
                size="sm"
                aria-haspopup="dialog"
                onClick={() => setChecks(true)}
              >
                <ShieldCheck size={14} /> {t("Server checks")}
              </Button>
            ) : null}
          </>
        ) : undefined
      }
      status={
        owner ? (
          <ServerChecksStatus onOpen={() => setChecks(true)} revision={checksRevision} />
        ) : undefined
      }
    >
      {tab === "open" || tab === "resolved" ? (
        <ProblemList
          key={`${tab}-${listRevision}`}
          status={tab}
          canChange={canChange}
          onCounts={onCounts}
        />
      ) : null}
      {tab === "logs" ? <Logs /> : null}
      {tab === "audit-log" ? <AuditLog /> : null}
      {owner ? <ServerChecksDrawer open={checksOpen} onClose={() => setChecks(false)} /> : null}
      {canReadLogs ? (
        <RecordProblem
          open={recordOpen}
          onClose={() => setFlag("record", false)}
          onRecorded={() => {
            setListRevision((r) => r + 1);
            void refreshProblemSummary();
          }}
          onOpenProblem={
            canList
              ? (id) =>
                  navigate(`/problems/open?problem=${encodeURIComponent(id)}`, {
                    preventScrollReset: true,
                  })
              : undefined
          }
        />
      ) : null}
    </DomainPage>
  );
}
