import { act, renderHook, waitFor } from "@testing-library/react";
import { describe, it, expect, vi } from "vitest";
import { useCatalogAISearch } from "./useCatalogAISearch";

const draft = {
  name: "Rainy night films",
  mediaType: "movie",
  sources: [{ kind: "catalog" }],
  rules: [],
  match: "all",
  sort: "rating",
  limit: 50,
};
const items = [{ key: "1", title: "Amélie", type: "movie" }];
const path = (query: string) =>
  `/catalog/browse?describe=1&type=movie&q=${encodeURIComponent(query)}`;

describe("catalogue AI collection flow", () => {
  it("reads the finished description, preserving the prompt rather than generating chips", async () => {
    const fetch = vi.fn(async (url: string, _init?: RequestInit) => {
      if (url.endsWith("/agent/status")) return new Response(JSON.stringify({ enabled: true }));
      if (url.includes("/catalog/browse?"))
        return Response.json({ state: "ready", spec: draft, items });
      throw new Error("unexpected route " + url);
    });
    vi.stubGlobal("fetch", fetch);
    const { result } = renderHook(() =>
      useCatalogAISearch(
        "query-1",
        "cute whimsical rainy girls night in",
        path("cute whimsical rainy girls night in"),
      ),
    );
    await waitFor(() => expect(result.current.enabled).toBe(true));
    await act(() => result.current.start());
    expect(result.current.result).toMatchObject({
      busy: false,
      error: false,
      query: "cute whimsical rainy girls night in",
      spec: { name: draft.name },
      items: [{ title: "Amélie" }],
    });
    expect(
      fetch.mock.calls.some(([url]) => url.endsWith(path("cute whimsical rainy girls night in"))),
    ).toBe(true);
    expect(fetch.mock.calls.some(([url]) => url.includes("/catalog/interpret"))).toBe(false);
    expect(fetch.mock.calls.some(([url]) => url.includes("/collections/preview"))).toBe(false);
  });
  it("cancels the previous request and refuses late drafts after the query changes", async () => {
    let cancelled = false;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.endsWith("/agent/status")) return new Response(JSON.stringify({ enabled: true }));
        if (url.includes("/catalog/browse?"))
          return new Promise<Response>((_resolve, reject) =>
            init!.signal!.addEventListener("abort", () => {
              cancelled = true;
              reject(new DOMException("Aborted", "AbortError"));
            }),
          );
        throw new Error("unexpected route");
      }),
    );
    const { result, rerender } = renderHook(
      ({ query }) => useCatalogAISearch(query, query, path(query)),
      { initialProps: { query: "old search" } },
    );
    await waitFor(() => expect(result.current.enabled).toBe(true));
    act(() => {
      void result.current.start();
    });
    expect(result.current.result?.busy).toBe(true);
    rerender({ query: "new search" });
    await waitFor(() => expect(cancelled).toBe(true));
    expect(result.current.result).toBeNull();
  });
});
