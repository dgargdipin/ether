import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { ColorPicker, NativeColorPicker } from "../components/ColorPicker";

it("opens the inline color field and applies a swatch from a form", async () => {
  const onChange = vi.fn();
  const onSubmit = vi.fn((event) => event.preventDefault());
  render(
    <form onSubmit={onSubmit}>
      <ColorPicker label="Color" value="#ffffff" onChange={onChange} swatches={["#345678"]} />
    </form>,
  );
  const field = screen.getByRole("button", { name: "Color" });
  expect(field).toHaveAttribute("aria-expanded", "false");
  fireEvent.click(field);
  expect(field).toHaveAttribute("aria-expanded", "true");
  expect(await screen.findByRole("textbox", { name: "Hex colour" })).toHaveValue("#ffffff");
  fireEvent.click(screen.getByRole("button", { name: "#345678" }));
  expect(onChange).toHaveBeenCalledWith("#345678");
  expect(onSubmit).not.toHaveBeenCalled();
});

it("keeps the inline native field editable and its label accessible", () => {
  const onChange = vi.fn();
  const { rerender } = render(
    <NativeColorPicker
      label="Custom"
      ariaLabel="Custom accent"
      value="#ffffff"
      onChange={onChange}
    />,
  );
  fireEvent.change(screen.getByLabelText("Custom accent"), { target: { value: "#345678" } });
  expect(onChange).toHaveBeenCalledWith("#345678");
  rerender(
    <NativeColorPicker
      label="Custom"
      ariaLabel="Custom accent"
      value="#345678"
      onChange={onChange}
      disabled
    />,
  );
  expect(screen.getByLabelText("Custom accent")).toBeDisabled();
  expect(screen.getByText("Custom")).toBeVisible();
});
