import stale from "../../../testdata/config/stale-debridge.json";
import type { EtherConfig, FieldError } from "../lib/types";
import type { createFakeServer } from "./server";

export const staleDebridgeProblem: FieldError = {
  field: "debrid.providers[0].baseUrl",
  message: "is required for this service",
  item: "Old Debridge",
};

export function installStaleConfig(fake: ReturnType<typeof createFakeServer>) {
  const current = fake.state.config.debrid!;
  fake.state.config.debrid = {
    ...current,
    providers: stale.debrid.providers as NonNullable<EtherConfig["debrid"]>["providers"],
  };
  const original = fake.fetch;
  fake.fetch = async (input, init) => {
    const path = new URL(String(input), window.location.origin).pathname;
    if (path.endsWith("/config/debrid") && init?.method === "PUT") {
      return Response.json(
        {
          error: {
            code: "validation",
            message: "configuration is invalid",
            fields: [staleDebridgeProblem],
          },
        },
        { status: 400 },
      );
    }
    const response = await original(input, init);
    if (path.endsWith("/status/debrid")) {
      const body = await response.json();
      return Response.json({ ...body, value: { ...body.value, providers: [], enabled: false } });
    }
    if (!path.endsWith("/dashboard")) return response;
    const body = await response.json();
    body.sections.debrid = { providers: [], enabled: false };
    return Response.json({ ...body, configWarnings: [staleDebridgeProblem] });
  };
}
