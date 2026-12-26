# LDAP and Active Directory sign-in

Requires Ether 0.4.2 or later. Install the package from Plugins when it becomes
available, or upload an Ether package built from this folder. Ether connects to
the directory directly on Linux, Docker, Windows and macOS. The package supplies
the settings form and implements the private sign-in routes in its hosted handler.

## Set up the directory connection

1. Choose Active Directory or OpenLDAP. The account and group filters start
   with values for the selected directory. Edit them only if your directory
   uses different account or group types.
2. Enter the directory address. Use `ldap://directory.example` for StartTLS
   (port 389) or `ldaps://directory.example` for TLS from the start (port 636).
   Include a port if yours is different. Approve the exact server name and port under **Approved addresses** in the
   plugin settings, for example `directory.example.com:636`. If a fully qualified
   name points to a private IP, enter the private IP with the same port as well. If Ether runs in Docker, the
   address needs to be reachable from inside the container.
3. If the server certificate comes from your own certificate authority, paste
   its PEM certificate into **Trusted certificate**. **Skip certificate checks
   (insecure)** allows a connection with an unverified certificate. Both
   connection modes require encryption before Ether sends credentials.
4. Enter the full directory name (DN) and password of a read-only directory
   search account. It needs to read users, groups and their membership
   attributes. Ether saves the search account password as a secret.
5. Enter the account and group search bases, for example
   `ou=People,dc=example,dc=org` and `ou=Groups,dc=example,dc=org`. An empty
   group base uses the account base. Use a base that covers the groups you want
   Ether to use for access.
6. Under **Viewers → Access**, add this provider and set the order of your
   group-to-access mappings. Use group names or UUIDs. A UUID keeps the
   mapping valid after a rename. If more than one group shares a name, use its
   UUID. An owner can link an existing viewer from **Viewers → People →
   Actions → Link to directory account**.

## Directory attributes

| | Active Directory | OpenLDAP |
| --- | --- | --- |
| Sign-in name | `sAMAccountName` | `uid` |
| Permanent account ID | `objectGUID` | `entryUUID` |
| Display name | `displayName` | `cn` |
| Email | `mail` | `mail` |

Use the fields in the table unless your directory uses different names. Keep the
permanent account ID setting the same after linking viewers. When entering a
custom account filter, use `{username}` to insert the sign-in name as an escaped
LDAP value. Ether also requires an exact match on the sign-in name field.

Active Directory uses its transitive group matching rule and reads the primary
group when it is within the group search base. OpenLDAP follows `memberOf` and
searches for groups with matching `member` or `uniqueMember` values. OpenLDAP
traversal is limited to 12 levels. Both presets return up to 256 effective
groups. A directory failure or exceeded limit makes sign-in temporarily
unavailable. Existing sessions follow Ether's sign-in refresh policy.

The Active Directory disabled flag is checked after a successful password bind.
Active Directory usually rejects a disabled account at bind time. In that case,
sign-in receives the same response as a bad password, while refresh checks the
flag using the search account and removes access.

## Central lab proof

Use disposable OpenLDAP and Samba AD directories and an isolated Ether instance
in the lab. Build and install the same package artifact on Linux/Docker, Windows
and macOS. Confirm it installs and enables without a companion service.

- Capture the install permission and address approval. Attempt to sign in before
  approving the directory, after approving it, and after revoking approval.
  With the generic host harness, request a different port and the metadata
  address `169.254.169.254:80` without an exact owner grant. Both must be refused
  before opening a socket.
- Connect to OpenLDAP using StartTLS and to Samba AD using LDAPS. Exercise a
  trusted private CA, an untrusted certificate, and the explicit insecure
  setting. Verify that missing or revoked network permission prevents a
  connection and that an unavailable server times out. Confirm neither password
  appears in plugin diagnostics.
- For each preset, sign in with a valid account. Try a wrong password, an empty
  password, a filter metacharacter payload and an ambiguous login. Confirm an
  exact owner lookup succeeds and an ambiguous or absent lookup yields no match.
- Map both a direct group and a parent group to viewer access. Verify effective
  group order and membership changes on refresh. Cover a reverse membership
  search without `memberOf` on OpenLDAP, and the matching rule and primary
  group on Samba AD. Try a domain-root search base as well as an OU base.
- Link an existing viewer and verify its history and devices remain attached
  after a rename and sign-in under the new login. Remove access by disabling the
  Samba account and by deleting the OpenLDAP account. Confirm a directory outage
  is reported separately from a disabled or missing account. Unlink and check
  that local sign-in is restored.
- Exercise the existing remote sign-in provider path and the normal local owner
  sign-in on the integrated branch.

The hosted package fixture covers the handler. Fake-directory tests live in
`tests/directory.test.ts`.
