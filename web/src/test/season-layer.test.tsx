import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { useState } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { SeasonLayer } from "../components/SeasonLayer";
import { SchemaField, type FieldDef } from "../pages/settings/SchemaForm";
import { schemaToFieldGroups } from "../pages/plugins/types";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 4000 };

afterEach(() => {
  vi.unstubAllGlobals();
  localStorage.clear();
  document.head.querySelectorAll("style[data-ether-season]").forEach((n) => n.remove());
});

function stubSeason(season: unknown) {
  const fetchMock = vi.fn(async () => new Response(JSON.stringify({ season }), { status: 200 }));
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

describe("SeasonLayer", () => {
  it("draws the viewer's season on the portal with the plugin CSS", async () => {
    const fetchMock = stubSeason({
      pluginId: "community.october.halloween",
      id: "christmas",
      name: "Christmas",
      accent: "#e3424f",
      css: ".ether-season::before{content:'';}",
      key: "k1",
    });
    const { container } = render(<SeasonLayer portalToken="viewer-token" />);
    await waitFor(() => expect(container.querySelector(".ether-season")).not.toBeNull(), WAIT);
    const [url, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe("/ether/api/me/season");
    expect((init.headers as Record<string, string>).Authorization).toBe("Bearer viewer-token");
    const layer = container.querySelector(".ether-season") as HTMLElement;
    expect(layer.getAttribute("aria-hidden")).toBe("true");
    expect(layer.dataset.season).toBe("christmas");
    expect(layer.style.getPropertyValue("--season-accent")).toBe("#e3424f");
    const style = container.querySelector("style[data-ether-season]")!.textContent!;
    expect(style).toContain("pointer-events:none");
    expect(style).toContain("prefers-reduced-motion");
    expect(style).toContain(".ether-season::before{content:'';}");
    expect(style.indexOf(".ether-season::before{content:'';}")).toBeLessThan(
      style.indexOf("pointer-events:none!important"),
    );
  });

  it("draws nothing without a season or without a token", async () => {
    stubSeason(null);
    const { container } = render(<SeasonLayer portalToken="viewer-token" />);
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20));
    });
    expect(container.querySelector(".ether-season")).toBeNull();
    const fetchMock = stubSeason({ id: "x", name: "x", css: "a{}", key: "k" });
    render(<SeasonLayer portalToken="" />);
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20));
    });
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("makes no season requests and adds no DOM on the console when no seasons plugin is installed", async () => {
    const { fake, container } = renderApp("/");
    await screen.findByRole("link", { name: "Server health: All healthy" }, WAIT);
    expect(calls(fake, "GET", "/season")).toHaveLength(0);
    expect(container.querySelector(".ether-season")).toBeNull();
    expect(document.querySelector("style[data-ether-season]")).toBeNull();
  });

  it("hides while a video plays", async () => {
    stubSeason({ id: "halloween", name: "Halloween", css: "a{}", key: "k2" });
    const { container } = render(
      <>
        <SeasonLayer portalToken="t" />
        <video data-testid="v" />
      </>,
    );
    await waitFor(() => expect(container.querySelector(".ether-season")).not.toBeNull(), WAIT);
    const video = screen.getByTestId("v") as HTMLVideoElement;
    Object.defineProperty(video, "paused", { value: false, configurable: true });
    fireEvent(video, new Event("play"));
    await waitFor(
      () =>
        expect(container.querySelector(".ether-season")!.hasAttribute("data-playing")).toBe(true),
      WAIT,
    );
  });
});

describe("plugin setting kinds", () => {
  function Harness({ def, initial }: { def: FieldDef; initial: unknown }) {
    const [value, setValue] = useState<unknown>(initial);
    return (
      <>
        <SchemaField def={def} value={value} onChange={setValue} path={def.key} />
        <output data-testid="value">{JSON.stringify(value)}</output>
      </>
    );
  }

  it("maps textarea, color and rows from a plugin schema", () => {
    const groups = schemaToFieldGroups(
      {
        groups: [
          {
            id: "g",
            title: "Looks",
            fields: [
              { key: "css", kind: "textarea", label: "CSS", code: true, lines: 6 },
              { key: "accent", kind: "color", label: "Colour" },
              {
                key: "birthdays",
                kind: "rows",
                label: "Birthdays",
                addLabel: "Add a birthday",
                columns: [
                  { key: "name", kind: "text", label: "Name" },
                  { key: "date", kind: "text", label: "Date" },
                ],
              },
            ],
          },
        ],
      },
      {},
      {},
      null,
    );
    const kinds = groups[0]!.fields.map((f) => f.kind);
    expect(kinds).toEqual(["textarea", "color", "rows"]);
    const rows = groups[0]!.fields[2] as Extract<FieldDef, { kind: "rows" }>;
    expect(rows.columns.map((c) => c.key)).toEqual(["name", "date"]);
    expect(rows.addLabel).toBe("Add a birthday");
  });

  it("adds, names, folds and removes rows", async () => {
    const def: FieldDef = {
      key: "birthdays",
      label: "Birthdays",
      kind: "rows",
      addLabel: "Add a birthday",
      columns: [
        { key: "name", label: "Name", kind: "text" },
        { key: "date", label: "Date", kind: "text" },
      ],
    };
    render(<Harness def={def} initial={[{ name: "Esmail EL BoB", date: "04-10" }]} />);
    // A saved, named row starts folded to its name.
    const first = screen.getByRole("group", { name: "Esmail EL BoB" });
    expect(first.querySelector("input")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Esmail EL BoB" }));
    expect(first.querySelectorAll("input")).toHaveLength(2);

    fireEvent.click(screen.getByRole("button", { name: "Add a birthday" }));
    const second = screen.getByRole("group", { name: "Birthdays 2" });
    fireEvent.change(second.querySelector("input")!, { target: { value: "Ether" } });
    await waitFor(() =>
      expect(JSON.parse(screen.getByTestId("value").textContent!)).toEqual([
        { name: "Esmail EL BoB", date: "04-10" },
        { name: "Ether" },
      ]),
    );

    fireEvent.click(screen.getByRole("button", { name: "Remove Esmail EL BoB" }));
    expect(JSON.parse(screen.getByTestId("value").textContent!)).toEqual([{ name: "Ether" }]);
  });

  it("edits a colour by picker or hex code", () => {
    const { container } = render(
      <Harness def={{ key: "accent", label: "Colour", kind: "color" }} initial="#e3424f" />,
    );
    fireEvent.change(container.querySelector('input[type="color"]')!, {
      target: { value: "#00ff00" },
    });
    expect(screen.getByTestId("value").textContent).toBe('"#00ff00"');
    fireEvent.change(screen.getByLabelText("Colour hex code"), { target: { value: "#123abc" } });
    expect(screen.getByTestId("value").textContent).toBe('"#123abc"');
  });

  it("edits CSS in a code box", () => {
    render(
      <Harness
        def={{ key: "css", label: "CSS", kind: "textarea", code: true }}
        initial=".ether-season::before{}"
      />,
    );
    const box = screen.getByRole("textbox", { name: "CSS" });
    expect(box.getAttribute("spellcheck")).toBe("false");
    fireEvent.change(box, { target: { value: "a{}" } });
    expect(screen.getByTestId("value").textContent).toBe('"a{}"');
  });
});
