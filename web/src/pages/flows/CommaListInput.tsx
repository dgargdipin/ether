import { Input } from "@braedonsaunders/appkit-ui";
import { useState } from "react";

export function CommaListInput<T extends string | number>({
  label,
  values,
  parse,
  onChange,
  placeholder,
}: {
  label: string;
  values: T[];
  parse: (text: string) => T;
  onChange: (values: T[]) => void;
  placeholder?: string;
}) {
  const [text, setText] = useState<string | null>(null);
  return (
    <Input
      aria-label={label}
      value={text ?? values.join(", ")}
      placeholder={placeholder}
      onChange={(event) => {
        const next = event.target.value;
        setText(next);
        onChange(
          next
            .split(",")
            .map((part) => part.trim())
            .filter(Boolean)
            .map(parse),
        );
      }}
      onBlur={() => setText(null)}
    />
  );
}
