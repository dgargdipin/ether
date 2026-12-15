import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { it, expect, vi } from "vitest";
import { ViewerImports } from "../pages/viewers/ViewerImports";

it("previews CSV data for the current viewer and clears the review when switching profiles", async () => {
  const calls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      calls.push(url);
      return new Response(
        JSON.stringify(
          url.endsWith("/plex-servers") ? [] : { id: "plan", items: [], lists: [], warnings: [] },
        ),
      );
    }),
  );

  const { rerender } = render(<ViewerImports viewer={7} username="Sam" />);
  const preview = () =>
    fireEvent.change(screen.getByLabelText("Preview a CSV import"), {
      target: { files: [new File(["title\nExample"], "history.csv", { type: "text/csv" })] },
    });
  preview();
  expect(await screen.findByRole("region", { name: "Review import" })).toBeInTheDocument();
  expect(calls.some((url) => url.includes("/migration/csv/preview?viewer=7&"))).toBe(true);
  rerender(<ViewerImports viewer={12} username="Alex" />);
  expect(screen.queryByRole("region", { name: "Review import" })).toBeNull();
  preview();
  await waitFor(() =>
    expect(calls.some((url) => url.includes("/migration/csv/preview?viewer=12&"))).toBe(true),
  );
  expect(calls.some((url) => url.endsWith("/users"))).toBe(false);
});
