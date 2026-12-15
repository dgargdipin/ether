import { Button, Input, Popover, toast } from "@braedonsaunders/appkit-ui";
import { Tag } from "lucide-react";
import { useId, useState } from "react";
import { normalizeTag, useOwnerTags } from "../../../components/TagPicker";
import { t } from "../../../i18n";
import { apiFetch, errorMessage } from "../../../lib/api";
import { SelectionAction } from "./SelectionAction";

export function BulkTitleTags({
  keys,
  disabled,
  onChanged,
  menu,
}: {
  keys: string[];
  disabled: boolean;
  onChanged: () => void;
  menu: boolean;
}) {
  const [mode, setMode] = useState<"add" | "remove" | null>(null);
  const [text, setText] = useState("");
  const [saving, setSaving] = useState(false);
  const listId = useId();
  const { data: tags } = useOwnerTags(mode !== null);
  const tag = normalizeTag(text);

  async function submit(action: "add" | "remove") {
    if (!tag || saving || disabled) return;
    setSaving(true);
    try {
      const result = await apiFetch<{ changed: number; skipped?: string[] }>("/catalog/tags/bulk", {
        method: "POST",
        body: JSON.stringify({ keys, [action]: [tag] }),
      });
      if (result.skipped?.length) {
        toast.error(t("Tags not changed on {count} titles", { count: result.skipped.length }));
      } else {
        toast.success(t("Tags updated"));
      }
      setMode(null);
      onChanged();
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setSaving(false);
    }
  }

  return (["add", "remove"] as const).map((action) => (
    <Popover
      key={action}
      open={mode === action}
      onOpenChange={(open) => {
        if (!saving && !open) setMode((current) => (current === action ? null : current));
      }}
      align={menu ? "end" : "start"}
      side="bottom"
      className="w-72 max-w-[calc(100vw-1rem)] p-2"
      trigger={
        <SelectionAction
          menu={menu}
          disabled={disabled || saving}
          aria-haspopup="dialog"
          aria-expanded={mode === action}
          onClick={() => {
            setText("");
            setMode((current) => (current === action ? null : action));
          }}
        >
          {menu && <Tag size={14} className="shrink-0" aria-hidden />}
          {action === "add" ? t("Add tag…") : t("Remove tag…")}
        </SelectionAction>
      }
    >
      <form
        className="flex items-center gap-2"
        onSubmit={(event) => {
          event.preventDefault();
          void submit(action);
        }}
      >
        <Input
          autoFocus
          list={listId}
          aria-label={action === "add" ? t("Tag to add") : t("Tag to remove")}
          placeholder={t("Tag")}
          value={text}
          disabled={disabled || saving}
          onChange={(event) => setText(event.currentTarget.value)}
        />
        <datalist id={listId}>
          {(tags ?? []).map(({ tag }) => (
            <option key={tag} value={tag} />
          ))}
        </datalist>
        <Button size="sm" type="submit" disabled={disabled || saving || !tag}>
          {t("Apply")}
        </Button>
      </form>
    </Popover>
  ));
}
