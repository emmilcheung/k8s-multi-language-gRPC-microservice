// Server-only loaders for the pages that show and send admission passes. Each
// result keeps "no permission", "does not exist" and "could not be checked"
// apart, so none of them is shown to the user as another.
import { redirect } from "next/navigation";
import { serverApi } from "@/lib/api";
import { ApiError } from "@/lib/api-error";
import { executeQuery } from "@/lib/graphql/execute";
import { AdmissionPassesDocument, type AdmissionPassesQuery } from "@/lib/graphql/generated";
import { coerceOrderStatus } from "@/lib/order-status";
import { withTimeLimit } from "@/lib/time-limit";
import type { Order } from "@/lib/types";

export type OrderLookup =
  | { kind: "ok"; order: Order }
  | { kind: "forbidden" }
  | { kind: "not-found" }
  | { kind: "failed" };

export async function loadOrder(orderId: string): Promise<OrderLookup> {
  try {
    const order = await serverApi<Order>(`/api/orders/${encodeURIComponent(orderId)}`);
    return { kind: "ok", order: { ...order, status: coerceOrderStatus(order.status) } };
  } catch (error) {
    if (!(error instanceof ApiError)) return { kind: "failed" };
    if (error.status === 401) redirect("/auth/signin");
    if (error.status === 403) return { kind: "forbidden" };
    if (error.status === 404 || error.status === 400) return { kind: "not-found" };
    return { kind: "failed" };
  }
}

export type HeldPass = AdmissionPassesQuery["admissionPasses"]["passes"][number];

/** Returns null when the passes could not be looked up. */
export async function loadHeldPasses(
  ticketId: string,
  orderId: string | null,
  cookie: string
): Promise<AdmissionPassesQuery["admissionPasses"] | null> {
  try {
    const data = await executeQuery(AdmissionPassesDocument, { ticketId, orderId }, { cookie });
    return data.admissionPasses;
  } catch {
    return null;
  }
}

export const PASS_USED_REFUND_REASON =
  "A pass from this order has been used to enter, so it cannot be refunded.";

/**
 * Whether a pass the viewer holds for this order was used to enter. False when
 * that could not be looked up in time: the page then offers the refund, and the
 * request itself is checked, including passes since sent to someone else.
 */
export async function holdsUsedPass(ticketId: string, orderId: string, cookie: string): Promise<boolean> {
  try {
    const { admissionPasses } = await withTimeLimit(2_000, (signal) =>
      executeQuery(AdmissionPassesDocument, { ticketId, orderId }, { cookie, signal })
    );
    return admissionPasses.passes.some(({ pass }) => pass.status === "USED" || Boolean(pass.usedAt));
  } catch {
    return false;
  }
}

/**
 * Whether an ID taken from the address names the same record as a stored one.
 * The services accept a UUID in either case, so a page must not tell them apart.
 */
export function sameId(stored: string, supplied: unknown): boolean {
  return typeof supplied === "string" && stored.toLowerCase() === supplied.toLowerCase();
}

export function orderedPassCount(order: Order): number {
  return order.seats?.length || order.quantity;
}

/**
 * How many passes of a paid order have yet to be issued. A buyer who holds none
 * is told the issued count only if they sent passes away; without it, nothing is
 * known to be on the way.
 */
export function passesStillIssuing(
  order: Order | null,
  held: AdmissionPassesQuery["admissionPasses"]
): number {
  if (order?.status !== "complete") return 0;
  if (held.notHeld && held.issuedCount === 0) return 0;
  return Math.max(orderedPassCount(order) - held.issuedCount, 0);
}

export { seatParts } from "@/lib/seat-label";

export function passName(held: HeldPass): string {
  return `Pass ${String(held.number).padStart(2, "0")}`;
}

export function canTransfer(held: HeldPass): boolean {
  return held.pass.status === "ISSUED" && held.pass.transferState !== "PENDING";
}
