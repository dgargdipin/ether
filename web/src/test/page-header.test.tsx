import { act, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";
import { PageHeader, PageSections, PageSectionsProvider } from "../components/PageHeader";

const TABS = ["One", "Two", "Three", "Four"].map((label) => ({ key: label.toLowerCase(), label }));

/** jsdom has no layout: every measured box is 100 px wide and the row is `row` px. */
function layout(row: number) {
  vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(row);
  vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockReturnValue({
    width: 100,
  } as DOMRect);
}

afterEach(() => vi.restoreAllMocks());

function show(active: string, onSelect = vi.fn(), onSection = vi.fn(), sectionLabel = "List") {
  render(
    <PageSectionsProvider>
      <PageHeader
        title="Page"
        tabs={{ tabs: TABS, active, onSelect, ariaLabel: "Page sections" }}
        status={[{ id: "four", level: "error", summary: "Broken" }]}
      />
      {active === "two" ? (
        <PageSections
          ariaLabel="Two sections"
          active="list"
          tabs={[
            { key: "list", label: sectionLabel },
            { key: "settings", label: "Settings" },
          ]}
          onSelect={onSection}
          actions={<button type="button">New</button>}
        />
      ) : null}
    </PageSectionsProvider>,
  );
  return { onSelect, onSection };
}
const names = () => screen.getAllByRole("tab").map((tab) => tab.textContent);

it("keeps tabs in order and puts the ones that do not fit under More, with their trouble", async () => {
  layout(450);
  const { onSelect } = show("one");
  expect(names()).toEqual(["One", "Two"]);
  const more = screen.getByRole("button", { name: /^More / });
  await userEvent.click(more);
  const menu = screen.getByRole("menu", { name: "Page sections" });
  expect(within(menu).getAllByRole("menuitemradio")).toHaveLength(2);
  await userEvent.click(within(menu).getByRole("menuitemradio", { name: /^Four / }));
  expect(onSelect).toHaveBeenCalledWith("four");
});

it("turns the open tab into the whole list when nothing else fits", async () => {
  layout(250);
  const { onSelect } = show("three");
  expect(names()).toEqual(["Three"]);
  await userEvent.click(screen.getByRole("tab", { name: "Three", selected: true }));
  const rows = screen.getAllByRole("menuitemradio");
  expect(rows).toHaveLength(4);
  expect(rows[2]).toBeChecked();
  await userEvent.click(rows[0]!);
  expect(onSelect).toHaveBeenCalledWith("one");
});

it("opens a tab's own tabs from the keyboard and gives focus back", async () => {
  const { onSection } = show("two");
  expect(screen.getByRole("button", { name: "New" })).toBeInTheDocument();
  const tab = screen.getByRole("tab", { name: "Two · List", selected: true });
  act(() => tab.focus());
  await userEvent.keyboard("{Enter}");
  expect(screen.getByRole("menuitemradio", { name: "List" })).toHaveFocus();
  await userEvent.keyboard("{Escape}");
  expect(tab).toHaveFocus();
  await userEvent.keyboard("{Enter}{ArrowDown}{Enter}");
  expect(onSection).toHaveBeenCalledWith("settings");
  expect(tab).toHaveFocus();
});

it("shows a shared tab and section label once while keeping the section menu", async () => {
  const { onSection } = show("two", vi.fn(), vi.fn(), "Two");
  const tab = screen.getByRole("tab", { name: "Two", selected: true });
  await userEvent.click(tab);
  const menu = screen.getByRole("menu", { name: "Two sections" });
  expect(within(menu).getByRole("menuitemradio", { name: "Two" })).toBeChecked();
  await userEvent.click(within(menu).getByRole("menuitemradio", { name: "Settings" }));
  expect(onSection).toHaveBeenCalledWith("settings");
});
