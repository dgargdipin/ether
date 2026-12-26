import { cn } from "@braedonsaunders/appkit-ui";
import { ChevronRight } from "lucide-react";
import { useId, useState, type ReactNode } from "react";

/** A collapsed group of secondary controls. */
export function Disclosure({
  label,
  children,
  flush = false,
  defaultOpen = false,
}: {
  label: string;
  children: ReactNode;
  flush?: boolean;
  defaultOpen?: boolean;
}) {
  const [open, setOpen] = useState(defaultOpen);
  const id = useId();
  return (
    <div>
      <button
        type="button"
        aria-expanded={open}
        aria-controls={id}
        onClick={() => setOpen((v) => !v)}
        className="inline-flex items-center gap-1 rounded-md text-sm font-medium text-primary hover:underline max-md:min-h-10 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
      >
        <ChevronRight
          size={14}
          aria-hidden
          className={cn("transition-transform", open && "rotate-90")}
        />
        {label}
      </button>
      {open ? (
        <div
          id={id}
          className={cn(
            "mt-3 space-y-4",
            !flush && "rounded-lg border border-border-subtle bg-bg-subtle p-3",
          )}
        >
          {children}
        </div>
      ) : null}
    </div>
  );
}
