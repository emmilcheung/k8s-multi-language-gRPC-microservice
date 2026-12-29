import { toCents } from "@/lib/money";
import type { Order } from "@/lib/types";

/** The total in cents, or null when a price in it cannot be read. */
export function calculateOrderTotal(order: Order): number | null {
  if (order.total != null) return toCents(order.total);
  const seatTotal = (order.seats ?? []).reduce<number | null>((sum, seat) => {
    const cents = toCents(seat.price);
    return sum === null || cents === null ? null : sum + cents;
  }, 0);
  if (seatTotal !== 0) return seatTotal;
  const unit = toCents(order.ticket.price);
  return unit === null ? null : unit * Math.max(1, order.quantity ?? 1);
}
