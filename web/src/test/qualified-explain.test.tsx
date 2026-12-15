import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { SettingAnchor } from "../components/SettingFocus";
import { SettingsViewProvider } from "../components/layout";
import { differsFromDefault, configPaths } from "../lib/changed-settings";
import { explainEntry, explainId, registerExplainForTest, splitExplainId } from "../lib/explain";
import { tierOf } from "../lib/setting-tiers";
import { settingsIndex } from "../lib/settings-index";
import { resetSettingsView, setShowAll } from "../lib/settings-view";

let undo: () => void = () => {};

beforeEach(() => {
  undo = registerExplainForTest({
    "zz-reused": { label: "Bare", summary: "bare", tier: "essential", config: "cache.a" },
    "plex/zz-reused": { label: "Plex one", summary: "plex", tier: "expert", config: "plex.a" },
  });
});
afterEach(() => undo());

describe("qualified explain entries", () => {
  it("resolves the qualified entry first, then the bare key", () => {
    expect(explainId("zz-reused", "plex")).toBe("plex/zz-reused");
    expect(explainId("zz-reused", "server")).toBe("zz-reused");
    expect(explainId("zz-reused")).toBe("zz-reused");
    expect(explainEntry("zz-reused", "plex")?.label).toBe("Plex one");
    expect(explainEntry("zz-reused", "server")?.label).toBe("Bare");
    expect(explainEntry("zz-reused")?.label).toBe("Bare");
    expect(explainEntry("plex/zz-reused")?.label).toBe("Plex one");
    expect(splitExplainId("plex/zz-reused")).toEqual({ scope: "plex", key: "zz-reused" });
    expect(splitExplainId("zz-reused")).toEqual({ key: "zz-reused" });
  });

  it("uses the qualified tier and config paths", () => {
    expect(tierOf("zz-reused", "plex")).toBe("expert");
    expect(tierOf("zz-reused", "server")).toBe("essential");
    expect(tierOf("zz-reused")).toBe("essential");
    expect(configPaths("zz-reused", "plex")).toEqual(["plex.a"]);
    expect(configPaths("zz-reused", "server")).toEqual(["cache.a"]);
    const config = { plex: { a: 1 }, cache: { a: 0 } };
    expect(differsFromDefault("zz-reused", config, {}, "plex")).toBe(true);
    expect(differsFromDefault("zz-reused", config, {}, "server")).toBe(false);
  });

  it("hides a row by its qualified tier only in that scope", () => {
    setShowAll(false);
    resetSettingsView();
    render(
      <MemoryRouter>
        <SettingsViewProvider>
          <SettingAnchor id="zz-reused" scope="plex">
            <p>in plex</p>
          </SettingAnchor>
          <SettingAnchor id="zz-reused" scope="server">
            <p>in server</p>
          </SettingAnchor>
        </SettingsViewProvider>
      </MemoryRouter>,
    );
    expect(screen.queryByText("in plex")).toBeNull();
    expect(screen.getByText("in server")).toBeInTheDocument();
    expect(document.querySelector('[data-setting="zz-reused"]')).not.toBeNull();
  });

  it("gives the schema-driven index hits a scope", () => {
    const hits = settingsIndex();
    expect(hits.find((h) => h.key === "publicHost")?.scope).toBe("plex");
    expect(hits.find((h) => h.key === "trustedProxyCIDRs")?.scope).toBe("server");
  });
});
