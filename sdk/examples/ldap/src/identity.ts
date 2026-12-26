import { decode, invalid } from "./ber";
import {
  connect,
  maxGroups,
  raw,
  text,
  values,
  type Directory,
  type Entry,
} from "./directory";
import { dnKey, parseDN, withinBase } from "./dn";
import { compileFilter, escapeFilter } from "./filter";

const uuidPattern =
  /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const noUUID = "00000000-0000-0000-0000-000000000000";
const loginAttribute = /^[A-Za-z][A-Za-z0-9-]*$/;
const substitution = "{username}";

type IDAttribute = "objectGUID" | "entryUUID";

interface Settings {
  address: string;
  startTLS: boolean;
  ad: boolean;
  bindDN: string;
  userBase: string;
  groupBase: string;
  login: string;
  name: string;
  email: string;
  id: IDAttribute;
  userFilter: string;
  groupFilter: string;
  accountType: string;
}

function parseSettings(settings: Record<string, unknown>): Settings {
  const get = (key: string) =>
    typeof settings[key] === "string" ? settings[key].trim() : "";
  const match =
    /^(ldap|ldaps):\/\/(\[[a-f0-9:.]+\]|[a-z0-9._-]+)(?::([0-9]+))?\/?$/i.exec(
      get("directoryAddress"),
    );
  if (!match) invalid();
  const startTLS = match[1].toLowerCase() === "ldap";
  const port = Number(match[3] ?? (startTLS ? 389 : 636));
  if (port < 1 || port > 65535) invalid();
  const preset = get("preset") || "ad";
  if (preset !== "ad" && preset !== "openldap") invalid();
  const ad = preset === "ad";
  const requestedID = get("idAttribute") || "auto";
  const id =
    requestedID === "auto" ? (ad ? "objectGUID" : "entryUUID") : requestedID;
  if (id !== "objectGUID" && id !== "entryUUID") invalid();
  const userBase = get("userBase");
  const s: Settings = {
    address: match[2] + ":" + port,
    startTLS,
    ad,
    id,
    userBase,
    bindDN: get("bindDN"),
    groupBase: get("groupBase") || userBase,
    login: get("loginAttribute") || (ad ? "sAMAccountName" : "uid"),
    name: get("nameAttribute") || (ad ? "displayName" : "cn"),
    email: get("emailAttribute") || "mail",
    userFilter: get(ad ? "adUserFilter" : "openLDAPUserFilter"),
    accountType: ad
      ? "(&(objectCategory=person)(objectClass=user))"
      : "(objectClass=inetOrgPerson)",
    groupFilter:
      get(ad ? "adGroupFilter" : "openLDAPGroupFilter") ||
      (ad
        ? "(objectClass=group)"
        : "(|(objectClass=groupOfNames)(objectClass=groupOfUniqueNames))"),
  };
  for (const dn of [s.bindDN, s.userBase, s.groupBase]) parseDN(dn);
  if (![s.login, s.name, s.email].every((name) => loginAttribute.test(name)))
    invalid();
  compileFilter(exactFilter(s, "example"));
  compileFilter(s.groupFilter);
  return s;
}

export function exactFilter(
  s: Pick<Settings, "login" | "userFilter" | "accountType">,
  username: string,
): string {
  const escaped = escapeFilter(username);
  return (
    "(&(" +
    s.login +
    "=" +
    escaped +
    ")" +
    (s.userFilter
      ? s.userFilter.split(substitution).join(escaped)
      : s.accountType) +
    ")"
  );
}

function guidByteOrder(bytes: Uint8Array): Uint8Array {
  if (bytes.length !== 16) invalid();
  return Uint8Array.from(
    [3, 2, 1, 0, 5, 4, 7, 6, 8, 9, 10, 11, 12, 13, 14, 15],
    (i) => bytes[i],
  );
}

export function storedID(entry: Entry, attr: IDAttribute): string {
  let id: string;
  if (attr === "objectGUID") {
    const hex = [...guidByteOrder(raw(entry, attr))]
      .map((b) => b.toString(16).padStart(2, "0"))
      .join("");
    id = [
      hex.slice(0, 8),
      hex.slice(8, 12),
      hex.slice(12, 16),
      hex.slice(16, 20),
      hex.slice(20),
    ].join("-");
  } else {
    id = text(entry, attr).toLowerCase();
  }
  if (!uuidPattern.test(id) || id === noUUID) invalid();
  return id;
}

function idAssertion(id: string, attr: IDAttribute): string {
  if (!uuidPattern.test(id)) invalid();
  if (attr === "entryUUID") return "(entryUUID=" + id + ")";
  const bytes = Uint8Array.from(id.replace(/-/g, "").match(/../g)!, (part) =>
    parseInt(part, 16),
  );
  const escaped = [...guidByteOrder(bytes)]
    .map((byte) => "\\" + byte.toString(16).padStart(2, "0"))
    .join("");
  return "(objectGUID=" + escaped + ")";
}

function uint32(value: string): number {
  if (!/^\d+$/.test(value) || Number(value) > 0xffffffff) invalid();
  return Number(value);
}

export function adGroups(
  s: Pick<Settings, "groupBase" | "groupFilter">,
  d: Directory,
  user: Entry,
  attrs: string[],
): Entry[] {
  const chain = (dn: string) =>
    "(member:1.2.840.113556.1.4.1941:=" + escapeFilter(dn) + ")";
  const sid = raw(user, "objectSid").slice();
  if (sid.length < 12 || !sid[1] || sid.length !== 8 + 4 * sid[1]) invalid();
  new DataView(sid.buffer).setUint32(
    sid.length - 4,
    uint32(text(user, "primaryGroupID")),
    true,
  );
  const primary = "(objectSid=" + escapeFilter(sid) + ")";
  const group = d.search(
    s.groupBase,
    2,
    1,
    "(&(objectClass=group)" + primary + ")",
    ["1.1"],
  )[0];
  const base = parseDN(s.groupBase);
  if (group && !withinBase(parseDN(group.dn), base)) invalid();
  const membership = group
    ? "(|" + chain(user.dn) + primary + chain(group.dn) + ")"
    : chain(user.dn);
  const groups = d.search(
    s.groupBase,
    2,
    maxGroups,
    "(&" + s.groupFilter + membership + ")",
    attrs,
  );
  for (const entry of groups) {
    if (!withinBase(parseDN(entry.dn), base)) invalid();
  }
  return groups;
}

export function openLDAPGroups(
  s: Pick<Settings, "groupBase" | "groupFilter">,
  d: Directory,
  user: Entry,
  attrs: string[],
): Entry[] {
  const base = parseDN(s.groupBase);
  const seen = new Set<string>();
  const checked = new Set<string>();
  // Leave room for one membership search and one memberOf lookup per group.
  const maxSearches = 2 * (maxGroups + 1);
  let searches = 0;
  const search: Directory["search"] = (...args) => {
    if (searches >= maxSearches) invalid();
    searches++;
    return d.search(...args);
  };
  const groups: Entry[] = [];
  let queue = [user];
  for (let depth = 0; queue.length; depth++) {
    const next: Entry[] = [];
    const add = (entry: Entry) => {
      const dn = parseDN(entry.dn);
      if (!withinBase(dn, base)) invalid();
      const key = dnKey(dn, true);
      if (seen.has(key)) return;
      if (depth >= 12 || groups.length >= maxGroups) invalid();
      seen.add(key);
      groups.push(entry);
      next.push(entry);
    };
    for (const member of queue) {
      const v = escapeFilter(member.dn);
      const filter =
        "(&" + s.groupFilter + "(|(member=" + v + ")(uniqueMember=" + v + ")))";
      for (const parent of search(s.groupBase, 2, maxGroups, filter, attrs))
        add(parent);
      for (const entry of values(member, "memberOf")) {
        const rawDN = decode(entry);
        const dn = parseDN(rawDN);
        const key = dnKey(dn, true);
        if (seen.has(key) || checked.has(key) || !withinBase(dn, base))
          continue;
        checked.add(key);
        const found = search(rawDN, 0, 1, s.groupFilter, attrs)[0];
        if (found) add(found);
      }
    }
    queue = next;
  }
  return groups;
}

const inactive = { active: false };

export function resolve(
  operation: "verify" | "find" | "lookup",
  input: { username?: unknown; password?: unknown; externalId?: unknown },
  getSettings: () => Record<string, unknown>,
  getBindPassword: () => string,
  openDirectory = connect,
) {
  const username = typeof input.username === "string" ? input.username : "";
  const password =
    typeof input.password === "string" && operation === "verify"
      ? input.password
      : "";
  if (
    operation !== "lookup" &&
    (!username.trim() || (operation === "find" && username.length > 128))
  )
    return inactive;
  if (operation === "verify" && !password) return inactive;
  const s = parseSettings(getSettings());
  const assertion =
    operation === "lookup"
      ? idAssertion(
          typeof input.externalId === "string" ? input.externalId : "",
          s.id,
        )
      : "";
  const filter = !assertion
    ? exactFilter(s, username)
    : s.userFilter.includes(substitution)
      ? assertion
      : "(&" + (s.userFilter || s.accountType) + assertion + ")";
  const bindPassword = getBindPassword();
  if (!bindPassword) invalid();
  const d = openDirectory(s.address, s.startTLS, s.ad);
  try {
    if (d.bind(s.bindDN, bindPassword) !== 0) invalid();
    const attrs = [
      ...new Set(
        [
          s.login,
          s.id,
          s.name,
          s.email,
          ...(s.ad
            ? ["userAccountControl", "objectSid", "primaryGroupID"]
            : ["memberOf"]),
        ].map((attr) => attr.toLowerCase()),
      ),
    ];
    const users = d.search(s.userBase, 2, 2, filter, attrs);
    if (!users.length || (users.length > 1 && !assertion)) return inactive;
    if (users.length !== 1) invalid();
    const [user] = users;
    if (!withinBase(parseDN(user.dn), parseDN(s.userBase))) invalid();
    if (assertion && s.userFilter.includes(substitution)) {
      const login = text(user, s.login);
      if (!login) invalid();
      if (
        !d.search(
          user.dn,
          0,
          1,
          "(&" + assertion + exactFilter(s, login) + ")",
          ["1.1"],
        ).length
      )
        return inactive;
    }
    if (password) {
      const verifier = openDirectory(s.address, s.startTLS, s.ad);
      try {
        const result = verifier.bind(user.dn, password);
        if (result === 49) return inactive;
        if (result !== 0) invalid();
      } finally {
        verifier.close();
      }
    }
    const externalId = storedID(user, s.id);
    if (s.ad && uint32(text(user, "userAccountControl")) & 2) {
      return password ? { active: false, externalId } : inactive;
    }
    const groupID = s.ad ? "objectGUID" : "entryUUID";
    const groupAttrs = ["cn", groupID];
    const entries = s.ad
      ? adGroups(s, d, user, groupAttrs)
      : openLDAPGroups(s, d, user, [...groupAttrs, "memberOf"]);
    const groups = new Map<string, { id: string; name: string }>();
    for (const entry of entries) {
      const id = storedID(entry, groupID);
      if (!groups.has(id)) groups.set(id, { id, name: text(entry, "cn") });
    }
    return {
      active: true,
      externalId,
      displayName: text(user, s.name),
      email: text(user, s.email),
      groups: [...groups.values()].sort((a, b) =>
        a.id < b.id ? -1 : a.id > b.id ? 1 : 0,
      ),
    };
  } finally {
    d.close();
  }
}
