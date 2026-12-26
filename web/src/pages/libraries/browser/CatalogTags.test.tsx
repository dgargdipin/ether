import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { useState } from "react";
import { CatalogTags, EditCatalogTags, useCatalogTags } from "./CatalogTags";
import { apiFetch } from "../../../lib/api";
vi.mock("../../../lib/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../../lib/api")>()),
  apiFetch: vi.fn(),
}));

function TagsEditor() {
  const titleKey = "1000000000000007";
  const state = useCatalogTags(titleKey);
  const [open, setOpen] = useState(false);
  return (
    <>
      <button onClick={() => setOpen(true)}>Edit tags</button>
      <CatalogTags state={state} />
      {open && state.data ? (
        <EditCatalogTags
          titleKey={titleKey}
          tags={state.data.tags}
          onSaved={state.reload}
          onClose={() => setOpen(false)}
        />
      ) : null}
    </>
  );
}

describe("catalogue owner tags", () => {
  it("edits a bounded annotation list without changing provider keywords", async () => {
    let tags = ["favourites"];
    vi.mocked(apiFetch).mockImplementation(async (_path, options) => {
      if (options?.method === "PUT") tags = JSON.parse(options.body as string).tags;
      return { tags } as never;
    });
    render(<TagsEditor />);
    await screen.findByText("favourites");
    fireEvent.click(screen.getByRole("button", { name: "Edit tags" }));
    fireEvent.change(screen.getByRole("textbox", { name: "Tags" }), {
      target: { value: "Friday, family, Friday" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(tags).toEqual(["Friday", "family"]));
    expect(await screen.findByText("Friday")).toBeInTheDocument();
  });
});
