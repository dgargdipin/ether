import { fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { describe, expect, it, vi } from "vitest";
import { NumberInput } from "../components/fields";

function Harness({ initial, min }: { initial: number; min?: number }) {
  const [value, setValue] = useState(initial);
  return <NumberInput aria-label="Amount" value={value} onChange={setValue} min={min} />;
}

describe("NumberInput", () => {
  it("can be cleared with backspace instead of snapping back to 0", () => {
    render(<Harness initial={4} />);
    const input = screen.getByRole("spinbutton", { name: "Amount" });
    fireEvent.change(input, { target: { value: "" } });
    expect(input).toHaveValue(null);
  });

  it("counts as the old value once it was emptied digit by digit", async () => {
    const user = userEvent.setup();
    const save = vi.fn();
    function Form() {
      const [value, setValue] = useState(32);
      return (
        <>
          <NumberInput aria-label="Amount" value={value} onChange={setValue} />
          <output aria-label="Draft">{value}</output>
          <button onClick={() => save(value)}>Save</button>
        </>
      );
    }
    render(<Form />);
    const input = screen.getByRole("spinbutton", { name: "Amount" });
    await user.click(input);
    await user.keyboard("{End}{Backspace}{Backspace}");
    expect(input).toHaveValue(null);
    expect(screen.getByLabelText("Draft")).toHaveTextContent(/^32$/);
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(save).toHaveBeenLastCalledWith(32);
    expect(input).toHaveValue(32);

    // A typed number counts at once, so the form can offer Save.
    await user.clear(input);
    await user.type(input, "45");
    expect(screen.getByLabelText("Draft")).toHaveTextContent(/^45$/);
    // Enter ends the editing: emptied after it, the field goes back to 45.
    await user.keyboard("{Enter}{Backspace}{Backspace}");
    expect(input).toHaveValue(null);
    await user.tab();
    expect(input).toHaveValue(45);
  });

  it("keeps a decimal as typed when the browser reports its start as empty", () => {
    render(<Harness initial={5} />);
    const input = screen.getByRole<HTMLInputElement>("spinbutton", { name: "Amount" });
    // "0." may arrive as an empty value.
    for (const value of ["0", "", "0.0", "0.05"]) {
      fireEvent.change(input, { target: { value } });
      expect(input.value).toBe(value);
    }
    fireEvent.blur(input);
    expect(input).toHaveValue(0.05);
  });

  it("restores the last committed value on blur if left empty", () => {
    render(<Harness initial={4} />);
    const input = screen.getByRole("spinbutton", { name: "Amount" });
    fireEvent.change(input, { target: { value: "" } });
    fireEvent.blur(input);
    expect(input).toHaveValue(4);
  });

  it("still commits every valid keystroke as before", () => {
    render(<Harness initial={4} min={0} />);
    const input = screen.getByRole("spinbutton", { name: "Amount" });
    fireEvent.change(input, { target: { value: "7" } });
    expect(input).toHaveValue(7);
  });
});
