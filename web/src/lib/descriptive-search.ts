import { apiFetch } from "./api";
import type { CollectionSpec, TitleCard } from "./contract";

interface Description {
  state: "busy" | "pending" | "partial" | "ready" | "failed" | "unavailable";
  retryAfterSeconds: number;
  budgetMs: number;
  spec?: CollectionSpec | null;
  items: TitleCard[];
}

export async function pollDescription(
  path: string,
  signal: AbortSignal,
  publish: (description: Description) => void,
): Promise<Description> {
  const started = performance.now();
  for (;;) {
    const result = await apiFetch<Description>(path, { method: "POST", signal });
    if (result.state !== "busy" && result.state !== "pending" && result.state !== "partial") {
      return result;
    }
    // A job that has been admitted stays visible until the server settles it.
    // The advertised server budget also bounds retries when workers are full.
    if (result.state === "busy" && performance.now() - started >= result.budgetMs) {
      return { ...result, state: "failed" };
    }
    if (result.state === "partial") publish(result);
    await new Promise<void>((resolve, reject) => {
      const abort = () => {
        window.clearTimeout(timer);
        reject(signal.reason);
      };
      const timer = window.setTimeout(
        () => {
          signal.removeEventListener("abort", abort);
          resolve();
        },
        result.state === "busy" ? result.retryAfterSeconds * 1000 : 500,
      );
      if (signal.aborted) abort();
      else signal.addEventListener("abort", abort, { once: true });
    });
  }
}
