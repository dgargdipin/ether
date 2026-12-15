import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { ErrorPanel } from "../components/feedback";
import { apiFetch } from "../lib/api";

const { useAppOptional } = vi.hoisted(() => ({ useAppOptional: vi.fn() }));
vi.mock("../app-context", () => ({ useAppOptional }));

it.each([
  { proxy: true, type: "basic", redirected: false, reload: true },
  { proxy: false, type: "opaqueredirect", redirected: false, reload: true },
  { proxy: false, type: "cors", redirected: true, reload: true },
  { proxy: false, type: "basic", redirected: false, reload: false },
])("offers reload only for proxy expiry ($proxy, $type)", async (test) => {
  useAppOptional.mockReturnValue({ boot: { proxyAuthEnabled: test.proxy } });
  const response = new Response(null, { status: test.redirected ? 200 : 401 });
  Object.defineProperties(response, {
    type: { value: test.type },
    redirected: { value: test.redirected },
    url: { value: "https://login.example.com/" },
  });
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(response));
  const error = await apiFetch("/dashboard").catch((err: unknown) => err);

  const reload = vi.fn();
  vi.stubGlobal("location", { ...window.location, reload });
  const retry = vi.fn();
  render(<ErrorPanel error={error} onRetry={retry} />);

  expect(screen.getByText("Your session has expired. Sign in again.")).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(retry).toHaveBeenCalledOnce();
  const button = screen.queryByRole("button", { name: "Reload" });
  if (test.reload) {
    expect(button).toBeInTheDocument();
    fireEvent.click(button!);
    expect(reload).toHaveBeenCalledOnce();
  } else {
    expect(button).not.toBeInTheDocument();
  }
});
