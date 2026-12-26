export interface ListedEntry {
  path: string;
  directory: boolean;
  size: number;
  modified: number;
  tag: string;
}

export interface ListingHost {
  http: {
    fetch(request: {
      url: string;
      method: string;
      headers: Record<string, string>;
      body: string;
      timeoutMs: number;
      httpBasicAuth: typeof auth;
    }): { status: number; body: string };
  };
}

export const auth = {
  addressSetting: "webdavAddress",
  usernameSecret: "webdavUser",
  passwordSecret: "webdavPassword",
  allowPrivateHttp: true,
};

export const maxDirectoryEntries = 2000;

export class ListingError extends Error {
  constructor(
    readonly reason: "address" | "folders" | "signin" | "unavailable" | "large",
  ) {
    super(reason);
  }
}

export function segments(path: string): string[] {
  const parts = path.replace(/^\/+|\/+$/g, "").split("/");
  if (parts.length === 1 && parts[0] === "") return [];
  if (parts.some((part) => !safeSegment(part)))
    throw new ListingError("folders");
  return parts;
}

function safeSegment(part: string): boolean {
  for (let depth = 0; depth < 4; depth++) {
    if (
      !part ||
      part === "." ||
      part === ".." ||
      /[/\\\u0000-\u001f\u007f]/.test(part)
    )
      return false;
    let decoded: string;
    try {
      decoded = decodeURIComponent(part);
    } catch {
      return true;
    }
    if (decoded === part) return true;
    part = decoded;
  }
  return false;
}

export function shareAddress(raw: string): string {
  const match =
    /^(https?):\/\/(\[[0-9a-fA-F:]+\]|[a-zA-Z0-9.-]+)(:\d{1,5})?(\/[^?#]*)?$/.exec(
      raw.trim(),
    );
  if (
    !match ||
    (match[3] && (+match[3].slice(1) < 1 || +match[3].slice(1) > 65535))
  ) {
    throw new ListingError("address");
  }
  const [, scheme, host, port = "", path = ""] = match;
  let parts: string[];
  try {
    parts = segments(path).map((part) => decodeURIComponent(part));
    if (parts.some((part) => !safeSegment(part))) throw new Error();
  } catch {
    throw new ListingError("address");
  }
  const normalizedPort =
    (scheme === "https" && +port.slice(1) === 443) ||
    (scheme === "http" && +port.slice(1) === 80) ||
    !port
      ? ""
      : `:${+port.slice(1)}`;
  return `${scheme}://${host.toLowerCase()}${normalizedPort}/${parts.map(encodeURIComponent).join("/")}`.replace(
    /\/+$/,
    "",
  );
}

export function mediaURL(address: string, relativePath: string): string {
  return `${address}/${segments(relativePath).map(encodeURIComponent).join("/")}`;
}

interface Element {
  name: string;
  children: Element[];
  text: string;
}

function decodeXML(text: string): string {
  return text.replace(
    /&(#[xX][0-9a-fA-F]+|#\d+|amp|lt|gt|quot|apos);/g,
    (_, entity: string) => {
      if (entity.startsWith("#")) {
        const point =
          entity[1].toLowerCase() === "x"
            ? parseInt(entity.slice(2), 16)
            : Number(entity.slice(1));
        if (
          point < 1 ||
          point > 0x10ffff ||
          (point >= 0xd800 && point <= 0xdfff)
        )
          throw new ListingError("unavailable");
        return String.fromCodePoint(point);
      }
      return { amp: "&", lt: "<", gt: ">", quot: '"', apos: "'" }[entity] ?? "";
    },
  );
}

function xmlTree(xml: string): Element {
  if (!xml || xml.length > 2_000_000) throw new ListingError("large");
  const root: Element = { name: "", children: [], text: "" };
  const stack = [root];
  const tokens =
    /<!--[\s\S]*?-->|<!\[CDATA\[([\s\S]*?)\]\]>|<\?[\s\S]*?\?>|<\/?([\w.:-]+)(?:\s(?:[^<>"']|"[^"]*"|'[^']*')*)?\/?>|[^<]+/gy;
  let nodes = 0;
  let offset = 0;
  while (offset < xml.length) {
    const match = tokens.exec(xml);
    if (!match) throw new ListingError("unavailable");
    offset = tokens.lastIndex;
    const [token, cdata, name] = match;
    const parent = stack[stack.length - 1];
    if (cdata !== undefined) {
      parent.text += cdata;
    } else if (name) {
      if (token.startsWith("</")) {
        if (stack.length === 1 || parent.name !== name)
          throw new ListingError("unavailable");
        stack.pop();
        continue;
      }
      if (++nodes > 50_000 || stack.length > 24)
        throw new ListingError("large");
      const node = { name, children: [], text: "" };
      parent.children.push(node);
      if (!token.endsWith("/>")) stack.push(node);
    } else if (token[0] !== "<") {
      parent.text += decodeXML(token);
    }
  }
  if (stack.length !== 1 || root.children.length !== 1)
    throw new ListingError("unavailable");
  return root.children[0];
}

function named(element: Element, name: string): boolean {
  return element.name === name || element.name.endsWith(`:${name}`);
}
const child = (element: Element, name: string) =>
  element.children.find((entry) => named(entry, name));

const requestBody =
  '<?xml version="1.0" encoding="UTF-8"?><d:propfind xmlns:d="DAV:"><d:prop>' +
  "<d:resourcetype/><d:getcontentlength/><d:getlastmodified/><d:getetag/>" +
  "</d:prop></d:propfind>";

export function listDirectory(
  host: ListingHost,
  address: string,
  directory: string,
  timeoutMs = 4000,
): ListedEntry[] {
  const prefix = directory ? `${mediaURL(address, directory)}/` : `${address}/`;
  const { status, body } = host.http.fetch({
    url: prefix,
    method: "PROPFIND",
    headers: { Depth: "1", "Content-Type": "application/xml; charset=utf-8" },
    body: requestBody,
    timeoutMs,
    httpBasicAuth: auth,
  });
  if (status === 401 || status === 403) throw new ListingError("signin");
  if (status === 404) throw new ListingError("folders");
  if (status !== 207) throw new ListingError("unavailable");
  const result = xmlTree(body);
  if (!named(result, "multistatus")) throw new ListingError("unavailable");
  const origin = /^https?:\/\/[^/]+/.exec(address)![0];
  const entries = new Map<string, ListedEntry>();
  let listedCollection = false;
  for (const entry of result.children) {
    if (!named(entry, "response")) continue;
    const href = child(entry, "href")?.text.trim();
    if (!href || /[?#]/.test(href) || href.startsWith("//")) continue;
    const absolute = href.startsWith("/")
      ? origin + href
      : /^https?:\/\//i.test(href)
        ? href
        : prefix + href;
    let canonical: string;
    try {
      canonical = shareAddress(absolute);
    } catch {
      continue;
    }
    const self = canonical === prefix.replace(/\/$/, "");
    if (!self && !canonical.startsWith(prefix)) continue;
    const encoded = canonical.slice(prefix.length);
    if (!self && (!encoded || encoded.includes("/"))) continue;
    const file = decodeURIComponent(encoded);
    const props = entry.children
      .filter(
        (node) =>
          named(node, "propstat") &&
          /\s200(?:\s|$)/.test(child(node, "status")?.text ?? ""),
      )
      .flatMap((node) => child(node, "prop")?.children ?? []);
    const prop = (name: string) => props.find((node) => named(node, name));
    const type = prop("resourcetype");
    if (!type) throw new ListingError("unavailable");
    if (self) {
      listedCollection = !!child(type, "collection");
      continue;
    }
    const size = Number(prop("getcontentlength")?.text ?? 0);
    const modified = Date.parse(prop("getlastmodified")?.text ?? "");
    const path = directory ? `${directory}/${file}` : file;
    if (
      file.startsWith(".") ||
      ["@eaDir", "#recycle", "#snapshot", "lost+found"].includes(file)
    )
      continue;
    entries.set(path, {
      path,
      directory: !!child(type, "collection"),
      size: Number.isSafeInteger(size) && size > 0 ? size : 0,
      modified: Number.isFinite(modified) ? Math.floor(modified / 1000) : 0,
      tag: (prop("getetag")?.text ?? "").slice(0, 256),
    });
    if (entries.size > maxDirectoryEntries) throw new ListingError("large");
  }
  if (!listedCollection) throw new ListingError("unavailable");
  return [...entries.values()].sort((left, right) =>
    left.path < right.path ? -1 : left.path > right.path ? 1 : 0,
  );
}
