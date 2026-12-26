import {
  base64,
  bytes,
  close,
  concat,
  cryptoBytes,
  cryptoVerify,
  Cursor,
  dial,
  mpint,
  socketRead,
  socketWrite,
  SSHError,
  str,
  u32,
  unbase64,
  utf8,
} from "./ssh-wire";
import type { Bytes } from "./ssh-wire";
import { loadIdentity } from "./ssh-key";

const version = "SSH-2.0-Ether";
const clientKex = ["curve25519-sha256", "curve25519-sha256@libssh.org"];
const strictClient = "kex-strict-c-v00@openssh.com";
const strictServer = "kex-strict-s-v00@openssh.com";
const hostKeys = ["ssh-ed25519", "rsa-sha2-256"];
const encryption = "aes128-ctr";
const mac = "hmac-sha2-256";
const maxPacket = 128 << 10;
const rekeyBytes = 256 << 20;
const channelWindow = 2 << 20;
const channelPacket = 32 << 10;

interface CipherState {
  key: string;
  iv: string;
  mac: string;
}
export interface SSHState {
  socket: number;
  server: string;
  fingerprint: string;
  session: string;
  sendSeq: number;
  recvSeq: number;
  tx?: CipherState;
  rx?: CipherState;
  strict: boolean;
  transferred: number;
  keyedAt: number;
  channel: number;
  peerWindow: number;
  peerPacket: number;
  window: number;
}
export interface SignIn {
  user: string;
  password?: string;
  privateKey?: string;
  passphrase?: string;
}

function growCounter(iv: Bytes, blocks: number): Bytes {
  const out = iv.slice();
  for (let i = out.length - 1; blocks && i >= 0; i--) {
    const sum = out[i] + blocks;
    out[i] = sum & 255;
    blocks = sum >>> 8;
  }
  if (blocks) throw new SSHError("unavailable");
  return out;
}

function serverVersion(socket: number): string {
  for (let line = 0; line < 12; line++) {
    let versionLine = "";
    for (let i = 0; i < 255; i++) {
      const byte = socketRead(socket, 1)[0];
      if (byte === 10) break;
      if (i === 254 || (byte < 32 && byte !== 13) || byte > 126)
        throw new SSHError("unavailable");
      if (byte !== 13) versionLine += String.fromCharCode(byte);
    }
    if (/^SSH-(?:2\.0|1\.99)-/.test(versionLine)) return versionLine;
  }
  throw new SSHError("unavailable");
}

export class SSH {
  constructor(readonly state: SSHState) {}

  static connect(address: string, timeout = 4000): SSH {
    const socket = dial(address, timeout);
    try {
      socketWrite(socket, utf8(version + "\r\n"));
      const server = serverVersion(socket);
      const session = new SSH({
        socket,
        server,
        fingerprint: "",
        session: "",
        sendSeq: 0,
        recvSeq: 0,
        strict: false,
        transferred: 0,
        keyedAt: 0,
        channel: 0,
        window: channelWindow,
        peerWindow: 0,
        peerPacket: 0,
      });
      session.exchange();
      return session;
    } catch (error) {
      close(socket);
      throw error;
    }
  }

  close() {
    close(this.state.socket);
  }

  private send(payload: Bytes) {
    const { socket, tx, sendSeq } = this.state;
    const block = tx ? 16 : 8;
    let padding = block - ((payload.length + 5) % block);
    if (padding < 4) padding += block;
    const packet = concat(
      u32(payload.length + padding + 1),
      bytes(padding),
      payload,
      cryptoBytes("random", padding),
    );
    if (!tx) {
      socketWrite(socket, packet);
    } else {
      const iv = unbase64(tx.iv);
      const encrypted = cryptoBytes("aesCTR", unbase64(tx.key), iv, packet);
      const digest = cryptoBytes(
        "hmac256",
        unbase64(tx.mac),
        concat(u32(sendSeq), packet),
      );
      socketWrite(socket, concat(encrypted, digest));
      tx.iv = base64(growCounter(iv, packet.length / block));
    }
    this.state.sendSeq = (sendSeq + 1) >>> 0;
    this.state.transferred += packet.length;
  }

  private receive(): Bytes {
    const { socket, rx, recvSeq } = this.state;
    const block = rx ? 16 : 8;
    const first = socketRead(socket, block);
    const key = rx && unbase64(rx.key),
      iv = rx && unbase64(rx.iv);
    const head = key && iv ? cryptoBytes("aesCTR", key, iv, first) : first;
    const length = new Cursor(head).int();
    if (length < 5 || length > maxPacket || (length + 4) % block)
      throw new SSHError("unavailable");
    const tail = socketRead(socket, length + 4 - block);
    const packet = concat(
      head,
      key && iv && tail.length
        ? cryptoBytes("aesCTR", key, growCounter(iv, 1), tail)
        : tail,
    );
    if (rx && iv) {
      const digest = socketRead(socket, 32);
      if (
        !cryptoVerify(
          "verifyHmac256",
          unbase64(rx.mac),
          concat(u32(recvSeq), packet),
          digest,
        )
      ) {
        throw new SSHError("unavailable");
      }
      rx.iv = base64(growCounter(iv, packet.length / block));
    }
    const padding = packet[4];
    if (padding < 4 || padding >= length - 1) throw new SSHError("unavailable");
    this.state.recvSeq = (recvSeq + 1) >>> 0;
    this.state.transferred += packet.length;
    return packet.subarray(5, packet.length - padding);
  }

  private exchange(serverInit?: Bytes) {
    const wasKeyed = !!this.state.session;
    const offeredKex = wasKeyed ? clientKex : [...clientKex, strictClient];
    const init = concat(
      bytes(20),
      cryptoBytes("random", 16),
      str(offeredKex.join(",")),
      str(hostKeys.join(",")),
      str(encryption),
      str(encryption),
      str(mac),
      str(mac),
      str("none"),
      str("none"),
      str(""),
      str(""),
      bytes(0),
      u32(0),
    );
    this.send(init);
    const peer = serverInit ?? this.receive();
    const offer = new Cursor(peer);
    if (offer.byte() !== 20) throw new SSHError("unavailable");
    offer.take(16);
    const keyExchanges = offer.label().split(",");
    const hostAlgorithms = offer.label().split(",");
    const agreedKex = clientKex.find((name) => keyExchanges.includes(name));
    const agreedHost = hostKeys.find((name) => hostAlgorithms.includes(name));
    if (!agreedKex || !agreedHost) throw new SSHError("unavailable");
    for (const expected of [encryption, encryption, mac, mac, "none", "none"]) {
      if (!offer.label().split(",").includes(expected))
        throw new SSHError("unavailable");
    }
    offer.string();
    offer.string();
    const guess = offer.byte() !== 0;
    offer.int();
    offer.finish();
    if (!wasKeyed) {
      this.state.strict = keyExchanges.includes(strictServer);
      if (
        this.state.strict &&
        (this.state.sendSeq !== 1 || this.state.recvSeq !== 1)
      )
        throw new SSHError("unavailable");
    }
    if (
      guess &&
      (keyExchanges[0] !== agreedKex || hostAlgorithms[0] !== agreedHost)
    )
      this.receive();

    const privateKey = cryptoBytes("random", 32);
    const publicKey = cryptoBytes("x25519Public", privateKey);
    this.send(concat(bytes(30), str(publicKey)));
    const reply = new Cursor(this.receive());
    if (reply.byte() !== 31) throw new SSHError("unavailable");
    const host = reply.string(),
      remotePublic = reply.string(),
      signature = new Cursor(reply.string());
    reply.finish();
    const secret = mpint(cryptoBytes("x25519Shared", privateKey, remotePublic));
    privateKey.fill(0);
    const hash = cryptoBytes(
      "sha256",
      concat(
        str(version),
        str(this.state.server),
        str(init),
        str(peer),
        str(host),
        str(publicKey),
        str(remotePublic),
        secret,
      ),
    );
    const publicHost = new Cursor(host);
    const publicAlgorithm = publicHost.label();
    if (signature.label() !== agreedHost) throw new SSHError("unavailable");
    const sig = signature.string();
    let verified = false;
    if (agreedHost === "ssh-ed25519" && publicAlgorithm === "ssh-ed25519") {
      verified = cryptoVerify("ed25519Verify", publicHost.string(), hash, sig);
    } else if (agreedHost === "rsa-sha2-256" && publicAlgorithm === "ssh-rsa") {
      const exponent = publicHost.string();
      verified = cryptoVerify(
        "rsa256Verify",
        publicHost.string(),
        exponent,
        hash,
        sig,
      );
    }
    if (!verified) throw new SSHError("unavailable");
    publicHost.finish();
    signature.finish();
    const fingerprint =
      "SHA256:" + base64(cryptoBytes("sha256", host)).replace(/=+$/, "");
    if (wasKeyed && this.state.fingerprint !== fingerprint)
      throw new SSHError("sftpChanged");
    this.state.fingerprint = fingerprint;
    if (!wasKeyed) this.state.session = base64(hash);
    const id = unbase64(this.state.session);
    const derive = (letter: string, length: number) =>
      base64(
        cryptoBytes("sha256", concat(secret, hash, utf8(letter), id)).subarray(
          0,
          length,
        ),
      );

    // OpenSSH strict KEX resets each direction after every NEWKEYS, including rekeys.
    this.send(bytes(21));
    this.state.tx = {
      iv: derive("A", 16),
      key: derive("C", 16),
      mac: derive("E", 32),
    };
    if (this.state.strict) this.state.sendSeq = 0;
    const newKeys = this.receive();
    if (newKeys.length !== 1 || newKeys[0] !== 21)
      throw new SSHError("unavailable");
    this.state.rx = {
      iv: derive("B", 16),
      key: derive("D", 16),
      mac: derive("F", 32),
    };
    if (this.state.strict) this.state.recvSeq = 0;
    this.state.transferred = 0;
    this.state.keyedAt = Date.now();
  }

  private packet(): Bytes {
    for (let i = 0; i < 128; i++) {
      const data = this.receive();
      const message = data[0];
      if (message === 20) {
        this.exchange(data);
        continue;
      }
      if (message === 2 || message === 4 || message === 7 || message === 53)
        continue;
      if (message === 1 || message === 96 || message === 97)
        throw new SSHError("unavailable");
      if (message === 80) {
        const request = new Cursor(data.subarray(1));
        request.string();
        if (request.byte()) this.send(bytes(82));
        continue;
      }
      if (message === 93) {
        const adjust = new Cursor(data.subarray(1));
        if (adjust.int() !== 0) throw new SSHError("unavailable");
        this.state.peerWindow += adjust.int();
        adjust.finish();
        if (this.state.peerWindow > 0xffffffff)
          throw new SSHError("unavailable");
        continue;
      }
      if (message === 98) {
        const request = new Cursor(data.subarray(1));
        if (request.int() !== 0) throw new SSHError("unavailable");
        request.string();
        if (request.byte())
          this.send(concat(bytes(100), u32(this.state.channel)));
        continue;
      }
      if (message === 95) {
        const extended = new Cursor(data.subarray(1));
        if (extended.int() !== 0) throw new SSHError("unavailable");
        extended.int();
        this.consumeWindow(extended.string().length);
        continue;
      }
      return data;
    }
    throw new SSHError("unavailable");
  }

  authenticate(signIn: SignIn) {
    this.send(concat(bytes(5), str("ssh-userauth")));
    const service = new Cursor(this.packet());
    if (service.byte() !== 6 || service.label() !== "ssh-userauth")
      throw new SSHError("signin");
    service.finish();
    const userAuth = concat(bytes(50), str(signIn.user), str("ssh-connection"));
    if (signIn.privateKey) {
      const identity = loadIdentity(signIn.privateKey, signIn.passphrase ?? "");
      const request = concat(
        userAuth,
        str("publickey"),
        bytes(1),
        str(identity.algorithm),
        str(identity.publicKey),
      );
      const signature = identity.sign(
        concat(str(unbase64(this.state.session)), request),
      );
      this.send(
        concat(request, str(concat(str(identity.algorithm), str(signature)))),
      );
    } else if (signIn.password) {
      this.send(
        concat(userAuth, str("password"), bytes(0), str(signIn.password)),
      );
    } else {
      throw new SSHError("signin");
    }
    if (this.packet()[0] !== 52) throw new SSHError("signin");

    this.send(
      concat(
        bytes(90),
        str("session"),
        u32(0),
        u32(channelWindow),
        u32(channelPacket),
      ),
    );
    const channel = new Cursor(this.packet());
    if (channel.byte() !== 91 || channel.int() !== 0)
      throw new SSHError("unavailable");
    this.state.channel = channel.int();
    this.state.peerWindow = channel.int();
    this.state.peerPacket = channel.int();
    channel.finish();
    if (!this.state.peerPacket) throw new SSHError("unavailable");
    this.send(
      concat(
        bytes(98),
        u32(this.state.channel),
        str("subsystem"),
        bytes(1),
        str("sftp"),
      ),
    );
    const subsystem = new Cursor(this.packet());
    if (subsystem.byte() !== 99 || subsystem.int() !== 0)
      throw new SSHError("unavailable");
    subsystem.finish();
  }

  writeData(data: Bytes) {
    if (
      this.state.transferred > rekeyBytes ||
      Date.now() - this.state.keyedAt > 30 * 60000
    )
      this.exchange();
    let offset = 0;
    while (offset < data.length) {
      const length = Math.min(
        data.length - offset,
        this.state.peerWindow,
        this.state.peerPacket,
        channelPacket,
      );
      if (!length) throw new SSHError("unavailable");
      this.send(
        concat(
          bytes(94),
          u32(this.state.channel),
          str(data.subarray(offset, offset + length)),
        ),
      );
      this.state.peerWindow -= length;
      offset += length;
    }
  }

  private consumeWindow(length: number) {
    if (length > this.state.window || length > channelPacket)
      throw new SSHError("unavailable");
    this.state.window -= length;
    if (this.state.window < channelWindow / 2) {
      this.send(
        concat(
          bytes(93),
          u32(this.state.channel),
          u32(channelWindow - this.state.window),
        ),
      );
      this.state.window = channelWindow;
    }
  }

  readData(): Bytes {
    const message = new Cursor(this.packet());
    if (message.byte() !== 94 || message.int() !== 0)
      throw new SSHError("unavailable");
    const data = message.string();
    message.finish();
    this.consumeWindow(data.length);
    return data;
  }
}
