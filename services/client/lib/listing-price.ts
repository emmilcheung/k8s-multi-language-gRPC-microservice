import { z } from "zod";
import { centsToPrice, toCents } from "@/lib/money";

const planState = z.object({ status: z.enum(["ACTIVE", "DRAFT", "ARCHIVED"]) });

/**
 * What venue-service says about the price of a zone. It always sends it, and
 * null has a meaning: the zone sells at the event's price. So a reply without
 * it must not be taken for null.
 */
const zonePrice = z.string().nullable();
const zoneFields = {
  id: z.string().min(1),
  name: z.string(),
  price: zonePrice,
  availableSeats: z.number().int().nonnegative(),
};
const graphqlZone = z.object({ ...zoneFields, type: z.enum(["GA", "SEATED"]) });

const balances = z.object({
  sections: z.array(z.object({ availableSeats: zoneFields.availableSeats, price: zonePrice })).min(1),
});

/** What the event page needs besides the offer to list the zones. */
export const zoneOverview = z.object({
  assignmentMode: z.enum(["AUTO", "MANUAL"]),
  sections: z.array(graphqlZone).min(1),
});

/** The live answer behind the zone picker. */
export const zoneChoice = z.object({ sections: z.array(graphqlZone) });

/** The plan as the REST route sends it, for a list of events to buy. */
export const listedPlan = z.object({
  assignmentMode: z.enum(["auto", "manual"]),
  pricingMode: z.enum(["single", "section", "seat"]),
  sections: z.array(z.object({ type: z.enum(["ga", "seated"]), price: zonePrice })).min(1),
});

/** The same plan for the page where places are chosen. */
export const purchasePlan = z.object({
  name: z.string(),
  assignmentMode: z.enum(["auto", "manual"]),
  maxSeatsPerOrder: z.number().int().positive(),
  sections: z.array(z.object({
    id: zoneFields.id,
    name: zoneFields.name,
    type: z.enum(["ga", "seated"]),
    price: zonePrice,
    priceTierId: z.string().optional(),
  })).min(1),
});

/** The live answer behind the seat map. Labels may be blank; the rest identifies a seat and says if it is free. */
export const seatChoice = z.object({
  sections: z.array(z.object({
    id: zoneFields.id,
    seats: z.array(z.object({
      id: z.string().min(1),
      label: z.string(),
      rowLabel: z.string().optional(),
      columnNumber: z.number().optional(),
      status: z.enum(["AVAILABLE", "HELD", "RESERVED", "SOLD", "BLOCKED"]),
    })),
  })),
});

const planLink = z.object({ seatingPlan: z.object({ id: z.string().min(1) }).nullable() });

/**
 * The id of an event's seating plan, or null when it has none. Throws when the
 * answer does not say: the event's own price and stock are wrong with a plan.
 */
export function linkedPlanId(event: unknown): string | null {
  return planLink.parse(event).seatingPlan?.id ?? null;
}

/** A zone's own price, or the event's where it has none. In cents, null when unusable. */
export function zoneCents(price: string | null, eventPrice: unknown): number | null {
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
  if (typeof available !== "number") return null;
  return available > 0 ? "On sale" : "Sold out";
}
