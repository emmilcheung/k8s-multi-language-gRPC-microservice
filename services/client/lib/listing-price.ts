import { z } from "zod";

const balances = z.object({
  status: z.literal("ACTIVE"),
  sections: z.array(z.object({
    availableSeats: z.number().int().nonnegative(),
    price: z.string().regex(/^\d{1,10}(\.\d{1,2})?$/).nullable(),
  })),
});

// The ticket carries the event price. A zone override only contributes to
// the advertised minimum while that zone still has places to sell.
export function listingOffer(plan: unknown, eventPrice: string) {
  const parsed = balances.safeParse(plan);
  if (!parsed.success) return null;
  const selling = parsed.data.sections.filter(zone => zone.availableSeats > 0);
  if (!selling.length) return null;
  const minimum = Math.min(...selling.map(zone => Number(zone.price ?? eventPrice)));
  if (!Number.isFinite(minimum)) return null;
  return {
    price: minimum.toFixed(2),
    available: selling.reduce((sum, zone) => sum + zone.availableSeats, 0),
  };
}
