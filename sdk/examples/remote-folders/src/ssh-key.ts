import {
  base64,
  bytes,
  concat,
  cryptoBytes,
  Cursor,
  mpint,
  SSHError,
  str,
  unbase64,
} from "./ssh-wire";
import type { Bytes } from "./ssh-wire";

interface Identity {
  algorithm: string;
  publicKey: Bytes;
  sign(data: Bytes): Bytes;
}

function ed25519(seed: Bytes): Identity {
  if (seed.length !== 32) throw new SSHError("sftpKey");
  const algorithm = "ssh-ed25519";
  return {
    algorithm,
    publicKey: concat(str(algorithm), str(cryptoBytes("ed25519Public", seed))),
    sign: (data) => cryptoBytes("ed25519Sign", seed, data),
  };
}

function rsa(n: Bytes, e: Bytes, d: Bytes, p: Bytes, q: Bytes): Identity {
  return {
    algorithm: "rsa-sha2-256",
    publicKey: concat(str("ssh-rsa"), mpint(e), mpint(n)),
    sign: (data) => cryptoBytes("rsa256Sign", n, e, d, p, q, data),
  };
}

function openSSH(data: Bytes, passphrase: string): Identity {
  const header = new Cursor(data);
  const magic = "openssh-key-v1\0";
  if (String.fromCharCode(...header.take(magic.length)) !== magic)
    throw new SSHError("sftpKey");
  const cipher = header.label(),
    kdf = header.label(),
    kdfOptions = header.string();
  if (header.int() !== 1) throw new SSHError("sftpKey");
  const declared = header.string();
  let privateBlock = header.string();
  header.finish();
  if (cipher === "aes256-ctr" || cipher === "aes128-ctr") {
    if (kdf !== "bcrypt" || !passphrase || privateBlock.length % 16)
      throw new SSHError("sftpKey");
    const kdfData = new Cursor(kdfOptions);
    const salt = kdfData.string(),
      rounds = kdfData.int();
    kdfData.finish();
    const keyLength = cipher === "aes256-ctr" ? 32 : 16;
    const passwordBytes = new TextEncoder().encode(passphrase);
    const material = cryptoBytes(
      "bcryptPBKDF",
      passwordBytes,
      salt,
      rounds,
      keyLength + 16,
    );
    passwordBytes.fill(0);
    privateBlock = cryptoBytes(
      "aesCTR",
      material.subarray(0, keyLength),
      material.subarray(keyLength),
      privateBlock,
    );
    material.fill(0);
  } else if (cipher !== "none" || kdf !== "none" || kdfOptions.length) {
    throw new SSHError("sftpKey");
  }
  const key = new Cursor(privateBlock);
  if (key.int() !== key.int()) throw new SSHError("sftpKey");
  const algorithm = key.label();
  let identity: Identity;
  if (algorithm === "ssh-ed25519") {
    const publicKey = key.string(),
      privateKey = key.string();
    if (
      publicKey.length !== 32 ||
      privateKey.length !== 64 ||
      base64(publicKey) !== base64(privateKey.subarray(32))
    )
      throw new SSHError("sftpKey");
    identity = ed25519(privateKey.slice(0, 32));
  } else if (algorithm === "ssh-rsa") {
    const n = key.string(),
      e = key.string(),
      d = key.string();
    key.string(); // The coefficient is recalculated by the signing primitive.
    identity = rsa(
      n.slice(),
      e.slice(),
      d.slice(),
      key.string().slice(),
      key.string().slice(),
    );
  } else {
    throw new SSHError("sftpKey");
  }
  key.string(); // comment
  const padding = key.rest();
  if (
    padding.length > 16 ||
    padding.some((value, index) => value !== index + 1) ||
    base64(declared) !== base64(identity.publicKey)
  )
    throw new SSHError("sftpKey");
  privateBlock.fill(0);
  return identity;
}

function der(input: Cursor, tag: number): Cursor {
  if (input.byte() !== tag) throw new SSHError("sftpKey");
  let size = input.byte();
  if (size >= 128) {
    const count = size & 127;
    if (!count || count > 3) throw new SSHError("sftpKey");
    size = 0;
    for (let i = 0; i < count; i++) size = size * 256 + input.byte();
  }
  return new Cursor(input.take(size));
}

function pkcs1(data: Bytes): Identity {
  const root = new Cursor(data);
  const record = der(root, 48);
  root.finish();
  const version = der(record, 2).rest();
  if (version.length !== 1 || version[0] !== 0) throw new SSHError("sftpKey");
  const parts: Bytes[] = [];
  for (let i = 0; i < 8; i++) {
    const value = der(record, 2).rest();
    if (!value.length || value[0] & 128) throw new SSHError("sftpKey");
    parts.push(value);
  }
  record.finish();
  return rsa(parts[0], parts[1], parts[2], parts[3], parts[4]);
}

function pkcs8(data: Bytes): Identity {
  const root = new Cursor(data);
  const record = der(root, 48);
  root.finish();
  const version = der(record, 2).rest();
  if (version.length !== 1 || version[0] !== 0) throw new SSHError("sftpKey");
  const algorithm = der(record, 48);
  const id = base64(der(algorithm, 6).rest());
  const contents = der(record, 4);
  if (id === base64(bytes(43, 101, 112))) {
    algorithm.finish();
    const seed = der(contents, 4).rest();
    contents.finish();
    return ed25519(seed);
  }
  if (id === base64(bytes(42, 134, 72, 134, 247, 13, 1, 1, 1)))
    return pkcs1(contents.rest());
  throw new SSHError("sftpKey");
}

export function loadIdentity(pem: string, passphrase: string): Identity {
  try {
    if (pem.length > 32768) throw new SSHError("sftpKey");
    const found =
      /^-----BEGIN (OPENSSH PRIVATE KEY|PRIVATE KEY|RSA PRIVATE KEY)-----\s*([A-Za-z0-9+/=\s]+)-----END \1-----$/.exec(
        pem.trim(),
      );
    if (!found) throw new SSHError("sftpKey");
    const raw = unbase64(found[2].replace(/\s/g, ""));
    if (found[1] === "OPENSSH PRIVATE KEY") return openSSH(raw, passphrase);
    if (found[1] === "RSA PRIVATE KEY") return pkcs1(raw);
    return pkcs8(raw);
  } catch {
    throw new SSHError("sftpKey");
  }
}
