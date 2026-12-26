import { Input, cn } from "@braedonsaunders/appkit-ui";
import { Search, X } from "lucide-react";
import { useImperativeHandle, useRef, type Ref } from "react";
import { useSearchParams } from "react-router-dom";
import { t } from "../../i18n";
import { useUrlSearchDraft } from "../../lib/useUrlSearchDraft";

export function ActivitySearch({
  label,
  placeholder,
  className,
  draftRef,
}: {
  label: string;
  placeholder: string;
  className?: string;
  draftRef?: Ref<string>;
}) {
  const [params, setParams] = useSearchParams();
  const input = useRef<HTMLInputElement>(null);
  const [draft, setDraft] = useUrlSearchDraft(
    params.get("q") ?? "",
    (value, options) => {
      const next = new URLSearchParams(params);
      if (value) next.set("q", value);
      else next.delete("q");
      setParams(next, options);
    },
    250,
  );
  useImperativeHandle(draftRef, () => draft, [draft]);

  return (
    <div className={cn("relative", className)}>
      <Search
        className="pointer-events-none absolute start-2.5 top-1/2 -translate-y-1/2 text-fg-subtle"
        size={16}
        aria-hidden
      />
      <Input
        ref={input}
        type="search"
        className={cn(
          "h-8 ps-9 max-md:h-10 [&::-webkit-search-cancel-button]:hidden",
          draft ? "pe-9 max-md:pe-10" : "pe-3",
        )}
        aria-label={label}
        placeholder={placeholder}
        value={draft}
        onChange={(event) => {
          const value = event.currentTarget.value;
          setDraft(value, value === "");
        }}
      />
      {draft && (
        <button
          type="button"
          className="absolute end-0 top-1/2 grid size-8 -translate-y-1/2 place-items-center rounded text-fg-subtle hover:text-fg-muted"
          aria-label={t("Clear search")}
          onClick={() => {
            setDraft("", true);
            input.current?.focus();
          }}
        >
          <X size={16} aria-hidden />
        </button>
      )}
    </div>
  );
}
