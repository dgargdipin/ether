import { act, render, screen } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import { api } from "../lib/api";
import type { PluginDetail } from "../pages/plugins/types";
import { PluginConnections } from "./ProxyRules";

const detail: PluginDetail = {
  id: "hosted-source",
  name: "Hosted source",
  version: "1.0.0",
  enabled: true,
  verified: true,
  shadow: false,
  autoUpdate: false,
  health: "ok",
  installedAt: 0,
  manifest: { id: "hosted-source", name: "Hosted source", version: "1.0.0" },
  permissions: {
    lines: ["Connects to addresses you approve"],
    declared: { network: ["operator"] },
    grants: {},
    needsViewers: false,
    needsFolders: false,
    needsOperatorHosts: true,
  },
  healthDetail: { status: "ok", restarts: 0, slow: 0, drops: 0, egressBytes: 0 },
  privacy: { declaredHosts: ["operator"], observedHosts: {} },
  impact: {
    calls: 0,
    errors: 0,
    p50Ms: 0,
    p95Ms: 0,
    egressBytes: 0,
    kvBytes: 0,
    slow: 0,
    eventDrops: 0,
    restarts: 0,
  },
};

beforeEach(() => {
  vi.spyOn(api, "outboundConnection").mockResolvedValue({
    proxy: "direct",
    rule: "",
    locked: "",
    unavailable: false,
  });
  vi.spyOn(api, "getSection").mockResolvedValue({ section: "outbound", value: {} });
});

it("shows no connection for the operator permission before first use", async () => {
  const view = render(<PluginConnections pluginId={detail.id} detail={detail} />);
  await act(async () => {});
  expect(view.container).toBeEmptyDOMElement();
  expect(api.outboundConnection).not.toHaveBeenCalled();
});

it.each(["books.example.org", "::1"])(
  "shows the approved host %s before first use",
  async (host) => {
    render(
      <PluginConnections
        pluginId={detail.id}
        detail={{ ...detail, privacy: { ...detail.privacy, declaredHosts: [host] } }}
      />,
    );

    expect(await screen.findByText(`Connection to ${host}`)).toBeVisible();
    expect(api.outboundConnection).toHaveBeenCalledExactlyOnceWith(
      { host, route: "plugins", scheme: "https", port: "" },
      expect.any(AbortSignal),
    );
  },
);

it("shows one connection when an approved host is also observed", async () => {
  render(
    <PluginConnections
      pluginId={detail.id}
      detail={{
        ...detail,
        privacy: {
          declaredHosts: ["operator", "books.example.org"],
          observedHosts: { "books.example.org": 1 },
        },
      }}
    />,
  );

  expect(await screen.findByText("Direct · Route: Plugins")).toBeVisible();
  expect(api.outboundConnection).toHaveBeenCalledExactlyOnceWith(
    { host: "books.example.org", route: "plugins", scheme: "https", port: "" },
    expect.any(AbortSignal),
  );
});

it("keeps multiple observed hosts and shows the endpoint only once", async () => {
  render(
    <PluginConnections
      pluginId={detail.id}
      detail={{
        ...detail,
        connectionEndpoint: "https://source.example.org/manifest.json",
        privacy: {
          declaredHosts: ["operator", "*.example.org", "books.example.org"],
          observedHosts: {
            "source.example.org": 2,
            "books.example.org": 3,
            "audio.example.org": 4,
          },
        },
      }}
    />,
  );

  for (const host of ["source.example.org", "books.example.org", "audio.example.org"]) {
    expect(await screen.findByText(`Connection to ${host}`)).toBeVisible();
  }
  expect(api.outboundConnection).toHaveBeenCalledTimes(3);
  expect(api.outboundConnection).toHaveBeenCalledWith(
    { host: "source.example.org", route: "remotePlugin", scheme: "https", port: "" },
    expect.any(AbortSignal),
  );
});
