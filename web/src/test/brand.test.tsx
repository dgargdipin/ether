import { act, render } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { BrandSplash } from "../components/brand";
import { renderApp } from "./harness";

afterEach(() => {
  vi.useRealTimers();
});

it("waits for bootstrap, then retires the splash for the lifetime of the app", () => {
  vi.useFakeTimers();
  const page = render(<BrandSplash ready={false} />);
  act(() => {
    vi.advanceTimersByTime(2500);
  });
  expect(page.container.querySelector("[data-brand-splash]")).toBeInTheDocument();
  page.rerender(<BrandSplash ready={true} />);
  act(() => {
    vi.advanceTimersByTime(401);
  });
  expect(page.container.querySelector("[data-brand-splash]")).not.toBeInTheDocument();
  page.rerender(<BrandSplash ready={false} />);
  expect(page.container.querySelector("[data-brand-splash]")).not.toBeInTheDocument();
});

it("skips mounting the splash when the device prefers reduced motion", () => {
  localStorage.setItem("ether.startupAnimation", "true");
  const original = window.matchMedia;
  vi.spyOn(window, "matchMedia").mockImplementation((query) => ({
    ...original(query),
    matches: query === "(prefers-reduced-motion: reduce)" || original(query).matches,
  }));
  const page = renderApp("/");
  expect(page.container.querySelector("[data-brand-splash]")).not.toBeInTheDocument();
});
