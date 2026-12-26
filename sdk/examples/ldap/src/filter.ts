import { encode, field, invalid, join, octets } from "./ber";

const attribute = /^(?:[a-z][a-z0-9-]*|[0-9]+(?:\.[0-9]+)+)(?:;[a-z0-9-]+)*$/i;
const hexByte = /^[\da-f]{2}$/i;

export function escapeFilter(value: string | Uint8Array): string {
  return [...(typeof value === "string" ? encode(value) : value)]
    .map((byte) =>
      byte < 32 || byte >= 127 || [40, 41, 42, 92].includes(byte)
        ? "\\" + byte.toString(16).padStart(2, "0")
        : String.fromCharCode(byte),
    )
    .join("");
}

function assertion(raw: string): Uint8Array[] {
  const segments: Uint8Array[] = [];
  let bytes: Uint8Array[] = [];
  let text = "";
  const flush = () => {
    if (text) bytes.push(encode(text));
    text = "";
  };
  for (let i = 0; i < raw.length; i++) {
    if (raw[i] === "\\") {
      flush();
      const escaped = raw.slice(i + 1, i + 3);
      if (!hexByte.test(escaped)) invalid();
      bytes.push(Uint8Array.of(parseInt(escaped, 16)));
      i += 2;
    } else if (raw[i] === "*") {
      flush();
      segments.push(join(bytes));
      bytes = [];
    } else {
      if ("()\0".includes(raw[i])) invalid();
      text += raw[i];
    }
  }
  flush();
  return [...segments, join(bytes)];
}

function item(raw: string): Uint8Array {
  const match = /^([^=<>~]+?)(:=|~=|>=|<=|=)([\s\S]*)$/.exec(raw);
  if (!match) invalid();
  const [, name, op, value] = match;
  const parts = assertion(value);
  if (op === ":=") {
    const [attr, ...modifiers] = name.split(":");
    const dn = modifiers[0]?.toLowerCase() === "dn";
    if (dn) modifiers.shift();
    const [rule] = modifiers;
    if (
      modifiers.length > 1 ||
      (!attr && !rule) ||
      (attr && !attribute.test(attr)) ||
      (rule !== undefined && !attribute.test(rule)) ||
      parts.length !== 1
    )
      invalid();
    return field(
      0xa9,
      ...(rule ? [field(0x81, encode(rule))] : []),
      ...(attr ? [field(0x82, encode(attr))] : []),
      field(0x83, parts[0]),
      ...(dn ? [field(0x84, Uint8Array.of(255))] : []),
    );
  }
  if (!attribute.test(name)) invalid();
  if (parts.length > 1) {
    if (op !== "=") invalid();
    if (parts.length === 2 && parts.every((part) => !part.length))
      return field(0x87, encode(name));
    const components = parts.flatMap((part, i) =>
      part.length
        ? [field(i === 0 ? 0x80 : i === parts.length - 1 ? 0x82 : 0x81, part)]
        : [],
    );
    if (!components.length) invalid();
    return field(0xa4, octets(name), field(0x30, ...components));
  }
  const tag =
    op === "=" ? 0xa3 : op === ">=" ? 0xa5 : op === "<=" ? 0xa6 : 0xa8;
  return field(tag, octets(name), octets(parts[0]));
}

export function compileFilter(filter: string): Uint8Array {
  if (filter.length > 16_384) invalid();
  let offset = 0;
  function node(depth: number): Uint8Array {
    if (depth > 32 || filter[offset++] !== "(") invalid();
    const op = filter[offset];
    let bytes: Uint8Array;
    if (op === "&" || op === "|" || op === "!") {
      offset++;
      const children: Uint8Array[] = [];
      while (filter[offset] === "(") children.push(node(depth + 1));
      if (!children.length || (op === "!" && children.length !== 1)) invalid();
      bytes = field(op === "&" ? 0xa0 : op === "|" ? 0xa1 : 0xa2, ...children);
    } else {
      const end = filter.indexOf(")", offset);
      if (end < 0) invalid();
      bytes = item(filter.slice(offset, end));
      offset = end;
    }
    if (filter[offset++] !== ")") invalid();
    return bytes;
  }

  const encoded = node(0);
  if (offset !== filter.length) invalid();
  return encoded;
}
