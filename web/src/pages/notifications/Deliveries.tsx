import { getLocale, localized, t } from "../../i18n";
import { pagedTableLabels } from "../../i18n/appkit-labels";
import { Badge, EmptyState } from "@braedonsaunders/appkit-ui";
import { Inbox } from "lucide-react";
import { Section } from "../../components/layout";
import { PagedTable } from "../../components/PagedTable";
import { useRegistry } from "../../lib/extend";
import { channelName, eventLabel, type Delivery, type NotificationsData } from "./types";

function statusVariant(status: string) {
  const s = status.toLowerCase();
  if (/(fail|error|timeout|reject)/.test(s)) return "destructive" as const;
  if (/(sent|deliver|ok|success)/.test(s)) return "success" as const;
  if (/(queue|pending|digest|wait)/.test(s)) return "info" as const;
  return "secondary" as const;
}

const STATUS_LABELS: Record<string, string> = localized(() => ({
  pending: t("pending"),
  sending: t("sending"),
  sent: t("sent"),
  failed: t("failed"),
  cancelled: t("cancelled"),
}));
const statusLabel = (status: string) => STATUS_LABELS[status] ?? status;

/** Recent notification deliveries and their outcome. */
export function Deliveries({ data }: { data: NotificationsData }) {
  const { descriptors } = useRegistry("channelKind", "eventKind");
  const name = (d: Delivery) => {
    const c = data.channels.find((c) => c.id === d.channel);
    return c ? channelName(c, descriptors) : d.channel;
  };
  const deliveryError = (d: Delivery) =>
    d.error === "Invalid notification data"
      ? t("Ether could not read this notification.")
      : (d.error ?? "");
  return (
    <Section title={t("Delivery history")}>
      {data.deliveries.length ? (
        <PagedTable
          rows={data.deliveries}
          rowKey={(d) => String(d.id)}
          pageSize={25}
          empty={t("No queued notifications.")}
          defaultSort={{ key: "created", dir: "desc" }}
          labels={pagedTableLabels({
            searchLabel: t("Search deliveries"),
            searchPlaceholder: t("Find a channel or status…"),
          })}
          columns={[
            {
              key: "created",
              header: t("Queued"),
              mobileRole: "meta",
              sortValue: (d) => d.created,
              cell: (d) => new Date(d.created * 1000).toLocaleString(getLocale()),
            },
            {
              key: "channel",
              header: t("Channel"),
              mobileRole: "primary",
              search: name,
              sortValue: name,
              cell: name,
            },
            {
              key: "kind",
              header: t("Event"),
              mobileRole: "meta",
              search: (d) => eventLabel(d.kind ?? "", descriptors),
              cell: (d) => eventLabel(d.kind ?? "", descriptors),
            },
            {
              key: "error",
              header: t("Details"),
              mobileRole: "meta",
              search: deliveryError,
              cell: (d) =>
                deliveryError(d) ||
                (d.status === "pending" && d.due
                  ? t("Scheduled {time}", {
                      time: new Date(d.due * 1000).toLocaleString(getLocale()),
                    })
                  : "—"),
            },
            {
              key: "status",
              header: t("Status"),
              mobileRole: "badge",
              search: (d) => `${d.status} ${statusLabel(d.status)}`,
              sortValue: (d) => d.status,
              cell: (d) => <Badge variant={statusVariant(d.status)}>{statusLabel(d.status)}</Badge>,
            },
          ]}
        />
      ) : (
        <EmptyState icon={<Inbox />} title={t("No queued notifications")} />
      )}
    </Section>
  );
}
