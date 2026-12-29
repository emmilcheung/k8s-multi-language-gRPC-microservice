import { z } from "zod";

const planState = z.object({ status: z.enum(["ACTIVE", "DRAFT", "ARCHIVED"]) });
const balances = z.object({
  sections: z.array(z.object({
    availableSeats: z.number().int().nonnegative(),
    price: z.string().regex(/^\d{1,10}(\.\d{1,2})?$/).nullable(),
  })),
});

type Zone = z.infer<typeof balances>["sections"][number];

/**
 * What a buyer pays in each zone. The ticket carries the event price, which
 * counts only where a zone has none of its own.
 */
function pricesOf(zones: Zone[], eventPrice: string) {
  const prices = zones.map(zone => Number(zone.price ?? eventPrice));
  if (!prices.every(price => price >= 0 && price < Infinity)) throw new Error("Unreadable event price");
  return prices;
}

/**
 * What an event's own page says about its plan, which stays reachable when
 * nothing is on sale. While it sells, the price is the one of `listingOffer`.
 * Otherwise a price of zero is only the placeholder stored for events that are
 * priced in the plan, so the price is null when no other is left. Throws when
 * the answer cannot be read, also when there is no such plan.
 */
export function eventOffer(plan: unknown, eventPrice: string) {
  const paused = planState.parse(plan).status !== "ACTIVE";
  const { sections } = balances.parse(plan);
  const all = pricesOf(sections, eventPrice);
  const selling = all.filter((_, i) => sections[i].availableSeats > 0);
  const prices = !paused && selling.length ? selling
    : (selling.length ? selling : all).filter(price => price > 0);
  return {
    price: prices.length ? Math.min(...prices).toFixed(2) : null,
    varies: new Set(prices).size > 1,
    available: sections.reduce((sum, zone) => sum + zone.availableSeats, 0),
    paused,
  };
}

/**
 * What a plan sells and from which price, or null when it is clearly not for
 * sale. Throws when the answer cannot be read, so that callers never mistake
 * "we could not find out" for "sold out".
 *
 * A zone's price only contributes to the advertised minimum while that zone
 * still has places to sell.
 */
export function listingOffer(plan: unknown, eventPrice: string) {
  if (plan === null || planState.parse(plan).status !== "ACTIVE") return null;
  const selling = balances.parse(plan).sections.filter(zone => zone.availableSeats > 0);
  if (!selling.length) return null;
  return {
    price: Math.min(...pricesOf(selling, eventPrice)).toFixed(2),
    available: selling.reduce((sum, zone) => sum + zone.availableSeats, 0),
  };
}
