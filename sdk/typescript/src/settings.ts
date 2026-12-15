/**
 * Settings schema decoding and validation (SPEC §5.5).
 * Mirrors internal/plugins/manifest.go and internal/plugins/install.go.
 */

import type { SettingField, SettingsSchema } from "./types.ts";
import { lintCopy } from "./i18n.ts";

const ALLOWED_KINDS = new Set([
  "group",
  "text",
  "secret",
  "duration",
  "readonly",
  "number",
  "bool",
  "select",
  "list",
  "bytes",
  "hidden",
  "multiSelect",
  "orderedList",
  "textarea",
  "color",
  "rows",
  "language",
  "viewer",
  "collection",
  "folder",
  "url",
  "title",
]);

export interface DecodedSettings<S> {
  settings: S;
  errors: Record<string, string>;
}

function fieldKey(obj: Record<string, unknown>): string {
  for (const key of ["key", "name", "id", "field"]) {
    const value = obj[key];
    if (typeof value === "string" && value) return value;
  }
  return "";
}

function settingField(key: string, obj: Record<string, unknown>): SettingField {
  return {
    key,
    kind: obj.kind as SettingField["kind"],
    label: typeof obj.label === "string" ? obj.label : undefined,
    hint: typeof obj.hint === "string" ? obj.hint : undefined,
    required: obj.required === true,
    default: obj.default,
    min: typeof obj.min === "number" ? obj.min : undefined,
    max: typeof obj.max === "number" ? obj.max : undefined,
  };
}

function record(value: unknown): value is Record<string, unknown> {
  return !!value && typeof value === "object" && !Array.isArray(value);
}

function visitFields(
  schema: unknown,
  visit: (field: SettingField, definition: Record<string, unknown>) => void,
): void {
  if (!record(schema)) return;
  const leaf = (key: string, obj: Record<string, unknown>) => {
    if (
      key &&
      typeof obj.kind === "string" &&
      obj.kind &&
      obj.kind !== "group"
    ) {
      visit(settingField(key, obj), obj);
    }
  };
  for (const container of ["fields", "groups"]) {
    const entries = schema[container];
    if (!Array.isArray(entries)) continue;
    for (const entry of entries) {
      if (!record(entry)) continue;
      if (container === "fields") leaf(fieldKey(entry), entry);
      visitFields(entry, visit);
    }
  }
  if (record(schema.properties)) {
    for (const [key, field] of Object.entries(schema.properties)) {
      if (record(field)) leaf(key, field);
    }
  }
}

/** Collects all leaf setting fields from a SettingsSchema. */
export function collectSettingFields(
  schema: SettingsSchema | Record<string, unknown> | undefined,
): SettingField[] {
  const fields: SettingField[] = [];
  visitFields(schema, (field) => fields.push(field));
  return fields;
}

/** Lints a settings schema for forbidden kinds and copy-rule violations (SPEC §5.5). */
export function lintSettingsSchema(
  schema: SettingsSchema | Record<string, unknown> | undefined,
): Array<{ field: string; message: string }> {
  if (!schema || typeof schema !== "object") return [];
  const problems: Array<{ field: string; message: string }> = [];
  const walk = (node: unknown, path: string): void => {
    if (!node || typeof node !== "object") return;
    if (Array.isArray(node)) {
      node.forEach((item, i) => walk(item, `${path}[${i}]`));
      return;
    }
    const obj = node as Record<string, unknown>;
    if (typeof obj.kind === "string") {
      if (obj.kind === "json") {
        problems.push({
          field: `${path}.kind`,
          message: "the json field kind is not allowed in plugin settings",
        });
      } else if (!ALLOWED_KINDS.has(obj.kind)) {
        problems.push({
          field: `${path}.kind`,
          message: `unknown field kind ${JSON.stringify(obj.kind)}`,
        });
      }
    }
    if (typeof obj.label === "string" && !obj.label.startsWith("$t:")) {
      const msg = lintCopy(obj.label, 40);
      if (msg) problems.push({ field: `${path}.label`, message: msg });
    }
    if (typeof obj.hint === "string" && !obj.hint.startsWith("$t:")) {
      const msg = lintCopy(obj.hint, 120);
      if (msg) problems.push({ field: `${path}.hint`, message: msg });
      const trimmed = obj.hint.replace(/\.+$/, "");
      if (trimmed.includes(".")) {
        problems.push({
          field: `${path}.hint`,
          message: "must be one sentence",
        });
      }
    }
    for (const [k, v] of Object.entries(obj)) {
      if (k === "visibleWhen" && !path.endsWith(".properties")) continue;
      walk(v, `${path}.${k}`);
    }
  };
  walk(schema, "ether.settings");
  return problems;
}

/**
 * Decodes and validates incoming settings against a plugin's settings schema,
 * applying field defaults and returning JSON-pointer keyed errors for `/ether/configure`.
 */
export function decodeSettings<S = Record<string, unknown>>(
  schema: SettingsSchema | Record<string, unknown> | undefined,
  incoming: Record<string, unknown> | undefined,
  defaults?: Partial<S>,
): DecodedSettings<S> {
  const result: Record<string, unknown> = {
    ...(defaults as Record<string, unknown> | undefined),
  };
  const errors: Record<string, string> = {};

  visitFields(schema, (field) => {
    if (field.default !== undefined && result[field.key] === undefined) {
      result[field.key] = field.default;
    }
  });
  const settings = { ...result, ...incoming };
  visitFields(schema, (field, definition) => {
    normalizeSetting(settings, field, definition, `/${field.key}`, errors);
  });
  return { settings: settings as S, errors };
}

function exceedsTextLimit(text: string): boolean {
  // Count UTF-8 bytes without relying on TextEncoder, which is absent in QuickJS.
  let bytes = 0;
  for (const char of text) {
    const code = char.codePointAt(0)!;
    bytes += code <= 0x7f ? 1 : code <= 0x7ff ? 2 : code <= 0xffff ? 3 : 4;
    if (bytes > 64 * 1024) return true;
  }
  return false;
}

function normalizeSetting(
  values: Record<string, unknown>,
  field: SettingField,
  definition: Record<string, unknown>,
  ptr: string,
  errors: Record<string, string>,
): void {
  const val = values[field.key];
  if (val === undefined || val === null || val === "") {
    if (field.required) errors[ptr] = "is required";
    return;
  }
  switch (field.kind) {
    case "number":
    case "bytes":
    case "viewer": {
      let num = NaN;
      try {
        if (!record(val)) num = Number(val);
      } catch {
        // An object inside an array can prevent JavaScript from coercing it.
      }
      if (!Number.isFinite(num)) {
        errors[ptr] = "must be a number";
      } else {
        values[field.key] = num;
        if (field.min !== undefined && num < field.min) {
          errors[ptr] = `must be at least ${field.min}`;
        } else if (field.max !== undefined && num > field.max) {
          errors[ptr] = `must be at most ${field.max}`;
        }
      }
      break;
    }
    case "bool":
      if (typeof val !== "boolean") errors[ptr] = "must be true or false";
      break;
    case "list":
    case "multiSelect":
    case "orderedList":
      if (!Array.isArray(val)) errors[ptr] = "must be a list";
      break;
    case "url":
      if (
        typeof val !== "string" ||
        (!val.startsWith("http://") && !val.startsWith("https://"))
      ) {
        errors[ptr] = "must be an http or https URL";
      }
      break;
    case "text":
    case "language":
    case "textarea":
      if (typeof val !== "string") errors[ptr] = "must be text";
      else if (exceedsTextLimit(val)) errors[ptr] = "is longer than 64 KB";
      break;
    case "secret":
      if (typeof val !== "string") errors[ptr] = "must be text";
      break;
    case "color":
      if (
        typeof val !== "string" ||
        val.length !== 7 ||
        !/^#[0-9a-fA-F]{6}$/.test(val)
      ) {
        errors[ptr] = "must be a colour like #e3424f";
      }
      break;
    case "rows": {
      if (!Array.isArray(val)) {
        errors[ptr] = "must be a list of rows";
      } else if (val.length > 200) {
        errors[ptr] = "has too many rows";
      } else if (!val.every(record)) {
        errors[ptr] = "must be a list of rows";
      } else {
        const columns = Array.isArray(definition.columns)
          ? definition.columns
          : [];
        values[field.key] = val.map((value, i) => {
          const row = { ...value };
          for (const col of columns) {
            if (
              !record(col) ||
              typeof col.kind !== "string" ||
              col.kind === "group"
            )
              continue;
            const name = fieldKey(col);
            if (name)
              normalizeSetting(
                row,
                settingField(name, col),
                col,
                `${ptr}/${i}/${name}`,
                errors,
              );
          }
          return row;
        });
      }
      break;
    }
  }
}
