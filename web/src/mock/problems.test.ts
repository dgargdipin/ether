import { describe, expect, it } from "vitest";
import { createFakeServer } from "./server";
import { createProblemsMock, type Problem, type ProblemSummary } from "./problems";

const params = (s = "") => new URLSearchParams(s);

describe("problems mock", () => {
  it("lists open problems newest first with tab counts and a summary", () => {
    const m = createProblemsMock();
    const res = m.handle("GET", ["problems"], params("status=open"));
    const body = res?.body as {
      items: ProblemSummary[];
      counts: { open: number; resolved: number };
    };
    expect(body.items.length).toBe(body.counts.open);
    expect(body.items.every((p) => p.status === "open")).toBe(true);
    const seen = body.items.map((p) => p.lastSeen);
    expect([...seen].sort().reverse()).toEqual(seen);
    expect(m.handle("GET", ["problems", "summary"], params())?.body).toEqual(m.summary());
  });

  it("resolves, runs action fixes, finds a problem by its reference and prepares Ask Ether", () => {
    const m = createProblemsMock();
    const action = m.handle(
      "POST",
      ["problems", "prb_backup_failed", "actions", "backup-now"],
      params(),
    );
    expect(action?.status).toBe(202);
    const resolved = m.handle("POST", ["problems", "prb_backup_failed", "resolve"], params());
    expect((resolved?.body as Problem).status).toBe("resolved");
    const ask = m.handle("POST", ["problems", "prb_guide", "ask"], params());
    expect((ask?.body as { prompt: string }).prompt).toContain("Local Antenna");
    const tv = m.handle("GET", ["problems", "prb_tv_never_started"], params())?.body as Problem;
    expect(tv.related.map((r) => r.id)).toContain("prb_rejected_arrival");
    expect(m.handle("GET", ["problems"], params(`status=open&q=${tv.ref}`))?.body).toMatchObject({
      items: [{ id: "prb_tv_never_started" }],
    });
    expect(m.handle("GET", ["problems"], params("status=resolved&q=backups"))?.body).toMatchObject({
      items: [{ id: "prb_backup_failed" }],
    });
  });

  it("is served by the fake server, including the support download", async () => {
    const { fetch } = createFakeServer();
    const summary = await (await fetch("/ether/api/problems/summary")).json();
    expect(summary.open).toBeGreaterThan(0);
    const bundle = await fetch("/ether/api/problems/prb_provider_auth/bundle");
    expect(bundle.headers.get("Content-Type")).toBe("application/zip");
    const empty = createFakeServer({ problemsEmpty: true });
    expect(await (await empty.fetch("/ether/api/problems/summary")).json()).toEqual({
      open: 0,
      critical: 0,
    });
  });
});
