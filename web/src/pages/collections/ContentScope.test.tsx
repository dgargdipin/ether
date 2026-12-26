import { fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { ContentScopePicker } from "./ContentScope";

// Movies and TV Shows are catalogue libraries, so no chip stands for the
// "movie" or "show" scope.
vi.mock("../libraries/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../libraries/api")>();
  return {
    ...actual,
    librariesApi: {
      ...actual.librariesApi,
      list: async () => [
        { id: 1, name: "Movies", mediaType: "movie", source: "catalogue" },
        { id: 2, name: "TV Shows", mediaType: "show", source: "catalogue" },
      ],
    },
  };
});

describe("ContentScopePicker", () => {
  it("drops scopes that have no chip when a library is picked", async () => {
    const onChange = vi.fn();
    // The scope a streaming template starts with.
    render(
      <ContentScopePicker
        spec={{ id: "18", mediaType: "mixed", contentScope: ["movie", "show"] }}
        onChange={onChange}
      />,
    );
    fireEvent.click(await screen.findByRole("button", { name: "Movies" }));
    expect(onChange).toHaveBeenLastCalledWith({ contentScope: ["library:1"], mediaType: "movie" });
  });

  it("keeps a picked library when another is added", async () => {
    const onChange = vi.fn();
    render(
      <ContentScopePicker
        spec={{ id: "18", mediaType: "movie", contentScope: ["library:1"] }}
        onChange={onChange}
      />,
    );
    fireEvent.click(await screen.findByRole("button", { name: "TV Shows" }));
    expect(onChange).toHaveBeenLastCalledWith({
      contentScope: ["library:1", "library:2"],
      mediaType: "mixed",
    });
  });
});
