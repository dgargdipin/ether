import { Button, Input, Label, Switch } from "@braedonsaunders/appkit-ui";
import { X } from "lucide-react";
import { useId, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import type { Channel } from "./model";

export function ChannelPINLock({
  channel,
  onChange,
  onClose,
}: {
  channel: Channel;
  onChange: (lock: Pick<Channel, "pinLocked" | "pinLockedTitles">) => void;
  onClose: () => void;
}) {
  const [wholeChannel, setWholeChannel] = useState(!!channel.pinLocked);
  const [titles, setTitles] = useState(channel.pinLockedTitles ?? []);
  const [title, setTitle] = useState("");
  const titleId = useId();
  const addTitle = () => {
    const next = title.trim();
    if (!next) return;
    if (!titles.some((saved) => saved.toLowerCase() === next.toLowerCase())) {
      setTitles([...titles, next]);
    }
    setTitle("");
  };
  return (
    <Drawer
      open
      title={t("Channel PIN lock")}
      description={channel.name}
      onClose={onClose}
      footer={
        <div className="flex justify-end gap-2">
          <Button variant="outline" onClick={onClose}>
            {t("Cancel")}
          </Button>
          <Button
            onClick={() =>
              onChange({ pinLocked: wholeChannel || undefined, pinLockedTitles: titles })
            }
          >
            {t("Apply")}
          </Button>
        </div>
      }
    >
      <div className="space-y-4">
        <SettingsRow
          className="px-0 pt-0"
          title={t("Require a PIN for the whole channel")}
          description={t("Everyone uses their own profile PIN, including the owner.")}
          control={
            <Switch
              checked={wholeChannel}
              aria-label={t("Require a PIN for the whole channel")}
              onChange={(e) => setWholeChannel(e.currentTarget.checked)}
            />
          }
        />
        <div className="space-y-2">
          <Label htmlFor={titleId}>{t("Titles that need a PIN")}</Label>
          <form
            className="flex gap-2"
            onSubmit={(e) => {
              e.preventDefault();
              addTitle();
            }}
          >
            <Input
              id={titleId}
              value={title}
              maxLength={128}
              placeholder={t("Title as it appears in the guide")}
              onChange={(e) => setTitle(e.target.value)}
            />
            <Button
              variant="outline"
              type="submit"
              disabled={!title.trim() || titles.length >= 100}
            >
              {t("Add title")}
            </Button>
          </form>
          {titles.length > 0 && (
            <ul className="divide-y divide-border">
              {titles.map((name) => (
                <li key={name} className="flex items-center justify-between gap-2 py-2">
                  {name}
                  <Button
                    variant="ghost"
                    size="icon"
                    aria-label={t("Remove {name}", { name })}
                    onClick={() => setTitles(titles.filter((saved) => saved !== name))}
                  >
                    <X size={16} />
                  </Button>
                </li>
              ))}
            </ul>
          )}
        </div>
      </div>
    </Drawer>
  );
}
