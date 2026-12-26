import { resolve } from "./identity";

declare const ether: {
  settings: { get(): Record<string, unknown> };
  secret: { get(name: string): string };
};

export function handle(req: { method: string; path: string; body?: unknown }) {
  if (req.method === "GET" && req.path === "/ether/health") {
    return { status: 200, body: { status: "ok" } };
  }
  if (req.method !== "POST") return { status: 404, body: "" };
  if (req.path === "/ether/configure")
    return { status: 200, body: { errors: {} } };

  const operation = req.path.slice("/ether/sign-in/".length);
  if (
    !req.path.startsWith("/ether/sign-in/") ||
    (operation !== "verify" && operation !== "find" && operation !== "lookup")
  ) {
    return { status: 404, body: "" };
  }
  try {
    if (!req.body || typeof req.body !== "object")
      return { status: 400, body: "" };
    const result = resolve(
      operation,
      req.body,
      () => ether.settings.get(),
      () => ether.secret.get("bindPassword"),
    );
    return { status: 200, body: result };
  } catch {
    return { status: 503, body: "" };
  }
}
