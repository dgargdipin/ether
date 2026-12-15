import { Button, Input, Select, confirmDialog, toast } from "@braedonsaunders/appkit-ui";
import { useId, useState } from "react";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Field } from "../../components/fields";
import { Section } from "../../components/layout";
import { t } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { formatBytes } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import {
  releaseConsole,
  type SourceOverrideInput,
  type SourceOverridePreview,
} from "../../lib/releases";
import { TitlePicker } from "./TitlePicker";

async function torrentBytes(file: File): Promise<string> {
  if (file.size > 4 * 1024 * 1024) throw new Error(t("The torrent file exceeds 4 MiB."));
  const bytes = new Uint8Array(await file.arrayBuffer());
  let raw = "";
  for (let i = 0; i < bytes.length; i += 8192) {
    raw += String.fromCharCode(...bytes.subarray(i, i + 8192));
  }
  return btoa(raw);
}

export function SourceOverrides() {
  const id = useId();
  const saved = useAsync((signal) => releaseConsole.sourceOverrides(signal), []);
  const [target, setTarget] = useState<{ key: string; title: string }>();
  const [magnet, setMagnet] = useState("");
  const [torrent, setTorrent] = useState<File>();
  const [mode, setMode] = useState<SourceOverrideInput["mode"]>("prefer");
  const [preview, setPreview] = useState<SourceOverridePreview>();
  const [mappings, setMappings] = useState<Record<string, string>>({});
  const [editing, setEditing] = useState<string>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const clearPreview = () => {
    setPreview(undefined);
    setEditing(undefined);
    setMappings({});
    setError("");
  };
  const pick = (key: string, title: string) => {
    setTarget({ key, title });
    clearPreview();
  };
  const submit = async (save: boolean) => {
    if (!target || (!torrent && !magnet.trim())) return;
    setBusy(true);
    setError("");
    try {
      const input: SourceOverrideInput = {
        key: target.key,
        mode,
        ...(torrent ? { torrent: await torrentBytes(torrent) } : { magnet: magnet.trim() }),
        mappings:
          save && preview
            ? {
                ...Object.fromEntries(preview.mappings.map((row) => [row.key, row.path ?? ""])),
                ...mappings,
              }
            : mappings,
      };
      if (save) {
        await releaseConsole.saveSourceOverride(input);
        toast.success(t("Source override saved"));
        await saved.reload();
      } else {
        setPreview(await releaseConsole.previewSourceOverride(input));
      }
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };
  const remove = async (key: string, title: string) => {
    if (
      !(await confirmDialog({
        title: t("Remove the source override for {title}?", { title }),
        message: t("Ether will use any broader override or its usual release ranking."),
        confirmLabel: t("Remove"),
      }))
    )
      return;
    setBusy(true);
    try {
      await releaseConsole.removeSourceOverride(key);
      await saved.reload();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };
  const canSave =
    preview &&
    (preview.mappings.length
      ? preview.mappings.some((row) => mappings[row.key] ?? row.path)
      : preview.canSave);

  return (
    <>
      <Section title={t("Add or replace a source override")}>
        <fieldset className="space-y-4" disabled={busy}>
          <TitlePicker onPick={pick} onPickPack={pick} selectedKey={target?.key} />
          {target ? (
            <p className="text-sm font-medium">
              {t("Selected target: {title}", { title: target.title })}
            </p>
          ) : null}
          <Field label={t("Magnet link")} htmlFor={`${id}-magnet`}>
            <Input
              id={`${id}-magnet`}
              value={magnet}
              disabled={Boolean(torrent)}
              placeholder="magnet:?xt=urn:btih:…"
              onChange={(e) => {
                setMagnet(e.target.value);
                clearPreview();
              }}
            />
          </Field>
          <Field label={t("Or upload a .torrent file")} htmlFor={`${id}-torrent`}>
            <Input
              id={`${id}-torrent`}
              type="file"
              accept=".torrent,application/x-bittorrent"
              onChange={(e) => {
                setTorrent(e.target.files?.[0]);
                clearPreview();
              }}
            />
          </Field>
          <Field label={t("Playback behavior")} htmlFor={`${id}-mode`}>
            <Select
              id={`${id}-mode`}
              value={mode}
              onChange={(e) => setMode(e.target.value === "only" ? "only" : "prefer")}
            >
              <option value="prefer">{t("Prefer this source, then fall back")}</option>
              <option value="only">{t("Only use this source")}</option>
            </Select>
          </Field>
          {error ? (
            <p role="alert" className="text-sm text-fg-danger">
              {error}
            </p>
          ) : null}
          <div className="flex gap-2">
            <Button
              variant="outline"
              disabled={!target || (!torrent && !magnet.trim())}
              onClick={() => void submit(false)}
            >
              {t("Preview files")}
            </Button>
            <Button disabled={!canSave} onClick={() => void submit(true)}>
              {t("Save override")}
            </Button>
          </div>
          {preview ? (
            <div className="space-y-3">
              <p className="break-all text-sm font-medium">{preview.name}</p>
              {preview.notice ? <p className="text-sm text-fg-muted">{preview.notice}</p> : null}
              {preview.mappings.map((row) => {
                const selected = mappings[row.key] ?? row.path ?? "";
                const status =
                  row.status === "ambiguous" ? t("Ambiguous match") : t("No selected file");
                return (
                  <div key={row.key} className="space-y-1">
                    {editing === row.key ? (
                      <Field label={row.title} htmlFor={`${id}-${row.key}`}>
                        <Select
                          id={`${id}-${row.key}`}
                          value={selected}
                          onChange={(e) => {
                            setMappings({ ...mappings, [row.key]: e.target.value });
                            setEditing(undefined);
                          }}
                        >
                          <option value="">{status}</option>
                          {preview.files.map((file) => (
                            <option key={file.path} value={file.path}>
                              {file.path} · {formatBytes(file.size)}
                            </option>
                          ))}
                        </Select>
                      </Field>
                    ) : (
                      <div className="flex items-start justify-between gap-2 text-sm">
                        <div className="min-w-0">
                          <p>{row.title}</p>
                          <p className="break-all text-fg-muted">{selected || status}</p>
                        </div>
                        <Button
                          variant="ghost"
                          size="sm"
                          disabled={!preview.files.length}
                          onClick={() => setEditing(row.key)}
                        >
                          {t("Choose file")}
                        </Button>
                      </div>
                    )}
                  </div>
                );
              })}
            </div>
          ) : null}
        </fieldset>
      </Section>
      <Section title={t("Saved source overrides")}>
        {saved.error ? (
          <ErrorPanel error={saved.error} onRetry={() => void saved.reload()} />
        ) : !saved.data ? (
          <LoadingRows rows={2} />
        ) : saved.data.length === 0 ? (
          <p className="text-sm text-fg-muted">{t("No source overrides")}</p>
        ) : (
          <ul className="space-y-3">
            {saved.data.map((entry) => (
              <li key={entry.key} className="flex items-start justify-between gap-4">
                <div className="min-w-0 text-sm">
                  <p className="font-medium">{entry.title}</p>
                  <p className="break-all text-fg-muted">{entry.name}</p>
                  <p className="text-fg-muted">
                    {entry.mode === "only" ? t("Only use this source") : t("Prefer this source")}
                  </p>
                </div>
                <Button
                  variant="outline"
                  size="sm"
                  disabled={busy}
                  onClick={() => void remove(entry.key, entry.title)}
                >
                  {t("Remove")}
                </Button>
              </li>
            ))}
          </ul>
        )}
      </Section>
    </>
  );
}
