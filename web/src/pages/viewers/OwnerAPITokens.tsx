import {
  Alert,
  AlertDescription,
  Button,
  Input,
  Spinner,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  confirmDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import { Plus } from "lucide-react";
import { useId, useState } from "react";
import { CopyButton } from "../../components/CopyButton";
import { Drawer } from "../../components/Drawer";
import { ResponsiveTable } from "../../components/PagedTable";
import { t } from "../../i18n";
import { ApiError, apiFetch } from "../../lib/api";
import { formatDateTime } from "../../lib/format";
import { useAsync, useMediaQuery } from "../../lib/hooks";

export type OwnerAPIToken = {
  id: string;
  name: string;
  scope: "read" | "full";
  expiresAt: number;
  lastUsed: number;
  createdAt: number;
};

const endpoint = "/owner-api-tokens";

function scopeLabel(scope: OwnerAPIToken["scope"]) {
  return scope === "read" ? t("Read only") : t("Full access");
}

function tokenDate(time: number) {
  return time ? formatDateTime(new Date(time)) : t("Never");
}

export function CreateOwnerAPITokenButton({ onCreated }: { onCreated: () => void }) {
  const [open, setOpen] = useState(false);

  return (
    <>
      <Button type="button" size="sm" onClick={() => setOpen(true)}>
        <Plus size={14} aria-hidden />
        {t("Create token")}
      </Button>
      {open ? <CreateTokenDrawer onClose={() => setOpen(false)} onCreated={onCreated} /> : null}
    </>
  );
}

export function OwnerAPITokens({ revision }: { revision: number }) {
  const isPhone = useMediaQuery("(max-width: 767px)");
  const list = useAsync(
    (signal) => apiFetch<{ tokens: OwnerAPIToken[] }>(endpoint, { signal }),
    [revision],
  );
  const [selected, setSelected] = useState<OwnerAPIToken>();

  return (
    <>
      {list.error ? (
        <div className="flex flex-wrap items-center justify-between gap-2">
          <p className="text-sm text-fg-muted" role="alert">
            {t("Could not load API tokens.")}
          </p>
          <Button variant="outline" size="sm" onClick={() => void list.reload()}>
            {t("Try again")}
          </Button>
        </div>
      ) : null}
      {!list.data && list.loading ? (
        <Spinner size={18} label={t("Loading API tokens")} />
      ) : list.data?.tokens.length === 0 ? (
        <p className="text-sm text-fg-muted">{t("No API tokens yet.")}</p>
      ) : list.data ? (
        isPhone ? (
          <ResponsiveTable
            ariaLabel={t("API tokens")}
            rows={list.data.tokens}
            rowKey={(token) => token.id}
            onRowClick={(token) => setSelected(token)}
            columns={[
              {
                key: "name",
                header: t("Name"),
                mobileRole: "primary",
                cell: (token) => <span className="font-medium text-fg">{token.name}</span>,
              },
              {
                key: "scope",
                header: t("Access level"),
                mobileRole: "badge",
                cell: (token) => (
                  <span className="text-xs text-fg-muted">{scopeLabel(token.scope)}</span>
                ),
              },
              {
                key: "expiresAt",
                header: t("Expiry date"),
                mobileRole: "meta",
                cell: (token) => tokenDate(token.expiresAt),
              },
              {
                key: "lastUsed",
                header: t("Last used"),
                mobileRole: "meta",
                cell: (token) => tokenDate(token.lastUsed),
              },
            ]}
          />
        ) : (
          <Table aria-label={t("API tokens")}>
            <TableHeader>
              <TableRow>
                <TableHead>{t("Name")}</TableHead>
                <TableHead>{t("Access level")}</TableHead>
                <TableHead>{t("Expiry date")}</TableHead>
                <TableHead>{t("Last used")}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {list.data.tokens.map((token) => (
                <TableRow
                  key={token.id}
                  tabIndex={0}
                  aria-haspopup="dialog"
                  className="cursor-pointer focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring"
                  data-state={selected?.id === token.id ? "selected" : undefined}
                  onClick={() => setSelected(token)}
                  onKeyDown={(event) => {
                    if (event.key === "Enter" || event.key === " ") {
                      event.preventDefault();
                      setSelected(token);
                    }
                  }}
                >
                  <TableCell className="font-medium">{token.name}</TableCell>
                  <TableCell>{scopeLabel(token.scope)}</TableCell>
                  <TableCell>{tokenDate(token.expiresAt)}</TableCell>
                  <TableCell>{tokenDate(token.lastUsed)}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )
      ) : null}
      {selected ? (
        <TokenDrawer
          token={selected}
          onClose={() => setSelected(undefined)}
          onRevoked={() => {
            setSelected(undefined);
            void list.reload();
          }}
        />
      ) : null}
    </>
  );
}

function TokenDrawer({
  token,
  onClose,
  onRevoked,
}: {
  token: OwnerAPIToken;
  onClose: () => void;
  onRevoked: () => void;
}) {
  const [revoking, setRevoking] = useState(false);

  async function revoke() {
    setRevoking(true);
    try {
      const confirmed = await confirmDialog({
        title: t("Revoke this API token?"),
        message: t("Tools using {name} will lose access right away.", { name: token.name }),
        confirmLabel: t("Revoke"),
        tone: "danger",
      });
      if (!confirmed) return;
      await apiFetch(`${endpoint}/${encodeURIComponent(token.id)}`, { method: "DELETE" });
      toast.success(t("API token revoked"));
      onRevoked();
    } catch (error) {
      if (error instanceof ApiError && error.status === 404) {
        onRevoked();
      } else {
        toast.error(t("Could not revoke the API token."));
      }
    } finally {
      setRevoking(false);
    }
  }

  return (
    <Drawer
      open
      title={token.name}
      size="md"
      onClose={() => {
        if (!revoking) onClose();
      }}
      footer={
        <div className="flex w-full flex-wrap justify-end gap-2">
          <Button variant="outline" disabled={revoking} onClick={onClose}>
            {t("Close")}
          </Button>
          <Button variant="destructive" disabled={revoking} onClick={() => void revoke()}>
            {t("Revoke")}
          </Button>
        </div>
      }
    >
      <dl className="divide-y divide-border text-sm">
        {[
          [t("Access level"), scopeLabel(token.scope)],
          [t("Expiry date"), tokenDate(token.expiresAt)],
          [t("Last used"), tokenDate(token.lastUsed)],
        ].map(([label, value]) => (
          <div key={label} className="flex flex-wrap justify-between gap-x-4 gap-y-1 py-3">
            <dt className="text-fg-muted">{label}</dt>
            <dd>{value}</dd>
          </div>
        ))}
      </dl>
    </Drawer>
  );
}

function dateInputValue(daysFromToday: number) {
  const date = new Date();
  date.setDate(date.getDate() + daysFromToday);
  const month = String(date.getMonth() + 1).padStart(2, "0");
  const day = String(date.getDate()).padStart(2, "0");
  return `${date.getFullYear()}-${month}-${day}`;
}

function createError(error: unknown) {
  if (error instanceof ApiError) {
    switch (error.code) {
      case "owner_api_expiry":
        return t("Choose an expiry date in the future.");
      case "owner_api_name":
        return t("Enter a name with 1 to 64 characters.");
      case "owner_api_not_ready":
        return t("Every server in the cluster must support API tokens before you can create one.");
    }
  }
  return t("Could not create an API token.");
}

function CreateTokenDrawer({ onClose, onCreated }: { onClose: () => void; onCreated: () => void }) {
  const formId = useId();
  const [name, setName] = useState("");
  const [scope, setScope] = useState<OwnerAPIToken["scope"]>("read");
  const [expiry, setExpiry] = useState(() => dateInputValue(30));
  const [secret, setSecret] = useState<string>();
  const [creating, setCreating] = useState(false);
  const [error, setError] = useState<unknown>();

  async function create() {
    if (creating) return;
    setCreating(true);
    setError(undefined);
    try {
      const expiresAt = new Date(`${expiry}T23:59:59`).getTime();
      const result = await apiFetch<{ token: string }>(endpoint, {
        method: "POST",
        body: JSON.stringify({ name: name.trim(), scope, expiresAt }),
      });
      setSecret(result.token);
      onCreated();
    } catch (err) {
      setError(err);
    } finally {
      setCreating(false);
    }
  }

  return (
    <Drawer
      open
      title={secret ? t("API token created") : t("Create API token")}
      size="md"
      onClose={() => {
        if (!creating) onClose();
      }}
      footer={
        <div className="flex w-full flex-wrap justify-end gap-2">
          {secret ? (
            <>
              <CopyButton value={secret} label={t("Copy token")} />
              <Button onClick={onClose}>{t("Done")}</Button>
            </>
          ) : (
            <>
              <Button variant="outline" disabled={creating} onClick={onClose}>
                {t("Cancel")}
              </Button>
              <Button type="submit" form={formId} disabled={creating || !name.trim() || !expiry}>
                {creating ? t("Creating…") : t("Create token")}
              </Button>
            </>
          )}
        </div>
      }
    >
      {secret ? (
        <div className="space-y-2">
          <code className="block break-all rounded-lg border border-border bg-bg-subtle px-3 py-2 font-mono text-sm text-fg select-all">
            {secret}
          </code>
          <p className="text-sm text-fg-muted">{t("Shown only once. Copy it now.")}</p>
        </div>
      ) : (
        <form
          id={formId}
          className="space-y-5"
          onSubmit={(event) => {
            event.preventDefault();
            void create();
          }}
        >
          <label className="block space-y-2 text-sm font-medium">
            <span>{t("Name")}</span>
            <Input
              required
              maxLength={64}
              value={name}
              onChange={(event) => setName(event.currentTarget.value)}
            />
          </label>
          <fieldset className="space-y-3">
            <legend className="mb-2 text-sm font-medium">{t("Access level")}</legend>
            <label className="flex items-start gap-2 text-sm">
              <input
                className="mt-1"
                type="radio"
                name="scope"
                checked={scope === "read"}
                onChange={() => setScope("read")}
              />
              <span>
                <span className="block font-medium">{t("Read only")}</span>
                <span className="block text-fg-muted">{t("Check status and scan progress.")}</span>
              </span>
            </label>
            <label className="flex items-start gap-2 text-sm">
              <input
                className="mt-1"
                type="radio"
                name="scope"
                checked={scope === "full"}
                onChange={() => setScope("full")}
              />
              <span>
                <span className="block font-medium">{t("Full access")}</span>
                <span className="block text-fg-muted">
                  {t(
                    "Make changes in Ether, including starting scans. Sign-in and token settings stay in the console.",
                  )}
                </span>
              </span>
            </label>
          </fieldset>
          <label className="block space-y-2 text-sm font-medium">
            <span>{t("Expiry date")}</span>
            <Input
              required
              type="date"
              min={dateInputValue(0)}
              value={expiry}
              onChange={(event) => setExpiry(event.currentTarget.value)}
            />
          </label>
          {error ? (
            <Alert variant="destructive" role="alert">
              <AlertDescription>{createError(error)}</AlertDescription>
            </Alert>
          ) : null}
        </form>
      )}
    </Drawer>
  );
}
