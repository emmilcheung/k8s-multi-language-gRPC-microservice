import { z } from "zod";
import { centsToPrice, toCents } from "@/lib/money";

const planState = z.object({ status: z.enum(["ACTIVE", "DRAFT", "ARCHIVED"]) });
const balances = z.object({
  sections: z.array(z.object({
    availableSeats: z.number().int().nonnegative(),
    price: z.unknown(),
  })).min(1),
});

/** A zone's own price, or the event's where it has none. In cents, null when unusable. */
export function zoneCents(price: unknown, eventPrice: unknown): number | null {
  return toCents(price ?? eventPrice);
}

/**
 * What an event with a seating plan costs and whether it is on sale, for every
 * page that says so.
 *
 * Only zones that sell count for the price. When none does, all of them count,
 * and a price of zero is then only the placeholder stored for events that are
 * priced in the plan. The price is null when no zone has one to show, or when
 * one has a price that makes no sense, because nobody knows the lowest then.
 *
 * Throws when the state cannot be read, also when there is no such plan.
 */
export function eventOffer(plan: unknown, eventPrice: string) {
  const paused = planState.parse(plan).status !== "ACTIVE";
  const read = balances.safeParse(plan);
  if (!read.success) {
    // A plan that is not active is not for sale, whatever else is wrong with it.
    if (paused) return { price: null, varies: false, available: 0, paused };
    throw read.error;
  }
  const { sections } = read.data;
  const selling = sections.filter(zone => zone.availableSeats > 0);
  const onSale = !paused && selling.length > 0;
  const amounts = (selling.length ? selling : sections)
    .map(zone => zoneCents(zone.price, eventPrice))
    .filter(cents => onSale || cents !== 0);
  const known = amounts.filter(cents => cents !== null);
  const priced = known.length > 0 && known.length === amounts.length;
  return {
    price: priced ? centsToPrice(Math.min(...known)) : null,
    varies: priced && new Set(known).size > 1,
    available: selling.reduce((sum, zone) => sum + zone.availableSeats, 0),
    paused,
  };
}

/**
 * The same answer for a list of events to buy: null when the event is clearly
 * not for sale, which includes a plan of null, venue-service's answer that there
 * is no such plan. Throws when the answer cannot be read, so that callers never
 * mistake "we could not find out" for "sold out".
 */
export function listingOffer(plan: unknown, eventPrice: string) {
  if (plan === null) return null;
  const { price, available, paused } = eventOffer(plan, eventPrice);
  return paused || !available ? null : { price, available };
}

/** The state as text, or null when it could not be read. */
export function saleState(available?: number | null, paused = false) {
  if (paused) return "Sales paused";
  if (available == null) return null;
  return available > 0 ? "On sale" : "Sold out";
}
