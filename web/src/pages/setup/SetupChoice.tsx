import { cn } from "@braedonsaunders/appkit-ui";
import { Check } from "lucide-react";
import type { ReactNode } from "react";

/** One option card in the setup wizard; its fields open below it when chosen. */
export function SetupChoice({
  pressed,
  onClick,
  logo,
  title,
  line,
  detail,
  note,
  disabled = false,
  children,
}: {
  pressed: boolean;
  /** A choice the server settles: shown, but not changeable here. */
  disabled?: boolean;
  onClick: () => void;
  logo: ReactNode;
  title: string;
  line: string;
  detail?: string;
  note?: string;
  children?: ReactNode;
}) {
  return (
    <section
      className={cn(
        "rounded-xl border",
        pressed ? "border-primary bg-primary/10" : "border-border bg-surface",
      )}
    >
      <button
        type="button"
        aria-pressed={pressed}
        disabled={disabled}
        onClick={onClick}
        className="flex w-full items-center gap-3 p-4 text-left"
      >
        <span className="grid size-7 shrink-0 place-items-center text-fg">{logo}</span>
        <span className="min-w-0 flex-1">
          <span className="block text-sm font-medium text-fg">{title}</span>
          <span className="block text-sm text-fg-muted">{line}</span>
          {detail ? <span className="mt-1 block text-sm text-fg-muted">{detail}</span> : null}
        </span>
        {pressed ? <Check size={18} className="shrink-0 text-primary" aria-hidden /> : null}
      </button>
      {pressed && note ? <p className="px-4 pb-3 text-sm text-fg">{note}</p> : null}
      {pressed && children ? <div className="space-y-4 px-4 pb-4">{children}</div> : null}
    </section>
  );
}
