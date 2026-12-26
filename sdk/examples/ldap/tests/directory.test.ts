import { deepStrictEqual, equal, throws } from "node:assert/strict";
import { test } from "node:test";
import { encode } from "../src/ber";
import { maxGroups, type Directory, type Entry } from "../src/directory";
import { compileFilter, escapeFilter } from "../src/filter";
import {
  adGroups,
  exactFilter,
  openLDAPGroups,
  resolve,
  storedID,
} from "../src/identity";

function entry(dn: string, attrs: Record<string, string[]>): Entry {
  return {
    dn,
    attributes: new Map(
      Object.entries(attrs).map(([key, values]) => [
        key.toLowerCase(),
        values.map(encode),
      ]),
    ),
  };
}

test("login input stays inside escaped assertions", () => {
  const filter = exactFilter(
    { login: "uid", userFilter: "(cn={username})", accountType: "" },
    "a*)(x=\0",
  );
  equal(filter, "(&(uid=a\\2a\\29\\28x=\\00)(cn=a\\2a\\29\\28x=\\00))");
  equal(compileFilter(filter)[0], 0xa0);
  deepStrictEqual(
    [...compileFilter("(cn=a*b)")],
    [0xa4, 12, 4, 2, 99, 110, 48, 6, 0x80, 1, 97, 0x82, 1, 98],
  );
  equal(escapeFilter(Uint8Array.of(0, 255, 42)), "\\00\\ff\\2a");
});

test("AD GUID is converted from directory byte order", () => {
  const user: Entry = {
    dn: "cn=user,dc=example",
    attributes: new Map([
      [
        "objectguid",
        [
          Uint8Array.of(
            0x33,
            0x22,
            0x11,
            0,
            0x55,
            0x44,
            0x77,
            0x66,
            0x88,
            0x99,
            0xaa,
            0xbb,
            0xcc,
            0xdd,
            0xee,
            0xff,
          ),
        ],
      ],
    ]),
  };
  equal(storedID(user, "objectGUID"), "00112233-4455-6677-8899-aabbccddeeff");
});

test("OpenLDAP walks both memberOf and reverse membership without looping", () => {
  const user = entry("uid=viewer,dc=example", {
    memberOf: ["cn=child,dc=example"],
  });
  const child = entry("cn=child,dc=example", { member: [user.dn] });
  const parent = entry("cn=parent,dc=example", {
    member: [child.dn],
    memberOf: [child.dn],
  });
  const directory: Directory = {
    bind: () => 0,
    close: () => {},
    search: (base, scope, _limit, filter) =>
      [child, parent].filter((group) =>
        scope === 0
          ? group.dn === base
          : filter.includes(
              "(member=" +
                escapeFilter(
                  new TextDecoder().decode(group.attributes.get("member")![0]),
                ) +
                ")",
            ),
      ),
  };
  const groups = openLDAPGroups(
    { groupBase: "dc=example", groupFilter: "(objectClass=groupOfNames)" },
    directory,
    user,
    ["memberOf"],
  );
  deepStrictEqual(
    groups.map((group) => group.dn),
    [child.dn, parent.dn],
  );
});

test("OpenLDAP rejects excessive nesting without partial groups", () => {
  const user = entry("uid=viewer,dc=example", {});
  const groups = Array.from({ length: 13 }, (_, i) =>
    entry("cn=" + i + ",dc=example", {}),
  );
  const members = [user, ...groups];
  const d: Directory = {
    bind: () => 0,
    close: () => {},
    search: (_base, _scope, _limit, filter) =>
      groups.filter((_, i) =>
        filter.includes("(member=" + members[i].dn + ")"),
      ),
  };
  throws(() =>
    openLDAPGroups(
      { groupBase: "dc=example", groupFilter: "(objectClass=groupOfNames)" },
      d,
      user,
      [],
    ),
  );
});

test("empty passwords never read settings, load secrets, or dial", () => {
  const unexpected = () => {
    throw new Error("unexpected host operation");
  };
  deepStrictEqual(
    resolve(
      "verify",
      { username: "owner", password: "" },
      unexpected,
      unexpected,
      unexpected,
    ),
    { active: false },
  );
});

test("OpenLDAP folds DN case and searches an unmatched memberOf DN once", () => {
  const settings = {
    groupBase: "ou=groups,dc=example",
    groupFilter: "(objectClass=groupOfNames)",
  };
  const user = entry("uid=viewer,dc=example", {
    memberOf: [
      "cn=TEAM,ou=Groups,dc=example",
      "cn=Missing,ou=groups,dc=example",
    ],
  });
  const group = entry("cn=Team,ou=groups,dc=example", {
    memberOf: [
      "cn=team,ou=groups,dc=example",
      "cn=MISSING,ou=groups,dc=example",
    ],
  });
  const lookedUp: string[] = [];
  const d: Directory = {
    bind: () => 0,
    close: () => {},
    search: (base, scope, _limit, filter) => {
      if (scope === 0) {
        lookedUp.push(base);
        return [];
      }
      return filter.includes("(member=" + user.dn + ")")
        ? [group]
        : [entry("CN=TEAM,OU=GROUPS,DC=EXAMPLE", {})];
    },
  };
  deepStrictEqual(openLDAPGroups(settings, d, user, ["memberOf"]), [group]);
  deepStrictEqual(lookedUp, ["cn=Missing,ou=groups,dc=example"]);
});

test("OpenLDAP bounds total searches even when every memberOf misses", () => {
  const maxSearches = 2 * (maxGroups + 1);
  const user = entry("uid=viewer,dc=example", {
    memberOf: Array.from(
      { length: maxSearches + 1 },
      (_, i) => `cn=group-${i},ou=groups,dc=example`,
    ),
  });
  let searches = 0;
  const d: Directory = {
    bind: () => 0,
    close: () => {},
    search: () => {
      searches++;
      return [];
    },
  };
  throws(
    () =>
      openLDAPGroups(
        {
          groupBase: "ou=groups,dc=example",
          groupFilter: "(objectClass=groupOfNames)",
        },
        d,
        user,
        [],
      ),
    /Invalid directory data/,
  );
  equal(searches, maxSearches);
});

test("Active Directory rejects primary and membership groups outside the group base", () => {
  const user = entry("cn=viewer,dc=example", { primaryGroupID: ["513"] });
  user.attributes.set("objectsid", [
    Uint8Array.of(1, 1, 0, 0, 0, 0, 0, 5, 1, 0, 0, 0),
  ]);
  const outside = entry("cn=group,ou=other,dc=example", {});
  for (const outsideOnSearch of [1, 2]) {
    let searches = 0;
    const d: Directory = {
      bind: () => 0,
      close: () => {},
      search: () => (++searches === outsideOnSearch ? [outside] : []),
    };
    throws(
      () =>
        adGroups(
          {
            groupBase: "ou=groups,dc=example",
            groupFilter: "(objectClass=group)",
          },
          d,
          user,
          [],
        ),
      /Invalid directory data/,
    );
    equal(searches, outsideOnSearch);
  }
});
