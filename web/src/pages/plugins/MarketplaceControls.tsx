import { Alert, AlertDescription, Button, Input, Switch } from "@braedonsaunders/appkit-ui";
import { Plus, Store } from "lucide-react";
import { useEffect, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { t } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import { useStreamEvent } from "../../lib/stream";

const officialIndex = "https://braedonsaunders.github.io/ether-plugins/index.json";

interface MarketplaceSettings {
  marketplaces: { id: string; name: string; indexUrl: string; official: boolean }[];
  showAdultContent: boolean;
  marketplacesLocked: boolean;
  adultContentLocked: boolean;
}

export function MarketplaceControls({
  onChanged,
}: {
  onChanged: (showAdultContent: boolean) => void;
}) {
  const [settings, setSettings] = useState<MarketplaceSettings | null>(null);
  const [open, setOpen] = useState(false);
  const [link, setLink] = useState("");
  const [publicKey, setPublicKey] = useState("");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    const controller = new AbortController();
    apiFetch<MarketplaceSettings>("/plugins/marketplaces", { signal: controller.signal })
      .then((result) => {
        if (!controller.signal.aborted) setSettings(result);
      })
      .catch((err) => {
        if (!controller.signal.aborted) setError(errorMessage(err));
      });
    return () => controller.abort();
  }, []);

  useStreamEvent<{ marketplaces?: boolean }>("plugins.changed", (event) => {
    if (!event.data?.marketplaces) return;
    void apiFetch<MarketplaceSettings>("/plugins/marketplaces")
      .then(setSettings)
      .catch((err) => setError(errorMessage(err)));
  });

  const save = async (path: string, method: string, body?: object) => {
    setSaving(true);
    setError("");
    try {
      const next = await apiFetch<MarketplaceSettings>("/plugins/marketplaces" + path, {
        method,
        body: body ? JSON.stringify(body) : undefined,
      });
      setSettings(next);
      onChanged(next.showAdultContent);
      return true;
    } catch (err) {
      setError(errorMessage(err));
      return false;
    } finally {
      setSaving(false);
    }
  };

  const add = async (address: string, key?: string) => {
    if (await save("", "POST", { link: address, publicKey: key })) {
      setLink("");
      setPublicKey("");
    }
  };

  const managed = t("This setting is managed outside the console.");
  return (
    <>
      <label className="flex items-center gap-2 text-xs text-fg">
        <Switch
          aria-label={t("Show adult content")}
          checked={settings?.showAdultContent ?? false}
          disabled={!settings || settings.adultContentLocked || saving}
          onChange={(event) =>
            void save("/adult-content", "PUT", { showAdultContent: event.currentTarget.checked })
          }
        />
        <span title={settings?.adultContentLocked ? managed : undefined}>
          {t("Show adult content")}
        </span>
      </label>
      <Button size="sm" variant="outline" onClick={() => setOpen(true)}>
        <Store size={13} aria-hidden /> {t("Marketplaces")}
      </Button>
      {error && !open ? (
        <span role="alert" className="text-xs text-danger">
          {error}
        </span>
      ) : null}
      <Drawer open={open} onClose={() => setOpen(false)} title={t("Marketplaces")}>
        <div className="space-y-5">
          {error ? (
            <Alert variant="destructive">
              <AlertDescription>{error}</AlertDescription>
            </Alert>
          ) : null}
          {settings?.marketplaces.length ? (
            <ul className="divide-y divide-border rounded-xl border border-border">
              {settings.marketplaces.map((market) => (
                <li key={market.id} className="flex items-center justify-between gap-3 px-3 py-2">
                  <div className="min-w-0">
                    <div className="truncate text-sm font-medium">{market.name}</div>
                    <div className="truncate text-xs text-fg-muted">{market.indexUrl}</div>
                  </div>
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={saving || settings.marketplacesLocked}
                    onClick={() => void save("/" + encodeURIComponent(market.id), "DELETE")}
                  >
                    {t("Remove")}
                  </Button>
                </li>
              ))}
            </ul>
          ) : null}
          {settings?.marketplacesLocked ? <p className="text-sm text-fg-muted">{managed}</p> : null}
          {settings && !settings.marketplacesLocked ? (
            <form
              className="space-y-3"
              onSubmit={(event) => {
                event.preventDefault();
                if (!saving && link.trim()) void add(link, publicKey);
              }}
            >
              <label className="block space-y-1.5 text-sm">
                <span>{t("Marketplace link")}</span>
                <Input
                  value={link}
                  onChange={(e) => setLink(e.currentTarget.value)}
                  maxLength={4096}
                />
              </label>
              <details>
                <summary className="cursor-pointer text-sm text-fg-muted">
                  {t("Enter a signing key separately")}
                </summary>
                <label className="mt-2 block space-y-1.5 text-sm">
                  <span>{t("Signing key")}</span>
                  <Input
                    value={publicKey}
                    onChange={(e) => setPublicKey(e.currentTarget.value)}
                    maxLength={256}
                  />
                </label>
              </details>
              <div className="flex flex-wrap gap-2">
                <Button type="submit" size="sm" disabled={saving || !link.trim()}>
                  <Plus size={14} aria-hidden /> {t("Add marketplace")}
                </Button>
                {!settings.marketplaces.some((market) => market.official) ? (
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    disabled={saving}
                    onClick={() => void add(officialIndex)}
                  >
                    {t("Add the official marketplace")}
                  </Button>
                ) : null}
              </div>
            </form>
          ) : null}
        </div>
      </Drawer>
    </>
  );
}
