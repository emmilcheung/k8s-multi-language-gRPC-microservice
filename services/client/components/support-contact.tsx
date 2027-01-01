/** Where a buyer can reach support: the SUPPORT_CONTACT setting, once checked. */
export interface SupportContact {
  href: string;
  label: string;
}

const EMAIL_RE = /^[A-Za-z0-9._+-]+@(?:[A-Za-z0-9-]+\.)+[A-Za-z]{2,}$/;

function parse(value: string): SupportContact | null {
  if (EMAIL_RE.test(value)) return { href: `mailto:${value}`, label: value };
  // The prefix is checked as written: URL() would also accept "https:example.com".
  if (!/^https:\/\/[^/\\\s]\S*$/i.test(value)) return null;
  try {
    const url = new URL(value);
    // A name before "@" can make a link look like it leads to another site.
    return url.username || url.password ? null : { href: url.href, label: url.href };
  } catch {
    return null;
  }
}

const reported = globalThis as { supportContactReported?: boolean };

/**
 * Server only. Read on each call, so a restart picks up a new value without a new
 * image. The name must not start with NEXT_PUBLIC_, which is fixed at build time.
 */
export function supportContact(): SupportContact | null {
  const value = process.env.SUPPORT_CONTACT?.trim();
  if (!value) return null;
  const contact = parse(value);
  // Kept on globalThis because this module can be loaded once per route. The value
  // is not logged: it could be something secret pasted into the wrong setting.
  if (!contact && !reported.supportContactReported) {
    reported.supportContactReported = true;
    console.error(
      "SUPPORT_CONTACT is invalid: expected an email address or an https URL. No support contact is shown."
    );
  }
  return contact;
}

export function SupportLink({ contact }: { contact: SupportContact }) {
  return (
    <a href={contact.href} className="break-all font-medium text-ink underline underline-offset-4">
      {contact.label}
    </a>
  );
}
