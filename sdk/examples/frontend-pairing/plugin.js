function failure(status, code, message) {
  return { status, body: { error: { code, message } } };
}

function handle(req) {
  const payload = req.body ?? {};
  switch (`${req.method} ${req.path}`) {
    case "GET /ether/health":
      return { status: 200, body: { status: "ok" } };
    case "POST /ether/configure":
      return { status: 200, body: { errors: {} } };
    case "POST /ether/v1/frontend/reader/.pairing/auth/device":
      if (typeof payload.deviceId !== "string" || !payload.deviceId.trim()) {
        return failure(400, "invalid_request", "Device ID required");
      }
      return {
        status: 200,
        body: ether.frontend.quickConnect.initiate(payload),
      };
    case "POST /ether/v1/frontend/reader/.pairing/auth/token":
      if (typeof payload.secret !== "string" || !payload.secret) {
        return failure(400, "invalid_request", "Polling secret required");
      }
      return {
        status: 200,
        body: ether.frontend.quickConnect.poll(payload.secret),
      };
    case "POST /ether/v1/frontend/reader/.pairing/auth/exchange":
      if (typeof payload.code !== "string" || !payload.code) {
        return failure(400, "invalid_request", "Code required");
      }
      try {
        return { status: 200, body: ether.frontend.exchangeCode(payload.code) };
      } catch {
        return failure(401, "code_unavailable", "Code unavailable");
      }
    case "GET /ether/v1/frontend/reader/session":
      return { status: 200, body: { signedIn: true } };
    default:
      return failure(404, "not_found", "Not found");
  }
}

globalThis.handle = handle;
