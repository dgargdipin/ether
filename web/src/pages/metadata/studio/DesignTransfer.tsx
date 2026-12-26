import { Button, Input, Select, Textarea } from "@braedonsaunders/appkit-ui";
import { useEffect, useId, useRef, useState } from "react";
import { Drawer } from "../../../components/Drawer";
import { t } from "../../../i18n";
import { ApiError, apiFetch, errorMessage } from "../../../lib/api";
import {
  applyPresetById,
  applyStyleOverride,
  snapshotAsStyleOverride,
  type Overlays,
  type StyleOverride,
} from "../model";

export type DesignImportFormat = "ether" | "kometa" | "postersplus";

type ImportResult = {
  design: StyleOverride;
  ratingSources: string[] | null;
  report?: OverlayImport[];
  /** Names (never values) of keys and title ids left out of a PostersPlus link. */
  removed?: string[];
};

type OverlayImport = {
  name: string;
  status: "ready" | "adjusted" | "skipped";
  reason?:
    | "age_rating"
    | "closest"
    | "condition"
    | "external_file"
    | "no_match"
    | "data_source"
    | "font"
    | "gradient"
    | "instance"
    | "landscape"
    | "logo_geometry"
    | "no_art"
    | "printed_title"
    | "unused";
};

type ImportReview = ImportResult & {
  libraries?: (ImportResult & { name: string })[];
};

export function downloadStudioDesign(settings: Overlays, name: string) {
  const { canvas, ratingSources = null, ...design } = snapshotAsStyleOverride(settings);
  const { elements = [], ...layout } = canvas ?? {};
  const file = {
    name,
    schemaVersion: 1,
    elements,
    design: { ...design, canvas: layout },
    ratingSources,
  };
  const url = URL.createObjectURL(
    new Blob([JSON.stringify(file, null, 2)], {
      type: "application/json",
    }),
  );
  const link = document.createElement("a");
  link.href = url;
  link.download = "ether-poster-preset.json";
  document.body.appendChild(link);
  link.click();
  link.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}

export function importStudioDraft(
  settings: Overlays,
  format: DesignImportFormat,
  result: ImportResult,
): Overlays {
  if (format === "ether" || format === "postersplus") {
    const preset = { id: "imported", name: "", description: "", override: result.design };
    return {
      ...applyPresetById(settings, preset.id, [preset]),
      ratingSources:
        format === "postersplus"
          ? (result.ratingSources ?? settings.ratingSources)
          : result.ratingSources,
    };
  }
  const current = settings.canvas;
  const imported = result.design.canvas;
  return {
    ...applyStyleOverride(settings, {
      ...result.design,
      canvas: { ...current, ...imported, objects: { ...current?.objects, ...imported?.objects } },
    }),
    ratingSources: result.ratingSources?.length
      ? [...new Set([...(settings.ratingSources ?? []), ...result.ratingSources])]
      : settings.ratingSources,
  };
}

function overlayImportDetail(reason: OverlayImport["reason"]) {
  switch (reason) {
    case "age_rating":
      return t("Uses Ether’s age rating.");
    case "closest":
      return t("Uses the closest Ether settings.");
    case "condition":
      return t("Uses rules Ether cannot copy.");
    case "external_file":
      return t("This overlay is in another file.");
    case "no_match":
      return t("Ether has no matching overlay.");
    case "data_source":
      return t("Ether uses its own ratings and title facts.");
    case "font":
      return t("Ether draws this in its own font.");
    case "gradient":
      return t("Ether draws its own shade here.");
    case "instance":
      return t("This only works on the server that made the link.");
    case "landscape":
      return t("Ether uses its own wide layout.");
    case "logo_geometry":
      return t("Ether sizes and places the logo its own way.");
    case "no_art":
      return t("Titles with no artwork use Ether’s own background.");
    case "printed_title":
      return t("Shading is left out when the poster already has its title printed on it");
    case "unused":
      return t("Nothing in this design uses it.");
  }
}

export function DesignImportDrawer({
  format,
  onClose,
  onApply,
}: {
  format: DesignImportFormat;
  onClose: () => void;
  onApply: (result: ImportResult) => void;
}) {
  const kometa = format === "kometa";
  const postersPlus = format === "postersplus";
  const showsReport = format !== "ether";
  const fileID = useId();
  const pasteID = useId();
  const libraryID = useId();
  const request = useRef<AbortController | null>(null);
  const [file, setFile] = useState<File>();
  const [paste, setPaste] = useState("");
  const [reviewed, setReviewed] = useState<ImportReview>();
  const [source, setSource] = useState("");
  const libraries = reviewed?.libraries ?? [];
  const result = libraries.length
    ? source === "file"
      ? reviewed
      : libraries[Number(source)]
    : reviewed;
  const report = result?.report ?? [];
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  useEffect(() => () => request.current?.abort(), []);

  async function review() {
    const controller = new AbortController();
    request.current?.abort();
    request.current = controller;
    setBusy(true);
    setReviewed(undefined);
    setError("");
    try {
      if (file && file.size > 256 * 1024) {
        setError(t("This file is too large."));
        return;
      }
      const text = file ? await file.text() : paste;
      if (controller.signal.aborted) return;
      const parsed = await apiFetch<ImportReview>(`/discovery/overlays/import/${format}`, {
        method: "POST",
        body: JSON.stringify({ text }),
        signal: controller.signal,
      });
      if (!controller.signal.aborted) {
        setSource(parsed.libraries?.length ? "0" : "");
        setReviewed(parsed);
      }
    } catch (err) {
      if (!controller.signal.aborted) {
        setError(
          err instanceof ApiError
            ? err.code === "studio_import"
              ? t(err.message)
              : errorMessage(err)
            : t("Ether could not read the file."),
        );
      }
    } finally {
      if (!controller.signal.aborted) setBusy(false);
    }
  }

  return (
    <Drawer
      open
      onClose={onClose}
      size="md"
      title={
        kometa
          ? t("Import from Kometa")
          : postersPlus
            ? t("Import from PostersPlus")
            : t("Import Ether preset")
      }
    >
      <div className="space-y-4 p-4">
        {postersPlus ? null : (
          <div className="space-y-2">
            <label htmlFor={fileID} className="text-sm font-medium">
              {kometa ? t("Choose a YAML file") : t("Choose a preset file")}
            </label>
            <Input
              id={fileID}
              type="file"
              accept={kometa ? ".yaml,.yml" : ".json"}
              disabled={busy}
              onChange={(event) => {
                setFile(event.currentTarget.files?.[0]);
                setReviewed(undefined);
                setError("");
              }}
            />
          </div>
        )}
        {!file ? (
          <div className="space-y-2">
            <label htmlFor={pasteID} className="text-sm font-medium">
              {kometa
                ? t("Or paste Kometa YAML")
                : postersPlus
                  ? t("Paste a PostersPlus poster or share link")
                  : t("Or paste an Ether preset")}
            </label>
            <Textarea
              id={pasteID}
              rows={postersPlus ? 5 : 9}
              value={paste}
              maxLength={256 * 1024}
              disabled={busy}
              onChange={(event) => {
                setPaste(event.target.value);
                setReviewed(undefined);
                setError("");
              }}
            />
          </div>
        ) : null}
        {kometa ? (
          <p className="text-sm text-fg-muted">
            {t("Remove passwords and API keys before importing.")}
          </p>
        ) : null}
        {postersPlus ? (
          <p className="text-sm text-fg-muted">
            {t("Ether reads the settings in the link. It never opens the link.")}
          </p>
        ) : null}
        {error ? (
          <p role="alert" className="text-sm text-danger">
            {error}
          </p>
        ) : null}
        {libraries.length > 0 ? (
          <div className="space-y-2">
            <label htmlFor={libraryID} className="text-sm font-medium">
              {t("Source library")}
            </label>
            <Select
              id={libraryID}
              sheetTitle={t("Source library")}
              value={source}
              onChange={(event) => setSource(event.currentTarget.value)}
            >
              {libraries.map((library, index) => (
                <option key={index} value={String(index)}>
                  {library.name}
                </option>
              ))}
              {reviewed?.report?.length ? (
                <option value="file">{t("Overlays outside libraries")}</option>
              ) : null}
            </Select>
          </div>
        ) : null}
        {result && showsReport ? (
          <div className="space-y-2 text-sm" role="status">
            {report.every((row) => row.status === "skipped") ? (
              <p>{t("No overlays could be added.")}</p>
            ) : null}
            {result.removed?.length ? (
              <p className="text-fg-muted">{t("Keys and title IDs in the link were left out.")}</p>
            ) : null}
            <ul className="divide-y divide-line">
              {report.map((row, index) => {
                const detail = overlayImportDetail(row.reason);
                return (
                  <li key={index} className="py-2">
                    <div className="flex items-start justify-between gap-3">
                      <span className="min-w-0 break-words font-medium">
                        {row.name || t("Overlay")}
                      </span>
                      <span className="shrink-0 text-fg-muted">
                        {row.status === "ready"
                          ? t("Ready")
                          : row.status === "adjusted"
                            ? t("Adjusted")
                            : t("Skipped")}
                      </span>
                    </div>
                    {detail ? <p className="mt-1 text-fg-muted">{detail}</p> : null}
                  </li>
                );
              })}
            </ul>
          </div>
        ) : null}
        <div className="flex gap-2">
          <Button
            variant="outline"
            disabled={busy || (!file && !paste.trim())}
            onClick={() => void review()}
          >
            {busy ? (postersPlus ? t("Reading link…") : t("Reading file…")) : t("Review import")}
          </Button>
          {result && (!showsReport || report.some((row) => row.status !== "skipped")) ? (
            <Button onClick={() => onApply(result)}>{t("Use design")}</Button>
          ) : null}
        </div>
      </div>
    </Drawer>
  );
}
