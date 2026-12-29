/** Prices as ticket-service accepts them: whole dollars and up to four decimals. */
const PRICE = /^(\d{1,15})(?:\.(\d{1,4}))?$/;

/**
 * The first amount too high for a price. Orders and price tiers hold up to
 * 9,999,999,999.99, NUMERIC(12,2); ticket-service and venue-service have the same limit.
 */
const MAX_CENTS = 1e12;

/**
 * The amount an order records for a price, in cents, or null when the text is
 * no price at all. Rounds half up on the decimal text: as floats, 1.005 and
 * 10.075 lie below the half cent and would come out one cent too low.
 */
export function toCents(price: unknown): number | null {
  const parts = typeof price === "string" ? PRICE.exec(price) : null;
  if (!parts) return null;
  const decimals = (parts[2] ?? "").padEnd(3, "0");
  const cents = Number(parts[1]) * 100 + Number(decimals.slice(0, 2)) + (decimals[2] >= "5" ? 1 : 0);
  return cents < MAX_CENTS ? cents : null;
}

/** An amount in cents as a decimal text, such as "24.76". */
export function centsToPrice(cents: number): string {
  return `${Math.floor(cents / 100)}.${String(cents % 100).padStart(2, "0")}`;
}

/** The text a buyer sees for an amount in cents, or null when it is not known. */
export function formatCents(cents: number | null): string | null {
  return cents === null ? null : `$${centsToPrice(cents)}`;
}

/** The text a buyer sees for a price, or null when there is none to show. */
export function formatPrice(price: unknown): string | null {
  return formatCents(toCents(price));
}
