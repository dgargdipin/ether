import { dialTCP, type HostedConn } from "./tcp";
import {
  decode,
  encode,
  field,
  integer,
  invalid,
  lengthValue,
  lengthWidth,
  number,
  octets,
  Reader,
  sequence,
} from "./ber";
import { compileFilter } from "./filter";

export const maxGroups = 256;
const chunkSize = 32 * 1024;
const scopeDomain = sequence(octets("1.2.840.113556.1.4.1339"));

export interface Entry {
  dn: string;
  attributes: Map<string, Uint8Array[]>;
}
export const values = (entry: Entry, name: string) =>
  entry.attributes.get(name.toLowerCase()) ?? [];
export const raw = (entry: Entry, name: string) =>
  values(entry, name)[0] ?? new Uint8Array();
export const text = (entry: Entry, name: string) => decode(raw(entry, name));

export interface Directory {
  bind(dn: string, password: string): number;
  search(
    base: string,
    scope: number,
    limit: number,
    filter: string,
    attributes: string[],
  ): Entry[];
  close(): void;
}

function entryFrom(data: Uint8Array): Entry {
  const body = new Reader(data);
  const dn = body.text();
  const attributes = new Map<string, Uint8Array[]>();
  const list = body.child(0x30);
  while (!list.done) {
    const attribute = list.child(0x30);
    const key = attribute.text().toLowerCase();
    const set = attribute.child(0x31);
    const all: Uint8Array[] = [];
    while (!set.done) all.push(set.next(4).data);
    if (attributes.has(key) || !attribute.done) invalid();
    attributes.set(key, all);
  }
  if (!body.done) invalid();
  return { dn, attributes };
}

function resultCode(data: Uint8Array): number {
  const result = new Reader(data);
  const code = number(result.next(0x0a).data);
  result.next(4);
  result.next(4);
  // Referral status and any unexpected referral field fail closed.
  if (code === 10) invalid();
  while (!result.done) {
    const { tag } = result.next();
    if (tag !== 0x8a && tag !== 0x8b) invalid();
  }
  return code;
}

class LDAPConnection implements Directory {
  private id = 0;
  constructor(
    private readonly conn: HostedConn,
    private readonly ad: boolean,
  ) {}

  close() {
    // Cleanup is best effort if the host already dropped the connection.
    try {
      this.conn.close();
    } catch {
      /* request teardown closes it */
    }
  }

  private read(size: number): Uint8Array {
    const data = new Uint8Array(size);
    let offset = 0;
    while (offset < size) {
      const chunk = this.conn.read(Math.min(chunkSize, size - offset));
      if (!chunk.length) invalid();
      data.set(chunk, offset);
      offset += chunk.length;
    }
    return data;
  }

  private send(operation: Uint8Array, controls?: Uint8Array) {
    this.id++;
    const packet = sequence(
      integer(this.id),
      operation,
      ...(controls ? [controls] : []),
    );
    for (let i = 0; i < packet.length; i += chunkSize) {
      this.conn.write(packet.subarray(i, i + chunkSize));
    }
  }

  private receive() {
    const [tag, first] = this.read(2);
    if (tag !== 0x30) invalid();
    const size = lengthValue(first, this.read(lengthWidth(first)));
    const message = new Reader(this.read(size));
    if (number(message.next(2).data) !== this.id) invalid();
    const op = message.next();
    if (!message.done) message.next(0xa0);
    if (!message.done) invalid();
    return op;
  }

  upgrade() {
    this.send(field(0x77, field(0x80, encode("1.3.6.1.4.1.1466.20037"))));
    const answer = this.receive();
    if (answer.tag !== 0x78 || resultCode(answer.data) !== 0) invalid();
    this.conn.startTLS();
  }

  bind(dn: string, password: string): number {
    if (!dn || !password) invalid();
    this.send(
      field(0x60, integer(3), octets(dn), field(0x80, encode(password))),
    );
    const answer = this.receive();
    if (answer.tag !== 0x61) invalid();
    return resultCode(answer.data);
  }

  search(
    base: string,
    scope: number,
    limit: number,
    filter: string,
    attributes: string[],
  ): Entry[] {
    this.send(
      field(
        0x63,
        octets(base),
        integer(scope, 0x0a),
        integer(0, 0x0a),
        integer(limit),
        integer(3),
        field(1, Uint8Array.of(0)),
        compileFilter(filter),
        sequence(...attributes.map(octets)),
      ),
      this.ad && scope === 2 ? field(0xa0, scopeDomain) : undefined,
    );
    const entries: Entry[] = [];
    for (;;) {
      const answer = this.receive();
      if (answer.tag === 0x65) {
        const code = resultCode(answer.data);
        if (code !== 0 && !(code === 4 && limit === 2 && entries.length === 2))
          invalid();
        return entries;
      }
      if (answer.tag !== 0x64 || entries.length >= limit) invalid();
      entries.push(entryFrom(answer.data));
    }
  }
}

export function connect(
  address: string,
  startTLS: boolean,
  ad: boolean,
): Directory {
  const conn = dialTCP(address, !startTLS);
  const directory = new LDAPConnection(conn, ad);
  try {
    conn.deadlines(3000, 3000);
    if (startTLS) directory.upgrade();
    return directory;
  } catch (error) {
    directory.close();
    throw error;
  }
}
