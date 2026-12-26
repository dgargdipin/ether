import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { calls } from "./harness";
import { renderAppWith } from "./routes";

const wait = { timeout: 4000 };

describe("MediUX integration setting", () => {
  it("is enabled by default, opens title artwork, and removes the provider tab while disabled", async () => {
    const { fake } = renderAppWith("/services", () => undefined);
    const card = await screen.findByRole("article", { name: "MediUX" }, wait);
    expect(
      within(card).getByText(
        "Community poster sets for movies, shows and seasons. No account needed.",
      ),
    ).toBeVisible();
    const toggle = within(card).getByRole("switch", { name: "MediUX enabled" });
    const open = within(card).getByRole("button", { name: "Choose artwork" });
    expect(toggle).toBeChecked();
    expect(within(card).getByText("On")).toBeVisible();
    expect(within(card).getByRole("button", { name: "Use for a whole library…" })).toBeVisible();

    open.focus();
    fireEvent.click(open);
    const drawer = await screen.findByRole("dialog", { name: "Title artwork" }, wait);
    expect(
      await within(drawer).findByRole("tab", { name: "MediUX Sets", selected: true }, wait),
    ).toBeVisible();
    fireEvent.click(within(drawer).getByRole("button", { name: "Close" }));
    await waitFor(() => expect(open).toHaveFocus(), wait);

    fireEvent.click(toggle);
    await waitFor(() => expect(toggle).not.toBeChecked(), wait);
    expect(calls(fake, "PUT", "/config/mediux")[0]?.body).toEqual({ disabled: true });
    expect(within(card).getByText("Off")).toBeVisible();
    expect(within(card).queryByRole("button", { name: "Choose artwork" })).toBeNull();
    expect(within(card).queryByRole("button", { name: "Use for a whole library…" })).toBeNull();
    expect(calls(fake, "GET", "/artwork/mediux/sets")).toHaveLength(0);
    fireEvent.click(toggle);
    await waitFor(() => expect(toggle).toBeChecked(), wait);
    expect(calls(fake, "PUT", "/config/mediux")[1]?.body).toEqual({ disabled: false });
  });

  it("does not request MediUX sets for a chosen title while the integration is off", async () => {
    const { fake } = renderAppWith("/metadata/artwork", (method, path) => {
      if (method === "GET" && path === "/config/mediux") {
        return { section: "mediux", value: { disabled: true } };
      }
    });
    fireEvent.click(await screen.findByRole("button", { name: "Artwork" }, wait));
    const drawer = await screen.findByRole("dialog", { name: "Title artwork" }, wait);
    expect(
      await within(drawer).findByRole("tab", { name: "TMDB", selected: true }, wait),
    ).toBeVisible();
    expect(within(drawer).queryByRole("tab", { name: "MediUX Sets" })).toBeNull();
    expect(calls(fake, "GET", "/artwork/mediux/sets")).toHaveLength(0);
    expect(calls(fake, "GET", "/artwork/mediux/applications")).toHaveLength(0);
  });

  it("reports installed artwork, rather than checked titles, after stopping a library job", async () => {
    const url = "/artwork/mediux/libraries";
    let phase = "applying";
    const job = () => ({
      id: "library-job",
      options: { libraryId: 0, type: "show" },
      phase,
      started: true,
      total: 172,
      done: 84,
      initiallyApplied: 49,
      samples: [],
    });
    renderAppWith("/services", (method, path) => {
      if (method === "GET" && path === url) {
        return { enabled: true, libraries: [], jobs: [job()] };
      }
      if (method === "GET" && path === `${url}/languages`) return { languages: [] };
      if (method === "POST" && path === `${url}/library-job`) {
        phase = "stopped";
        return job();
      }
    });
    const card = await screen.findByRole("article", { name: "MediUX" }, wait);
    fireEvent.click(within(card).getByRole("button", { name: "Use for a whole library…" }));
    const drawer = await screen.findByRole("dialog", { name: "MediUX for a whole library" }, wait);
    expect(await within(drawer).findByText("84 of 172 done", {}, wait)).toBeVisible();
    fireEvent.click(within(drawer).getByRole("button", { name: "Stop" }));
    expect(
      await within(drawer).findByText("Stopped. 49 of 172 titles have the new artwork.", {}, wait),
    ).toBeVisible();
  });
});
