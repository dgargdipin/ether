import { Button, Label, Textarea, toast } from "@braedonsaunders/appkit-ui";
import { useEffect, useId, useRef, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { t } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";

/** Where a player message went (app.streamMessageResult). */
export type MessageResult = {
  streams: number;
  shown: number;
  plex: number;
  stopped: number;
};

/** sessions.MaxSessionMessage */
export const MAX_PLAYER_MESSAGE = 4096;

/** Sends a message to one stream, and with stop ends it with the message as the reason. */
export async function sendPlayerMessage(
  id: string,
  message: string,
  stop: boolean,
): Promise<boolean> {
  try {
    const r = await apiFetch<MessageResult>(`/stats/sessions/${encodeURIComponent(id)}/message`, {
      method: "POST",
      body: JSON.stringify({ message, stop }),
    });
    return reportMessage(r, stop);
  } catch (e) {
    toast.error(errorMessage(e));
    return false;
  }
}

/** Toast where a message went; false when nothing was playing. */
export function reportMessage(r: MessageResult, stop: boolean): boolean {
  if (!r.streams) {
    toast.error(t("Nothing is playing"));
    return false;
  }
  if ((stop && !r.stopped) || (!stop && !r.shown && !r.plex)) {
    toast.error(t("The request could not be completed. Try again."));
    return false;
  }
  if (stop) toast.success(r.stopped === 1 ? t("Stream stopped") : t("Streams stopped"));
  else if (r.plex && !r.shown) toast.warning(t("Plex apps can't show messages."));
  else toast.success(t("Message sent"));
  return true;
}

/** Compose a message for one stream. */
export function PlayerMessageDrawer({
  open,
  viewer,
  stopOnly = false,
  onClose,
  onSend,
}: {
  open: boolean;
  viewer: string;
  stopOnly?: boolean;
  onClose: () => void;
  onSend: (message: string, stop: boolean) => Promise<boolean>;
}) {
  const [text, setText] = useState("");
  const [busy, setBusy] = useState(false);
  const message = text.trim();
  const send = async (stop: boolean) => {
    setBusy(true);
    try {
      if (await onSend(message, stop)) {
        setText("");
        onClose();
      }
    } finally {
      setBusy(false);
    }
  };
  return (
    <Drawer
      open={open}
      onClose={() => {
        if (!busy) onClose();
      }}
      title={t("Send a message to {viewer}", { viewer })}
      size="md"
      footer={
        <div className="flex w-full flex-wrap justify-end gap-2">
          <Button variant="outline" disabled={busy} onClick={onClose}>
            {t("Cancel")}
          </Button>
          <Button variant="outline" disabled={busy || !message} onClick={() => void send(true)}>
            {t("Stop with this message")}
          </Button>
          {!stopOnly && (
            <Button disabled={busy || !message} onClick={() => void send(false)}>
              {t("Send")}
            </Button>
          )}
        </div>
      }
    >
      <MessageField value={text} onChange={setText} />
    </Drawer>
  );
}

function MessageField({ value, onChange }: { value: string; onChange: (text: string) => void }) {
  const id = useId();
  const ref = useRef<HTMLTextAreaElement>(null);
  useEffect(() => {
    const field = ref.current;
    // Let the drawer record its trigger before moving focus into the composer.
    queueMicrotask(() => {
      if (ref.current === field) field?.focus({ preventScroll: true });
    });
  }, []);
  return (
    <div className="space-y-2">
      <Label htmlFor={id}>{t("Message")}</Label>
      <Textarea
        ref={ref}
        id={id}
        rows={4}
        maxLength={MAX_PLAYER_MESSAGE}
        value={value}
        onChange={(event) => onChange(event.target.value)}
      />
    </div>
  );
}
