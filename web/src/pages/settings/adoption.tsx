import { FileUp } from "lucide-react";
import { useCallback, useState } from "react";
import { toast } from "@braedonsaunders/appkit-ui";
import { t } from "../../i18n";
import { ApiError, apiFetch, errorMessage } from "../../lib/api";

export const base = "/adoption";
export const post = <T,>(path: string, body: unknown = {}) =>
  apiFetch<T>(base + path, { method: "POST", body: JSON.stringify(body) });

export function saveBlob(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement("a");
  anchor.href = url;
  anchor.download = name;
  anchor.click();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}

export async function failure(res: Response): Promise<ApiError> {
  const data = (await res.json().catch(() => ({}))) as {
    error?: { code?: string; message?: string };
  };
  return new ApiError(
    res.status,
    data.error?.code ?? "http",
    data.error?.message ?? t("Request failed ({status})", { status: res.status }),
  );
}

/** Runs one action at a time, reporting failures as toasts. */
export function useBusy() {
  const [busy, setBusy] = useState(false);
  const run = useCallback(async (fn: () => Promise<unknown>) => {
    setBusy(true);
    try {
      await fn();
      return true;
    } catch (e) {
      toast.error(errorMessage(e));
      return false;
    } finally {
      setBusy(false);
    }
  }, []);
  return { busy, run };
}

/** A native file picker styled as a button. */
export function FilePick({
  label,
  accept,
  disabled,
  onFile,
}: {
  label: string;
  accept: string;
  disabled?: boolean;
  onFile: (file: File) => void;
}) {
  return (
    <label
      className={`relative inline-flex h-8 cursor-pointer items-center gap-1.5 rounded-md border border-border bg-surface px-3 text-sm font-medium text-fg shadow-sm hover:bg-surface-hover focus-within:ring-2 focus-within:ring-ring/50 ${disabled ? "pointer-events-none opacity-50" : ""}`}
    >
      <FileUp size={14} /> {label}
      <input
        className="sr-only"
        type="file"
        accept={accept}
        aria-label={label}
        disabled={disabled}
        onChange={(e) => {
          const file = e.currentTarget.files?.[0];
          if (file) onFile(file);
          e.currentTarget.value = "";
        }}
      />
    </label>
  );
}
