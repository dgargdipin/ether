import type { FieldDef, FieldGroup } from "../pages/settings/SchemaForm";
import { explainEntry } from "./explain";

/**
 * A field listed in a group's `more` whose explain entry says "essential" is
 * shown with the group's main fields, not behind "More options". Fields with
 * no entry stay where the schema put them.
 */
export function isLifted(f: FieldDef, scope: string | undefined): boolean {
  return (
    f.kind !== "group" && f.kind !== "hidden" && explainEntry(f.key, scope)?.tier === "essential"
  );
}

/** The group's main fields (with lifted ones appended) and what stays under "More options". */
export function splitGroup(
  g: FieldGroup,
  scope: string | undefined,
): { fields: FieldDef[]; more: FieldDef[] } {
  const more = g.more ?? [];
  const lifted = more.filter((f) => isLifted(f, scope));
  if (!lifted.length) return { fields: g.fields, more };
  return { fields: [...g.fields, ...lifted], more: more.filter((f) => !lifted.includes(f)) };
}
