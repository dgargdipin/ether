import { SettingsSection } from "@braedonsaunders/appkit-ui";
import { useEffect, useState } from "react";
import { t } from "../i18n";
import { contactLinks, contactNote, hasContact, type ContactFields } from "../lib/contact";
import { CopyButton } from "./CopyButton";

/**
 * Contact details as links: mailto:, wa.me, t.me, a Discord invite or an
 * http(s) address. A Discord username has no link, so it gets a copy button.
 * Text is always rendered as text, never as HTML.
 */
export function ContactLinks({ contact }: { contact: ContactFields | null | undefined }) {
  const links = contactLinks(contact);
  const note = contactNote(contact);
  if (!links.length && !note) return null;
  return (
    <div className="space-y-3">
      {note ? <p className="whitespace-pre-line break-words text-sm text-fg">{note}</p> : null}
      {links.length ? (
        <dl className="space-y-2 text-sm">
          {links.map((link) => (
            <div key={link.kind} className="flex flex-wrap items-center gap-x-3 gap-y-1">
              <dt className="w-20 shrink-0 text-fg-muted">{link.label}</dt>
              <dd className="flex min-w-0 items-center gap-2">
                {link.href ? (
                  <a
                    className="break-all font-medium text-primary underline-offset-4 hover:underline"
                    href={link.href}
                    {...(link.kind === "email"
                      ? {}
                      : { target: "_blank", rel: "noopener noreferrer" })}
                  >
                    {link.text}
                  </a>
                ) : (
                  <>
                    <span className="break-all font-medium text-fg">{link.text}</span>
                    <CopyButton value={link.text} label={`${t("Copy")}: ${link.label}`} />
                  </>
                )}
              </dd>
            </div>
          ))}
        </dl>
      ) : null}
    </div>
  );
}

/**
 * The owner's contact from the public GET /api/me/owner-contact, or null
 * while loading, on an older server, when nothing is set or when not enabled.
 */
export function useOwnerContact(enabled = true): ContactFields | null {
  const [contact, setContact] = useState<ContactFields | null>(null);
  useEffect(() => {
    if (!enabled) return;
    let active = true;
    fetch("/ether/api/me/owner-contact", { headers: { Accept: "application/json" } })
      .then((res) => (res.ok ? (res.json() as Promise<{ contact?: ContactFields } | null>) : null))
      .then((body) => {
        const next = body && typeof body.contact === "object" ? body.contact : null;
        if (active) setContact(hasContact(next) ? next : null);
      })
      .catch(() => {
        // No contact: the plain help text stays.
      });
    return () => {
      active = false;
    };
  }, [enabled]);
  return enabled ? contact : null;
}

/** Help that says to contact the owner, followed by the owner's links when set. */
export function ContactOwnerHint({
  text,
  contact,
}: {
  text: string;
  contact: ContactFields | null | undefined;
}) {
  return (
    <div className="space-y-3">
      <p className="text-sm text-fg-muted">{text}</p>
      {hasContact(contact) ? <ContactLinks contact={contact} /> : null}
    </div>
  );
}

/** The "Server owner" card on the viewer portal. Hidden when nothing is set. */
export function ServerOwnerCard({ contact }: { contact: ContactFields | null | undefined }) {
  if (!hasContact(contact)) return null;
  return (
    <SettingsSection title={t("Server owner")}>
      <div className="px-5 py-4">
        <ContactLinks contact={contact} />
      </div>
    </SettingsSection>
  );
}
