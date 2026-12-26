declare function __ether_b64_decode(value: string): ArrayBuffer;
declare const ether: {
  tcp: {
    dial(address: string): number;
    deadlines(socket: number, readMs: number, writeMs: number): void;
    read(socket: number, length: number): string;
    write(socket: number, base64: string): number;
    close(socket: number): void;
  };
  crypto: { run<T>(name: string, ...args: (number | string)[]): T };
};

export type Bytes = Uint8Array;
export const bytes = (...value: number[]) => Uint8Array.from(value);
export const utf8 = (value: string) => new TextEncoder().encode(value);
export const text = (value: Bytes) => new TextDecoder().decode(value);
export const unbase64 = (value: string) =>
  new Uint8Array(__ether_b64_decode(value));
const alphabet =
  "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

export function base64(input: Bytes): string {
  let result = "";
  for (let i = 0; i < input.length; i += 3) {
    const a = input[i],
      b = input[i + 1] ?? 0,
      c = input[i + 2] ?? 0;
    result += alphabet[a >>> 2] + alphabet[((a & 3) << 4) | (b >>> 4)];
    result +=
      i + 1 < input.length ? alphabet[((b & 15) << 2) | (c >>> 6)] : "=";
    result += i + 2 < input.length ? alphabet[c & 63] : "=";
  }
  return result;
}

export function concat(...parts: Bytes[]): Bytes {
  const result = new Uint8Array(
    parts.reduce((total, value) => total + value.length, 0),
  );
  let offset = 0;
  for (const part of parts) {
    result.set(part, offset);
    offset += part.length;
  }
  return result;
}

export function u32(value: number): Bytes {
  return bytes(value >>> 24, value >>> 16, value >>> 8, value);
}

export function u64(value: number): Bytes {
  if (!Number.isSafeInteger(value) || value < 0)
    throw new SSHError("unavailable");
  return concat(u32(Math.floor(value / 0x100000000)), u32(value));
}

export function str(value: string | Bytes): Bytes {
  const data = typeof value === "string" ? utf8(value) : value;
  return concat(u32(data.length), data);
}

export function mpint(data: Bytes): Bytes {
  let index = 0;
  while (index < data.length && data[index] === 0) index++;
  const value = data.subarray(index);
  return str(value[0] & 0x80 ? concat(bytes(0), value) : value);
}

export class Cursor {
  private pos = 0;
  constructor(readonly data: Bytes) {}
  get left() {
    return this.data.length - this.pos;
  }
  take(size: number): Bytes {
    if (!Number.isInteger(size) || size < 0 || size > this.left)
      throw new SSHError("unavailable");
    const start = this.pos;
    this.pos += size;
    return this.data.subarray(start, this.pos);
  }
  byte(): number {
    return this.take(1)[0];
  }
  int(): number {
    const value = this.take(4);
    return new DataView(value.buffer, value.byteOffset, 4).getUint32(0);
  }
  long(): number {
    const high = this.int(),
      low = this.int();
    const result = high * 0x100000000 + low;
    if (!Number.isSafeInteger(result)) throw new SSHError("large");
    return result;
  }
  string(): Bytes {
    return this.take(this.int());
  }
  label(): string {
    return text(this.string());
  }
  rest(): Bytes {
    return this.take(this.left);
  }
  finish() {
    if (this.left) throw new SSHError("unavailable");
  }
}

export type SSHReason =
  | "address"
  | "folders"
  | "signin"
  | "unavailable"
  | "large"
  | "sftpPin"
  | "sftpChanged"
  | "sftpKey";
export class SSHError extends Error {
  constructor(
    readonly reason: SSHReason,
    readonly fingerprint?: string,
  ) {
    super(reason);
  }
}

export function cryptoBytes(
  operation: string,
  ...args: (Bytes | number)[]
): Bytes {
  return unbase64(
    ether.crypto.run<string>(
      operation,
      ...args.map((arg) => (typeof arg === "number" ? arg : base64(arg))),
    ),
  );
}
export function cryptoVerify(operation: string, ...args: Bytes[]): boolean {
  return ether.crypto.run<boolean>(operation, ...args.map(base64));
}

export function dial(address: string, timeout: number): number {
  const socket = ether.tcp.dial(address);
  try {
    ether.tcp.deadlines(socket, timeout, timeout);
    return socket;
  } catch (error) {
    ether.tcp.close(socket);
    throw error;
  }
}
export const close = (socket: number) => ether.tcp.close(socket);

export function socketRead(socket: number, length: number): Bytes {
  const data = new Uint8Array(length);
  let offset = 0;
  while (offset < length) {
    const chunk = unbase64(
      ether.tcp.read(socket, Math.min(32768, length - offset)),
    );
    if (!chunk.length || chunk.length > length - offset)
      throw new SSHError("unavailable");
    data.set(chunk, offset);
    offset += chunk.length;
  }
  return data;
}
export function socketWrite(socket: number, data: Bytes) {
  for (let offset = 0; offset < data.length; offset += 32768) {
    const part = data.subarray(offset, offset + 32768);
    if (ether.tcp.write(socket, base64(part)) !== part.length)
      throw new SSHError("unavailable");
  }
}
