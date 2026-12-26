import { SSH } from "./ssh";
import type { SignIn, SSHState } from "./ssh";
import {
  base64,
  bytes,
  concat,
  Cursor,
  SSHError,
  str,
  u32,
  u64,
  unbase64,
} from "./ssh-wire";
import type { Bytes } from "./ssh-wire";
import { maxDirectoryEntries, segments } from "./webdav";
import type { ListedEntry } from "./webdav";

const maxMessage = 256 << 10;
const readSize = 32 << 10;

interface FileAttrs {
  size: number;
  permissions: number;
  modified: number;
}
export interface SFTPState {
  ssh: SSHState;
  id: number;
  handle: string;
}
export interface SFTPHost {
  secret: { get(name: string): string };
  byteSource: { state(): SFTPState | null; state(next: SFTPState): SFTPState };
}

function attrs(response: Cursor): FileAttrs {
  const flags = response.int();
  if ((flags & 0x7ffffff0) !== 0) throw new SSHError("unavailable");
  const size = flags & 1 ? response.long() : 0;
  if (flags & 2) {
    response.int();
    response.int();
  }
  const permissions = flags & 4 ? response.int() : 0;
  let modified = 0;
  if (flags & 8) {
    response.int();
    modified = response.int();
  }
  if (flags & 0x80000000) {
    const count = response.int();
    if (count > 64) throw new SSHError("unavailable");
    for (let i = 0; i < count; i++) {
      response.string();
      response.string();
    }
  }
  return { size, permissions, modified };
}

class SFTP {
  private pending: Bytes = bytes();
  constructor(
    readonly ssh: SSH,
    private id = 0,
  ) {}

  private send(payload: Bytes) {
    this.ssh.writeData(concat(u32(payload.length), payload));
  }

  private receive(): Cursor {
    // Aggregate SSH channel data without assuming it follows SFTP packet
    // boundaries. Keep unconsumed bytes for the next reply.
    while (this.pending.length < 4)
      this.pending = concat(this.pending, this.ssh.readData());
    const length = new Cursor(this.pending).int();
    if (length < 1 || length > maxMessage) throw new SSHError("unavailable");
    while (this.pending.length < length + 4)
      this.pending = concat(this.pending, this.ssh.readData());
    const packet = this.pending.subarray(4, length + 4);
    this.pending = this.pending.subarray(length + 4);
    return new Cursor(packet);
  }

  init() {
    this.send(concat(bytes(1), u32(3)));
    const response = this.receive();
    if (response.byte() !== 2 || response.int() !== 3)
      throw new SSHError("unavailable");
    while (response.left) {
      response.string();
      response.string();
    }
  }

  private makeRequest(type: number, payload: Bytes) {
    this.id = (this.id + 1) >>> 0;
    return { id: this.id, packet: concat(bytes(type), u32(this.id), payload) };
  }

  private request(
    type: number,
    payload: Bytes,
    expected: number,
    allowEOF = false,
  ): Cursor | null {
    const request = this.makeRequest(type, payload);
    this.send(request.packet);
    const result = this.receive(),
      kind = result.byte();
    if (result.int() !== request.id) throw new SSHError("unavailable");
    if (kind === 101) {
      const status = result.int();
      if (allowEOF && status === 1) return null;
      if (kind === expected && status === 0) return result;
      throw new SSHError(status === 2 ? "folders" : "unavailable");
    }
    if (kind !== expected) throw new SSHError("unavailable");
    return result;
  }

  canonicalPath(path: string): string {
    const response = this.request(16, str(path), 104)!;
    if (response.int() !== 1) throw new SSHError("folders");
    const canonical = response.label();
    response.string();
    attrs(response);
    response.finish();
    if (canonical[0] !== "/") throw new SSHError("folders");
    return "/" + segments(canonical).join("/");
  }

  list(path: string): ListedEntry[] {
    const answer = this.request(11, str("/" + path), 102)!;
    const handle = answer.string();
    answer.finish();
    if (!handle.length || handle.length > 256)
      throw new SSHError("unavailable");
    const entries = new Map<string, ListedEntry>();
    let listed = 0;
    for (let page = 0; page < maxDirectoryEntries; page++) {
      const next = this.request(12, str(handle), 104, true);
      if (!next) {
        this.request(4, str(handle), 101);
        return [...entries.values()].sort((a, b) =>
          a.path < b.path ? -1 : a.path > b.path ? 1 : 0,
        );
      }
      const count = next.int();
      listed += count;
      if (!count || listed > maxDirectoryEntries) throw new SSHError("large");
      for (let i = 0; i < count; i++) {
        const name = next.label();
        const display = next.label();
        const meta = attrs(next);
        // Some v3 servers omit mode bits but provide a Unix-style long name.
        // A missing type must never turn a partial listing into a deletion.
        const kind = /^[dl-][rwxstST-]{9}\s/.test(display) ? display[0] : "";
        const type =
          meta.permissions & 0o170000 ||
          (kind === "d"
            ? 0o040000
            : kind === "-"
              ? 0o100000
              : kind === "l"
                ? 0o120000
                : 0);
        if (!type && name !== "." && name !== "..")
          throw new SSHError("unavailable");
        if (
          name.startsWith(".") ||
          name.includes("/") ||
          trySingleSegment(name) === false ||
          ["@eaDir", "#recycle", "#snapshot", "lost+found"].includes(name) ||
          (type !== 0o040000 && type !== 0o100000)
        )
          continue;
        const relative = path ? path + "/" + name : name;
        entries.set(relative, {
          path: relative,
          directory: type === 0o040000,
          size: meta.size,
          modified: meta.modified,
          tag: "",
        });
      }
      next.finish();
    }
    throw new SSHError("large");
  }

  open(path: string, root: string, size: number, modified: number): Bytes {
    const canonicalRoot = this.canonicalPath("/" + root);
    const canonicalFile = this.canonicalPath("/" + path);
    if (!canonicalFile.startsWith(canonicalRoot.replace(/\/$/, "") + "/"))
      throw new SSHError("folders");
    const response = this.request(
      3,
      concat(str(canonicalFile), u32(1), u32(0)),
      102,
    )!;
    const handle = response.string();
    response.finish();
    if (!handle.length || handle.length > 256)
      throw new SSHError("unavailable");
    const status = this.request(8, str(handle), 105)!;
    const checked = attrs(status);
    status.finish();
    if (
      checked.size !== size ||
      (modified && checked.modified && checked.modified !== modified) ||
      (checked.permissions && (checked.permissions & 0o170000) !== 0o100000)
    )
      throw new SSHError("unavailable");
    return handle;
  }

  read(handle: Bytes, offset: number, length: number): Bytes {
    const output = new Uint8Array(length);
    let pending: { offset: number; length: number }[] = [];
    for (let pos = 0; pos < length; pos += readSize) {
      pending.push({ offset: pos, length: Math.min(readSize, length - pos) });
    }
    for (let attempt = 0; attempt < 8 && pending.length; attempt++) {
      const batch = new Map<number, { offset: number; length: number }>();
      const packets = pending.map((part) => {
        const request = this.makeRequest(
          5,
          concat(str(handle), u64(offset + part.offset), u32(part.length)),
        );
        batch.set(request.id, part);
        return concat(u32(request.packet.length), request.packet);
      });
      this.ssh.writeData(concat(...packets));
      pending = [];
      for (let i = 0; i < packets.length; i++) {
        const response = this.receive();
        if (response.byte() !== 103) throw new SSHError("unavailable");
        const id = response.int();
        const part = batch.get(id);
        if (!part) throw new SSHError("unavailable");
        batch.delete(id);
        const data = response.string();
        response.finish();
        if (!data.length || data.length > part.length)
          throw new SSHError("unavailable");
        output.set(data, part.offset);
        if (data.length < part.length) {
          pending.push({
            offset: part.offset + data.length,
            length: part.length - data.length,
          });
        }
      }
    }
    if (pending.length || this.pending.length)
      throw new SSHError("unavailable");
    return output;
  }

  state(handle: Bytes): SFTPState {
    return { ssh: this.ssh.state, id: this.id, handle: base64(handle) };
  }
}

function trySingleSegment(name: string): boolean {
  try {
    return segments(name).length === 1;
  } catch {
    return false;
  }
}

export function sftpAddress(raw: string): string {
  const host = /^(\[[a-f0-9:]+\]|[a-z0-9.-]+)(?::(\d{1,5}))?$/i.exec(
    raw.trim(),
  );
  const port = Number(host?.[2] ?? 22);
  if (!host || port < 1 || port > 65535) throw new SSHError("address");
  return host[1].toLowerCase() + ":" + port;
}

function signIn(host: SFTPHost, method: string): SignIn {
  try {
    const user = host.secret.get("sftpUser");
    if (!user || user.length > 512) throw new SSHError("signin");
    if (method === "key") {
      let passphrase = "";
      try {
        passphrase = host.secret.get("sftpPassphrase");
      } catch {
        /* optional */
      }
      return {
        user,
        privateKey: host.secret.get("sftpPrivateKey"),
        passphrase,
      };
    }
    return { user, password: host.secret.get("sftpPassword") };
  } catch {
    throw new SSHError("signin");
  }
}

export function sftpFingerprint(address: string): string {
  const ssh = SSH.connect(address);
  try {
    return ssh.state.fingerprint;
  } finally {
    ssh.close();
  }
}

function connect(
  host: SFTPHost,
  address: string,
  pin: string,
  method: string,
  timeout: number,
) {
  const ssh = SSH.connect(address, timeout);
  try {
    if (!pin) throw new SSHError("sftpPin", ssh.state.fingerprint);
    if (pin !== ssh.state.fingerprint) throw new SSHError("sftpChanged");
    ssh.authenticate(signIn(host, method));
    const sftp = new SFTP(ssh);
    sftp.init();
    return sftp;
  } catch (error) {
    ssh.close();
    throw error;
  }
}

export function listSFTP(
  host: SFTPHost,
  address: string,
  pin: string,
  method: string,
  path: string,
  timeout = 4000,
): ListedEntry[] {
  const sftp = connect(host, address, pin, method, timeout);
  try {
    return sftp.list(path);
  } finally {
    sftp.ssh.close();
  }
}

export function readSFTP(
  host: SFTPHost,
  address: string,
  pin: string,
  method: string,
  path: string,
  root: string,
  size: number,
  modified: number,
  offset: number,
  length: number,
): string {
  const saved = host.byteSource.state();
  if (saved && (!pin || saved.ssh.fingerprint !== pin))
    throw new SSHError("sftpChanged");
  const sftp = saved
    ? new SFTP(new SSH(saved.ssh), saved.id)
    : connect(host, address, pin, method, 4000);
  const handle = saved
    ? unbase64(saved.handle)
    : sftp.open(path, root, size, modified);
  const data = sftp.read(handle, offset, length);
  host.byteSource.state(sftp.state(handle));
  return base64(data);
}
