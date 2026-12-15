import { Badge } from "@braedonsaunders/appkit-ui";
import { X } from "lucide-react";
import { useId, useState } from "react";
import { t } from "../i18n";
import { apiFetch } from "../lib/api";
import { useAsync } from "../lib/hooks";

/** One owner tag in use and how many titles carry it. */
export type OwnerTag = { tag: string; count: number };

/** Every owner tag in use, most used first. */
export function useOwnerTags(enabled = true) {
  return useAsync(
    (signal) =>
      enabled
        ? apiFetch<{ tags: OwnerTag[] }>("/catalog/tags", { signal }).then((r) => r.tags)
        : Promise.resolve([]),
    [enabled],
  );
}

export function normalizeTag(text: string): string {
  const tag = text.trim().toLowerCase();
  return [...tag].length <= 64 && !tag.includes("\0") ? tag : "";
}

/** Owner tags as removable chips, with suggestions from the tags in use. */
export function TagPicker({
  value,
  onChange,
  ariaLabel,
  maxTags = 100,
}: {
  value: string[];
  onChange: (tags: string[]) => void;
  ariaLabel: string;
  maxTags?: number;
}) {
  const listId = useId();
  const { data: suggestions } = useOwnerTags();
  const [draft, setDraft] = useState("");
  const add = (text: string) => {
    const tag = normalizeTag(text);
    if (tag && !value.includes(tag) && value.length < maxTags) onChange([...value, tag]);
    setDraft("");
  };
  return (
    <div className="flex h-10 min-w-0 items-center gap-1.5 rounded-lg border border-border bg-surface px-3 shadow-sm transition focus-within:border-primary focus-within:ring-2 focus-within:ring-ring/25">
      {value.length ? (
        <div className="flex min-w-0 items-center gap-1 overflow-x-auto py-0.5 [scrollbar-width:none]">
          {value.map((tag) => (
            <Badge key={tag} variant="secondary" className="shrink-0 gap-1 whitespace-nowrap">
              <span className="max-w-28 truncate" title={tag}>
                {tag}
              </span>
              <button
                type="button"
                className="rounded-sm text-fg-muted hover:text-fg focus-visible:outline focus-visible:outline-ring"
                aria-label={t("Remove {tag}", { tag })}
                onClick={() => onChange(value.filter((v) => v !== tag))}
              >
                <X size={12} aria-hidden />
              </button>
            </Badge>
          ))}
        </div>
      ) : null}
      <input
        className="min-w-16 flex-1 bg-transparent text-base text-fg outline-none placeholder:text-fg-subtle sm:text-sm"
        list={listId}
        aria-label={ariaLabel}
        value={draft}
        disabled={value.length >= maxTags}
        placeholder={value.length ? t("Tag") : t("Type a tag and press Enter")}
        onChange={(event) => setDraft(event.currentTarget.value)}
        onKeyDown={(event) => {
          if (event.key !== "Enter") return;
          event.preventDefault();
          add(draft);
        }}
        onBlur={() => {
          if (draft.trim()) add(draft);
        }}
      />
      <datalist id={listId}>
        {(suggestions ?? [])
          .filter((s) => !value.includes(s.tag))
          .map((s) => (
            <option key={s.tag} value={s.tag} />
          ))}
      </datalist>
    </div>
  );
}
