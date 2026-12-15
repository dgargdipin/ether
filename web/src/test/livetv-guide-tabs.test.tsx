import { Toaster } from "@braedonsaunders/appkit-ui";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, expect, it, vi } from "vitest";
import { createFakeServer } from "../mock/server";
import LiveTV from "../pages/livetv/LiveTV";
import { GuideTabsDrawer } from "../pages/livetv/SourceGroups";
import { ManageOwnerGroupsDrawer } from "../pages/livetv/OwnerGroupDrawer";
import { MAX_OWNER_GROUPS, type Source } from "../pages/livetv/model";
import { calls } from "./harness";

afterEach(() => {
  localStorage.clear();
  window.history.replaceState(null, "", "/");
  vi.unstubAllGlobals();
});

function renderChannels() {
  return render(
    <MemoryRouter initialEntries={["/livetv/channels"]}>
      <Routes>
        <Route path="/livetv/:tab?" element={<LiveTV />} />
      </Routes>
      <Toaster />
    </MemoryRouter>,
  );
}

async function openImport(user: ReturnType<typeof userEvent.setup>, count?: number) {
  await user.click(await screen.findByRole("button", { name: count ? `New ${count}` : "New" }));
  await user.click(
    screen.getByRole("button", {
      name: count ? `Import provider groups… ${count}` : "Import provider groups…",
    }),
  );
  return within(await screen.findByRole("dialog", { name: "Add as guide tabs" }));
}

it("selects a playlist's provider groups and submits one batch with auto-add", async () => {
  const fake = createFakeServer();
  vi.stubGlobal("fetch", fake.fetch);
  const user = userEvent.setup();
  renderChannels();
  await openImport(user);
  const getDrawer = () => within(screen.getByRole("dialog", { name: "Add as guide tabs" }));
  await user.click(getDrawer().getByRole("button", { name: "Playlist source" }));
  await user.click(await screen.findByRole("option", { name: "Demo Xtream panel" }));
  const drawer = getDrawer();
  const search = drawer.getByRole("searchbox", { name: "Find a group" });
  await user.type(search, "EVENTS |");
  await user.click(drawer.getByRole("button", { name: "Select all" }));
  expect(drawer.getByText("2 selected")).toBeVisible();
  await user.click(
    drawer.getByRole("checkbox", { name: "Also add groups this playlist adds later" }),
  );
  await user.click(drawer.getByRole("button", { name: "Add as guide tabs" }));

  await waitFor(() => {
    expect(calls(fake, "POST", "/livetv/groups/guide-tabs").map((call) => call.body)).toEqual([
      { sourceId: "demo-xtream", names: ["EVENTS | PPV", "EVENTS | Live Sports"], autoAdd: true },
    ]);
  });
  expect(await screen.findByText("2 added · 0 skipped")).toBeInTheDocument();

  await openImport(user);
  await user.click(getDrawer().getByRole("button", { name: "Playlist source" }));
  await user.click(await screen.findByRole("option", { name: "Demo Xtream panel" }));
  const reopened = getDrawer();
  expect(reopened.getAllByText("Already added")).toHaveLength(2);
  expect(
    reopened.getByRole("checkbox", { name: "Also add groups this playlist adds later" }),
  ).toBeChecked();
});

it("puts discoveries first and remembers dismissal for just that playlist across reloads", async () => {
  window.history.replaceState(null, "", "/?guideTabsFixture=1");
  const fake = createFakeServer();
  vi.stubGlobal("fetch", fake.fetch);
  await fake.fetch("/ether/api/livetv/sources/demo-xtream/refresh", { method: "POST" });
  const user = userEvent.setup();
  const firstView = renderChannels();
  expect(screen.queryByRole("button", { name: "Add as guide tabs" })).not.toBeInTheDocument();
  const drawer = await openImport(user, 3);
  expect(drawer.getByRole("button", { name: "Playlist source" })).toHaveTextContent(
    "Demo Xtream panel",
  );
  const rows = within(drawer.getByRole("list", { name: "Provider groups" }));
  expect(
    rows
      .getAllByRole("listitem")
      .slice(0, 3)
      .map((row) => row.textContent),
  ).toEqual([
    expect.stringContaining("Live Concerts"),
    expect.stringContaining("Seasonal Sports"),
    expect.stringContaining("Regional Spotlight"),
  ]);
  await user.click(rows.getByRole("checkbox", { name: /Live Concerts/ }));
  await user.click(drawer.getByRole("button", { name: "Don't add these" }));
  expect(drawer.queryByRole("button", { name: "Don't add these" })).not.toBeInTheDocument();
  expect(rows.getByRole("checkbox", { name: /Live Concerts/ })).not.toBeChecked();
  expect(calls(fake, "POST", "/livetv/groups/guide-tabs")).toHaveLength(0);
  expect(screen.getByRole("button", { name: "New" })).toBeInTheDocument();

  firstView.unmount();
  const secondView = renderChannels();
  const reopened = await openImport(user);
  await user.click(reopened.getByRole("button", { name: "Playlist source" }));
  await user.click(await screen.findByRole("option", { name: "Demo Xtream panel" }));
  expect(reopened.queryByRole("button", { name: "Don't add these" })).not.toBeInTheDocument();

  await fake.fetch("/ether/api/livetv/sources/regional-epg/refresh", { method: "POST" });
  // Remount against the refreshed mock, preserving the browser's dismissal.
  secondView.unmount();
  renderChannels();
  const refreshed = await openImport(user, 3);
  expect(refreshed.getByRole("button", { name: "Playlist source" })).toHaveTextContent(
    "Regional IPTV playlist",
  );
  expect(refreshed.getByRole("checkbox", { name: /Live Concerts.*New/ })).toBeInTheDocument();
  expect(refreshed.getByRole("button", { name: "Don't add these" })).toBeVisible();
});

it("blocks the whole selection when it exceeds the owner group cap", async () => {
  const user = userEvent.setup();
  const source: Source = {
    id: "feed",
    name: "Summer playlist",
    updatedAt: "",
    groups: [
      { name: "News", channels: 10 },
      { name: "Sports", channels: 20 },
      { name: "Kids", channels: 2 },
    ],
  };
  const onAdd = vi.fn().mockResolvedValue(true);
  render(
    <GuideTabsDrawer
      source={source}
      sources={[source]}
      linked={new Set(["news"])}
      newGroups={new Set()}
      onDismiss={vi.fn()}
      ownerGroupCount={MAX_OWNER_GROUPS - 1}
      busy={false}
      onSource={vi.fn()}
      onClose={vi.fn()}
      onAdd={onAdd}
    />,
  );
  await user.click(screen.getByRole("button", { name: "Select all" }));
  expect(screen.getByRole("status")).toHaveTextContent("Space for 1 more");
  expect(screen.getByRole("button", { name: "Add as guide tabs" })).toBeDisabled();
  expect(onAdd).not.toHaveBeenCalled();
  await user.click(screen.getByRole("checkbox", { name: /Kids/ }));
  await user.click(screen.getByRole("button", { name: "Add as guide tabs" }));
  expect(onAdd).toHaveBeenCalledWith({
    sourceId: "feed",
    names: ["News", "Sports"],
    autoAdd: undefined,
  });
});

it("moves multiple owner groups together with one bulk action", async () => {
  const user = userEvent.setup();
  const onApply = vi.fn().mockResolvedValue(true);
  render(
    <ManageOwnerGroupsDrawer
      groups={[
        { id: "one", name: "News", groups: [] },
        { id: "two", name: "Sports", groups: [] },
      ]}
      busy={false}
      onClose={vi.fn()}
      onApply={onApply}
    />,
  );
  await user.click(screen.getByRole("button", { name: "Select all" }));
  await user.click(screen.getByRole("button", { name: "Move to bottom" }));
  expect(onApply).toHaveBeenCalledExactlyOnceWith({
    ids: ["one", "two"],
    action: "bottom",
    app: undefined,
  });
});
