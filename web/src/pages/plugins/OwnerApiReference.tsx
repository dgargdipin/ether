import { Button } from "@braedonsaunders/appkit-ui";
import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import { useAsync, type AsyncState } from "../../lib/hooks";

interface Operation {
  parameters?: { name: string; in: string; schema: { const?: string } }[];
  responses: Record<string, { description: string }>;
}

interface OpenAPI {
  openapi: string;
  paths: Record<string, Record<string, Operation>>;
}

export function useOwnerApiSpec(enabled: boolean) {
  return useAsync<OpenAPI | undefined>(
    (signal) =>
      enabled ? apiFetch<OpenAPI>("/openapi.json", { signal }) : Promise.resolve(undefined),
    [enabled],
  );
}

function downloadSpec(spec: OpenAPI) {
  const blob = new Blob([JSON.stringify(spec, null, 2)], { type: "application/json" });
  const url = URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = "ether-openapi.json";
  link.click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

export function DownloadOpenAPIFile({ spec }: { spec: OpenAPI | undefined }) {
  return (
    <Button
      size="sm"
      variant="outline"
      className="shrink-0"
      disabled={!spec}
      onClick={() => spec && downloadSpec(spec)}
    >
      {t("Download OpenAPI file")}
    </Button>
  );
}

export default function OwnerApiReference({
  query,
  spec,
}: {
  query: string;
  spec: AsyncState<OpenAPI | undefined>;
}) {
  const terms = query.toLowerCase().trim().split(/\s+/).filter(Boolean);
  const entries = Object.entries(spec.data?.paths ?? {}).flatMap(([path, methods]) =>
    Object.entries(methods)
      .filter(([method]) => terms.every((term) => `${method} ${path}`.toLowerCase().includes(term)))
      .map(([method, operation]) => ({ method: method.toUpperCase(), path, operation })),
  );
  return (
    <>
      {spec.loading ? <p role="status">{t("Loading…")}</p> : null}
      {spec.error ? (
        <div role="alert" className="flex items-center gap-3">
          <p>{t("Could not load the API docs.")}</p>
          <Button size="sm" variant="outline" onClick={() => void spec.reload()}>
            {t("Retry")}
          </Button>
        </div>
      ) : null}
      {spec.data && !entries.length ? <p>{t("No results")}</p> : null}
      {entries.length ? (
        <div className="divide-y divide-border rounded-xl border border-border">
          {entries.map(({ method, path, operation }) => (
            <details key={`${method} ${path}`} className="px-4 py-3">
              <summary className="cursor-pointer break-all text-sm">
                <span className="mr-3 inline-block min-w-14 font-mono text-xs font-semibold text-accent">
                  {method}
                </span>
                <code>{path}</code>
              </summary>
              <pre className="mt-3">
                <code>{JSON.stringify(operation, null, 2)}</code>
              </pre>
            </details>
          ))}
        </div>
      ) : null}
    </>
  );
}
