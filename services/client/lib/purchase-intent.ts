/**
 * The purchase a page has asked for on one ticket and may not have seen the end
 * of. It is kept in localStorage, so that after a lost answer, a reload or in a
 * second tab the same idempotency key is sent again and order-service answers
 * with the order it already made instead of making another.
 */
import { z } from "zod";
import type { PlaceOrderState } from "@/app/actions/orders";

export type PurchaseKind = "ga" | "seats" | "auto";

const storedSchema = z.object({
  key: z.string(),
  buyer: z.string(),
  kind: z.enum(["ga", "seats", "auto"]),
  planId: z.string().optional(),
  fields: z.array(z.tuple([z.string(), z.string()])),
  startedAt: z.number(),
  sentAt: z.number(),
  /** When each request that has had no answer was sent. */
  unanswered: z.array(z.number()),
  status: z.enum(["checking", "ordered", "refused"]),
  orderId: z.string().optional(),
  error: z.string().optional(),
  settledAt: z.number().optional(),
});

export type Purchase = z.infer<typeof storedSchema>;

export type PlaceOrder = (prev: PlaceOrderState, formData: FormData) => Promise<PlaceOrderState>;

/** A request without an answer may still make its order for this long. */
const IN_FLIGHT_MS = 60_000;
/** Orders and the reservations behind them have expired by now. */
const KEPT_MS = 20 * 60_000;

const storageKey = (ticketId: string) => `purchase:${ticketId}`;
/** Used when the browser refuses storage: the purchase then does not outlive the page. */
const unstored = new Map<string, string>();
const listeners = new Set<() => void>();
/** Keys this page is sending for the first time, so nothing is being checked yet. */
const sending = new Set<string>();
/** Keys that belong to an account this page is no longer signed in to. */
const foreign = new Set<string>();

const notify = () => listeners.forEach((listener) => listener());

export function subscribePurchases(listener: () => void): () => void {
  listeners.add(listener);
  window.addEventListener("storage", listener);
  return () => {
    listeners.delete(listener);
    window.removeEventListener("storage", listener);
  };
}

function parse(raw: string | null): Purchase | null {
  if (!raw) return null;
  try {
    const stored = storedSchema.parse(JSON.parse(raw));
    return Date.now() - stored.startedAt < KEPT_MS ? stored : null;
  } catch {
    return null;
  }
}

function rawPurchase(ticketId: string): string | null {
  const kept = unstored.get(storageKey(ticketId));
  if (kept !== undefined) return kept;
  try {
    return window.localStorage.getItem(storageKey(ticketId));
  } catch {
    return null;
  }
}

export function readPurchase(ticketId: string): Purchase | null {
  return parse(rawPurchase(ticketId));
}

/** The stored text of the purchase this page may show: a stable snapshot for React. */
export function purchaseSnapshot(ticketId: string): string | null {
  const raw = rawPurchase(ticketId);
  const stored = parse(raw);
  return stored && !foreign.has(stored.key) ? raw : null;
}

export const parsePurchase = parse;
export const isSending = (key: string) => sending.has(key);

function writePurchase(ticketId: string, purchase: Purchase | null) {
  const key = storageKey(ticketId);
  unstored.delete(key);
  try {
    if (purchase) window.localStorage.setItem(key, JSON.stringify(purchase));
    else window.localStorage.removeItem(key);
  } catch {
    if (purchase) unstored.set(key, JSON.stringify(purchase));
  }
  notify();
}

function isRedirect(error: unknown): boolean {
  const digest = (error as { digest?: unknown } | null)?.digest;
  return typeof digest === "string" && digest.startsWith("NEXT_REDIRECT");
}

/**
 * Sends a purchase and records what came back. The result says what the page
 * should do: go to `orderId`, show `error`, or neither (still being checked).
 */
export async function sendPurchase(
  ticketId: string,
  purchase: Purchase,
  place: PlaceOrder,
  { quiet = false } = {}
): Promise<PlaceOrderState> {
  const sentAt = Date.now();
  const form = new FormData();
  for (const [name, value] of purchase.fields) form.append(name, value);
  form.set("idempotencyKey", purchase.key);
  form.set("buyer", purchase.buyer);

  if (quiet) sending.add(purchase.key);
  writePurchase(ticketId, {
    ...purchase,
    status: "checking",
    sentAt,
    unanswered: [...purchase.unanswered, sentAt],
  });

  let answer: PlaceOrderState;
  try {
    answer = await place({}, form);
  } catch (error) {
    // Sent to sign in: the request was not passed on.
    answer = isRedirect(error) ? { blocked: true } : { unanswered: true };
  }
  if (quiet) {
    sending.delete(purchase.key);
    notify();
  }

  const stored = readPurchase(ticketId);
  const current = stored?.key === purchase.key ? stored : null;
  if (answer.orderId) {
    writePurchase(ticketId, {
      ...(current ?? purchase),
      status: "ordered",
      orderId: answer.orderId,
      unanswered: [],
      settledAt: Date.now(),
    });
    return { orderId: answer.orderId };
  }
  if (!current) return { error: answer.error };
  // Another tab may have found the order while this request was out.
  if (current.status === "ordered") return { orderId: current.orderId };
  if (answer.unanswered) return {};

  const others = current.unanswered.filter((time) => time !== sentAt);
  if (others.length === 0) {
    // The only request that could have made an order has been answered.
    writePurchase(ticketId, null);
    return { error: answer.error };
  }
  if (answer.otherBuyer) foreign.add(purchase.key);
  // An earlier request may yet make the order this one was refused for.
  const undecided =
    answer.blocked || answer.otherBuyer || others.some((time) => Date.now() - time < IN_FLIGHT_MS);
  writePurchase(ticketId, {
    ...current,
    unanswered: others,
    ...(undecided
      ? {}
      : { status: "refused" as const, error: answer.error, settledAt: Date.now() }),
  });
  return undecided ? {} : { error: answer.error };
}

/** The same places, however the seats were picked. */
function selection(fields: Purchase["fields"]): string {
  return JSON.stringify(
    fields
      .map(([name, value]) => [
        name,
        name === "seatIds" ? value.slice(1, -1).split(",").sort().join() : value,
      ])
      .sort()
  );
}

// getRandomValues, unlike randomUUID, also exists on plain http.
const newKey = () =>
  Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) =>
    byte.toString(16).padStart(2, "0")
  ).join("");

interface Intent {
  kind: PurchaseKind;
  planId?: string;
  place: PlaceOrder;
  /** Resolves to the signed-in account. */
  identify: () => Promise<string>;
}

/**
 * One press of a buy button. `openedAt` is when the pressing view appeared: a
 * purchase completed since then is this same one, not a second one.
 */
export async function buy(
  ticketId: string,
  { kind, planId, place, identify }: Intent,
  formData: FormData,
  openedAt: number
): Promise<PlaceOrderState> {
  const fields = Array.from(formData, ([name, value]): [string, string] => [name, String(value)]);
  let buyer: string;
  try {
    buyer = await identify();
  } catch (error) {
    return isRedirect(error) ? {} : { error: "We couldn’t reach the shop. Please try again." };
  }

  const earlier = readPurchase(ticketId);
  if (earlier?.buyer === buyer) {
    // Still unresolved, so nothing new may be bought: the page is checking it.
    if (earlier.status === "checking") return {};
    const same =
      earlier.kind === kind &&
      earlier.planId === planId &&
      selection(earlier.fields) === selection(fields);
    if (same && earlier.status === "ordered" && earlier.settledAt! > openedAt) {
      return { orderId: earlier.orderId };
    }
    if (same && earlier.status === "refused") {
      // Refused after a request went unanswered. Look for that order once more
      // under its own key before starting over.
      const found = await sendPurchase(ticketId, earlier, place, { quiet: true });
      if (found.orderId || !found.error) return found;
    }
  }

  const now = Date.now();
  return sendPurchase(
    ticketId,
    {
      key: newKey(),
      buyer,
      kind,
      planId,
      fields,
      startedAt: now,
      sentAt: now,
      unanswered: [],
      status: "checking",
    },
    place,
    { quiet: true }
  );
}
