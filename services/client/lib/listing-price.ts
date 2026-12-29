import { z } from "zod";

const planState = z.object({ status: z.enum(["ACTIVE", "DRAFT", "ARCHIVED"]) });
const balances = z.object({
  sections: z.array(z.object({
    availableSeats: z.number().int().nonnegative(),
    price: z.string().regex(/^\d{1,10}(\.\d{1,2})?$/).nullable(),
  })),
});

/**
 * What a plan sells and from which price, or null when it is clearly not for
 * sale. Throws when the answer cannot be read, so that callers never mistake
 * "we could not find out" for "sold out".
 *
 * The ticket carries the event price. A zone override only contributes to
 * the advertised minimum while that zone still has places to sell.
 */
export function listingOffer(plan: unknown, eventPrice: string) {
  if (plan === null || planState.parse(plan).status !== "ACTIVE") return null;
  const selling = balances.parse(plan).sections.filter(zone => zone.availableSeats > 0);
  if (!selling.length) return null;
  const minimum = Math.min(...selling.map(zone => Number(zone.price ?? eventPrice)));
  if (!Number.isFinite(minimum)) throw new Error("Unreadable event price");
  return {
    price: minimum.toFixed(2),
    available: selling.reduce((sum, zone) => sum + zone.availableSeats, 0),
  };
}
