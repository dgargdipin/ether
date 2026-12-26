/** The raw, synchronous hosted socket API. Binary chunks use standard base64. */
export interface HostedTCP {
  dial(address: string, implicitTLS?: boolean): number;
  startTLS(id: number): void;
  read(id: number, size: number): string;
  write(id: number, base64: string): number;
  deadlines(id: number, readMs: number, writeMs: number): void;
  close(id: number): void;
}

const alphabet =
  "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

export function encodeTCPBytes(bytes: Uint8Array): string {
  let encoded = "";
  for (let i = 0; i < bytes.length; i += 3) {
    const a = bytes[i]!;
    const b = bytes[i + 1] ?? 0;
    const c = bytes[i + 2] ?? 0;
    encoded +=
      alphabet.charAt(a >> 2) + alphabet.charAt(((a & 3) << 4) | (b >> 4));
    encoded +=
      i + 1 < bytes.length ? alphabet.charAt(((b & 15) << 2) | (c >> 6)) : "=";
    encoded += i + 2 < bytes.length ? alphabet.charAt(c & 63) : "=";
  }
  return encoded;
}

export function decodeTCPBytes(encoded: string): Uint8Array {
  const size =
    (encoded.length * 3) / 4 -
    (encoded.endsWith("==") ? 2 : encoded.endsWith("=") ? 1 : 0);
  const bytes = new Uint8Array(size);
  for (let i = 0, j = 0; i < encoded.length; i += 4) {
    const a = alphabet.indexOf(encoded.charAt(i));
    const b = alphabet.indexOf(encoded.charAt(i + 1));
    const c = alphabet.indexOf(encoded.charAt(i + 2));
    const d = alphabet.indexOf(encoded.charAt(i + 3));
    bytes[j++] = (a << 2) | (b >> 4);
    if (c >= 0) bytes[j++] = (b << 4) | (c >> 2);
    if (d >= 0) bytes[j++] = (c << 6) | d;
  }
  return bytes;
}

export interface HostedConn {
  startTLS(): void;
  /** An empty chunk means EOF. */
  read(size: number): Uint8Array;
  write(bytes: Uint8Array): number;
  deadlines(readMs: number, writeMs: number): void;
  close(): void;
}

/** Open a connection that belongs to the current hosted request. */
export function dialTCP(address: string, implicitTLS = false): HostedConn {
  const tcp = (globalThis as unknown as { ether?: { tcp?: HostedTCP } }).ether
    ?.tcp;
  if (!tcp) throw new Error("TCP requires the Ether hosted runtime");
  const id = tcp.dial(address, implicitTLS);
  return {
    startTLS: () => tcp.startTLS(id),
    read: (size) => decodeTCPBytes(tcp.read(id, size)),
    write: (bytes) => tcp.write(id, encodeTCPBytes(bytes)),
    deadlines: (readMs, writeMs) => tcp.deadlines(id, readMs, writeMs),
    close: () => tcp.close(id),
  };
}
