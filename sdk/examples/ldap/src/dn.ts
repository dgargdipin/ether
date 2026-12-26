import { decode, encode, invalid, join } from "./ber";

type RDN = [attribute: string, value: string][];

function split(raw: string, delimiter: string): string[] {
  const pieces: string[] = [];
  let start = 0;
  for (let i = 0; i < raw.length; i++) {
    if (raw[i] === "\\") {
      if (++i === raw.length) invalid();
    } else if (raw[i] === delimiter) {
      pieces.push(raw.slice(start, i));
      start = i + 1;
    }
  }
  return [...pieces, raw.slice(start)];
}

function value(raw: string): string {
  // Strip separator whitespace while preserving trailing escaped spaces.
  raw = raw.trimStart();
  while (raw.endsWith(" ")) {
    let escapes = 0;
    for (let i = raw.length - 2; i >= 0 && raw[i] === "\\"; i--) escapes++;
    if (escapes % 2) break;
    raw = raw.slice(0, -1);
  }
  if (raw.startsWith("#")) {
    if (!/^#(?:[\da-f]{2})+$/i.test(raw)) invalid();
    // Keep hex BER values distinct from ordinary strings.
    return "#" + raw.slice(1).toLowerCase();
  }
  const bytes: Uint8Array[] = [];
  let start = 0;
  for (let i = 0; i < raw.length; i++) {
    if (raw[i] !== "\\") continue;
    bytes.push(encode(raw.slice(start, i)));
    const pair = raw.slice(i + 1, i + 3);
    if (/^[\da-f]{2}$/i.test(pair)) {
      bytes.push(Uint8Array.of(parseInt(pair, 16)));
      i += 2;
    } else {
      const escaped = raw[++i];
      if (!escaped || !' "#+,;<=>\\'.includes(escaped)) invalid();
      bytes.push(encode(escaped));
    }
    start = i + 1;
  }
  return ":" + decode(join([...bytes, encode(raw.slice(start))]));
}

export function parseDN(raw: string): RDN[] {
  if (!raw || raw.length > 16_384) invalid();
  return split(raw, ",").map((rdn) =>
    split(rdn, "+").map((part): RDN[number] => {
      const eq = part.indexOf("=");
      const attr = part.slice(0, eq).trim().toLowerCase();
      if (eq < 1 || !/^(?:[a-z][a-z0-9-]*|[0-9]+(?:\.[0-9]+)+)$/.test(attr))
        invalid();
      return [attr, value(part.slice(eq + 1))];
    }),
  );
}

export function dnKey(dn: RDN[], foldValues = false): string {
  return JSON.stringify(
    dn.map((rdn) =>
      rdn
        .map(([key, val]) =>
          JSON.stringify([key, foldValues ? val.toLowerCase() : val]),
        )
        .sort(),
    ),
  );
}

export function withinBase(dn: RDN[], base: RDN[]): boolean {
  return (
    dn.length >= base.length &&
    dnKey(dn.slice(-base.length), true) === dnKey(base, true)
  );
}
