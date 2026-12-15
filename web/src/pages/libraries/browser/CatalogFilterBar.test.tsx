import { act, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, useNavigate, useSearchParams, type NavigateOptions } from "react-router-dom";
import { describe, it, expect, vi } from "vitest";
import { CatalogFilterBar } from "./CatalogFilterBar";
import { readQuery } from "./catalogQuery";
describe("catalogue filter URL transactions", () => {
  it("retains a just-applied chip when group matching changes before the router commits", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(
        async () =>
          new Response(JSON.stringify({ values: [], pending: false }), {
            headers: { "Content-Type": "application/json" },
          }),
      ),
    );
    const initial = new URLSearchParams({
      filters: JSON.stringify({
        mode: "and",
        chips: [{ field: "genre", op: "is", value: "Thriller", group: 1 }],
      }),
      viewer: "7",
      sort: "rating",
    });
    const changes: URLSearchParams[] = [];
    // Intentionally hold parent props constant to model the router's transition
    // delay: both interactions must merge into the most recently requested URL.
    render(
      <MemoryRouter>
        <CatalogFilterBar params={initial} viewers={[]} onChange={(p) => changes.push(p)} />
      </MemoryRouter>,
    );
    fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    fireEvent.click(screen.getByRole("button", { name: "Genre" }));
    fireEvent.change(screen.getByLabelText("Value"), { target: { value: "Comedy" } });
    fireEvent.click(screen.getByRole("button", { name: "Group" }));
    fireEvent.click(await screen.findByRole("option", { name: "1" }));
    fireEvent.click(screen.getByRole("button", { name: "Apply" }));
    fireEvent.click(screen.getByRole("button", { name: "Match within groups" }));
    fireEvent.click(await screen.findByRole("option", { name: "Any in each group" }));
    const final = changes.at(-1)!;
    expect(readQuery(final.get("filters"))).toMatchObject({
      groupMode: "or",
      chips: [{ value: "Thriller" }, { value: "Comedy" }],
    });
    expect(final.get("viewer")).toBe("7");
    expect(final.get("sort")).toBe("rating");
    fireEvent.change(screen.getByLabelText("Find a title"), { target: { value: "Seven" } });
    expect(readQuery(changes.at(-1)!.get("filters")).chips).toHaveLength(2);
  });
});

describe("AI search action", () => {
  it("passes the original query to the search flow without adding filter chips", () => {
    const search = vi.fn();
    const change = vi.fn();
    render(
      <MemoryRouter>
        <CatalogFilterBar
          params={new URLSearchParams({ q: "cute whimsical rainy girls night in" })}
          viewers={[]}
          onChange={change}
          aiEnabled
          onAISearch={search}
        />
      </MemoryRouter>,
    );
    fireEvent.click(screen.getByRole("button", { name: "Search with AI" }));
    expect(search).toHaveBeenCalledWith("cute whimsical rainy girls night in");
    expect(change).not.toHaveBeenCalled();
    expect(screen.queryByRole("button", { name: "Edit Genre filter" })).not.toBeInTheDocument();
  });
  it("does not offer AI without a configured model", () => {
    render(
      <MemoryRouter>
        <CatalogFilterBar
          params={new URLSearchParams({ q: "Seven" })}
          viewers={[]}
          onChange={() => {}}
        />
      </MemoryRouter>,
    );
    expect(screen.queryByRole("button", { name: "Search with AI" })).not.toBeInTheDocument();
  });
});

it("keeps newer typed text through a delayed URL commit and restores browser history", () => {
  const writes: { params: URLSearchParams; options?: NavigateOptions }[] = [];
  let commit!: (index: number) => void;
  let go!: (delta: number) => void;
  function Toolbar() {
    const [params, setParams] = useSearchParams();
    const navigate = useNavigate();
    commit = (index) => {
      const write = writes[index]!;
      setParams(write.params, write.options);
    };
    go = (delta) => navigate(delta);
    return (
      <CatalogFilterBar
        params={params}
        viewers={[]}
        onChange={(params, options) => writes.push({ params, options })}
      />
    );
  }
  render(
    <MemoryRouter initialEntries={["/library?q=previous", "/library?page=2&sort=title"]}>
      <Toolbar />
    </MemoryRouter>,
  );
  const input = screen.getByRole("textbox", { name: "Find a title" });
  fireEvent.change(input, { target: { value: "h" } });
  fireEvent.change(input, { target: { value: "ha" } });
  act(() => commit(0));
  expect(input).toHaveValue("ha");
  fireEvent.change(input, { target: { value: "harbor" } });
  expect(writes[2]!.params.toString()).toBe("sort=title&q=harbor");
  act(() => commit(2));
  expect(input).toHaveValue("harbor");
  fireEvent.change(input, { target: { value: "harbors" } });
  act(() => go(-1));
  expect(input).toHaveValue("previous");
  act(() => go(1));
  expect(input).toHaveValue("harbor");
  fireEvent.click(screen.getByRole("button", { name: "Clear search" }));
  expect(input).toHaveValue("");
  expect(writes[4]!.params.has("q")).toBe(false);
  act(() => commit(4));
  expect(input).toHaveValue("");
});
