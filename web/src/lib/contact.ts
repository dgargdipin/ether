import { t } from "../i18n";
import { isPlainObject } from "./format";

/**
 * Owner contact details as the server stores them, all optional.
 * Plain text only; pages turn them into links with `contactLinks`.
 */
export interface ContactFields {
  email?: string;
  discord?: string;
  whatsapp?: string;
  telegram?: string;
  otherUrl?: string;
  otherLabel?: string;
  note?: string;
}

export const viewerContactKeys = ["email", "discord", "whatsapp", "telegram", "note"] as const;

export type ViewerContact = Record<(typeof viewerContactKeys)[number], string>;

export function parseViewerContact(value: unknown): ViewerContact {
  if (!isPlainObject(value) || !viewerContactKeys.every((key) => typeof value[key] === "string")) {
    throw new Error("Invalid viewer contact response");
  }
  return value as ViewerContact;
}

/** One way to reach someone. Without `href` the text is meant to be copied. */
export interface ContactLink {
  kind: "email" | "discord" | "whatsapp" | "telegram" | "other";
  label: string;
  text: string;
  href?: string;
}

const EMAIL =
  /^[A-Za-z0-9.!#$%&'*+/=?^_{|}~-]+@[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$/;
const DISCORD_NAME = /^[A-Za-z0-9_.]{2,32}(#[0-9]{4})?$/;
const DISCORD_INVITE =
  /^https?:\/\/(?:www\.)?(?:discord\.gg|discord\.com|discordapp\.com)\/(?:invite\/)?[A-Za-z0-9-]{2,64}\/?$/i;
const PHONE = /^\+?[0-9]{6,15}$/;
const WA_LINK = /^https:\/\/wa\.me\/([0-9]{6,15})\/?(?:\?[^#]*)?$/i;
const TELEGRAM_NAME = /^@([A-Za-z0-9_]{5,32})$/;
const TELEGRAM_LINK =
  /^https:\/\/(?:t|telegram)\.me\/(\+[A-Za-z0-9_-]{8,64}|joinchat\/[A-Za-z0-9_-]{8,64}|[A-Za-z0-9_]{5,32})\/?$/i;

function text(value: unknown): string {
  return typeof value === "string" ? value.trim() : "";
}

function mailto(address: string): string {
  const at = address.lastIndexOf("@");
  return `mailto:${encodeURIComponent(address.slice(0, at))}@${address.slice(at + 1)}`;
}

function webLink(value: string): URL | null {
  if (!/^https?:\/\//i.test(value) || /[\s<>"`\\]/.test(value)) return null;
  try {
    const url = new URL(value);
    if ((url.protocol !== "http:" && url.protocol !== "https:") || !url.host) return null;
    if (url.username || url.password) return null;
    return url;
  } catch {
    return null;
  }
}

/**
 * Safe links for the details that match a known shape. The server validates
 * every value; anything else is left out here too, so a link is only ever
 * mailto:, https://wa.me/, https://t.me/, a Discord invite or an http(s) URL.
 */
export function contactLinks(contact: ContactFields | null | undefined): ContactLink[] {
  if (!contact) return [];
  const out: ContactLink[] = [];
  const email = text(contact.email);
  if (email && email.length <= 254 && EMAIL.test(email)) {
    out.push({ kind: "email", label: t("Email"), text: email, href: mailto(email) });
  }
  const discord = text(contact.discord);
  if (DISCORD_INVITE.test(discord)) {
    out.push({ kind: "discord", label: "Discord", text: discord, href: discord });
  } else if (DISCORD_NAME.test(discord)) {
    out.push({ kind: "discord", label: "Discord", text: discord });
  }
  const whatsapp = text(contact.whatsapp);
  const wa = WA_LINK.exec(whatsapp);
  const phone = whatsapp.replace(/[\s\-.()]/g, "");
  if (wa) {
    out.push({
      kind: "whatsapp",
      label: "WhatsApp",
      text: whatsapp,
      href: `https://wa.me/${wa[1]}`,
    });
  } else if (PHONE.test(phone)) {
    out.push({
      kind: "whatsapp",
      label: "WhatsApp",
      text: whatsapp,
      href: `https://wa.me/${phone.replace(/^\+/, "")}`,
    });
  }
  const telegram = text(contact.telegram);
  const tgName = TELEGRAM_NAME.exec(telegram);
  const tgLink = TELEGRAM_LINK.exec(telegram);
  if (tgName) {
    out.push({
      kind: "telegram",
      label: "Telegram",
      text: telegram,
      href: `https://t.me/${tgName[1]}`,
    });
  } else if (tgLink) {
    out.push({
      kind: "telegram",
      label: "Telegram",
      text: telegram,
      href: `https://t.me/${tgLink[1]}`,
    });
  }
  const other = webLink(text(contact.otherUrl));
  if (other) {
    const label = text(contact.otherLabel);
    out.push({ kind: "other", label: t("Link"), text: label || other.host, href: other.href });
  }
  return out;
}

/**
 * What to fix, for a contact field the server refused.
 */
export function contactFieldMessage(field: string): string | undefined {
  switch (field.replace(/^server\.contact\./, "")) {
    case "email":
      return t("Enter an email address like name@example.com.");
    case "discord":
      return t("Enter a Discord username or an invite link.");
    case "whatsapp":
      return t("Enter a phone number with its country code, or a wa.me link.");
    case "telegram":
      return t("Enter an @name or a t.me link.");
    case "otherUrl":
      return t("Enter a web address that starts with http:// or https://.");
    case "otherLabel":
      return t("Keep the link name to 60 characters.");
    case "note":
      return t("Keep the note to 280 characters.");
    default:
      return undefined;
  }
}

/** The note, trimmed; "" when there is none. */
export function contactNote(contact: ContactFields | null | undefined): string {
  return text(contact?.note);
}

/** Whether anything would be shown. */
export function hasContact(contact: ContactFields | null | undefined): boolean {
  return contactLinks(contact).length > 0 || contactNote(contact) !== "";
}
