import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { AddAddonDrawer } from "../components/addons/AddAddonDrawer";
import { addonLinksShareOrigin } from "../components/addons/addons";
import { AddonSettingsPage } from "../pages/plugins/drawer/AddonSettings";

describe("Stremio settings", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("keeps approval with the configured address when the owner changes the link", async () => {
    const fetch = vi.fn(async (_input: RequestInfo | URL, _init?: RequestInit) =>
      Response.json({ error: "Link unavailable" }, { status: 400 }),
    );
    vi.stubGlobal("fetch", fetch);
    render(<AddAddonDrawer open onClose={vi.fn()} onAdded={vi.fn()} />);
    const input = await screen.findByLabelText("Install link");
    const access = screen.getByRole("switch", { name: "Allow local network address" });
    fireEvent.change(input, { target: { value: "http://addon.local/manifest.json" } });
    fireEvent.click(access);
    expect(access).toBeChecked();
    fireEvent.change(input, { target: { value: "http://second.local/manifest.json" } });
    expect(access).not.toBeChecked();
    fireEvent.click(screen.getByRole("button", { name: "Continue" }));
    await waitFor(() => expect(fetch).toHaveBeenCalledTimes(1));
    expect(JSON.parse(String(fetch.mock.calls[0]?.[1]?.body))).toEqual({
      url: "http://second.local/manifest.json",
      lan: false,
    });
  });

  it("waits for the owner before testing a link from the settings page", async () => {
    const tryLink = vi.fn(async () => ({ name: "Fixture", roles: [] }));
    render(
      <AddonSettingsPage
        open
        name="Fixture"
        host="addon.example"
        openPage={async () => "/ether/api/addon-relay/fixture/"}
        tryLink={tryLink}
        onUse={vi.fn()}
        onClose={vi.fn()}
      />,
    );
    const frame = (await screen.findByTitle("addon.example settings page")) as HTMLIFrameElement;
    const url = "https://addon.example/updated/manifest.json";
    fireEvent(
      window,
      new MessageEvent("message", {
        source: frame.contentWindow,
        data: { source: "ether-addon-relay", type: "link", url },
      }),
    );
    expect(tryLink).not.toHaveBeenCalled();
    fireEvent.click(await screen.findByRole("button", { name: "Use it" }));
    expect(tryLink).toHaveBeenCalledWith(url);
  });

  it("uses the scheme, hostname and effective port of the opened link", () => {
    const current = "stremio://addon.example/configure";
    expect(addonLinksShareOrigin(current, "https://addon.example:443/path/manifest.json")).toBe(
      true,
    );
    expect(addonLinksShareOrigin(current, "https://other.addon.example/manifest.json")).toBe(false);
    expect(addonLinksShareOrigin(current, "http://addon.example/manifest.json")).toBe(false);
    expect(addonLinksShareOrigin(current, "https://addon.example:8443/manifest.json")).toBe(false);
  });
});
