/**
 * The purchase a page has asked for on one ticket and may not have seen the end
 * of. It is kept in localStorage, so that after a lost answer, a reload or in a
 * second tab the same idempotency key is sent again and order-service answers
 * with the order it already made instead of making another.
 *
 * Each account has its own record. A record with no known outcome goes away only
 * when it expires or when its own buyer moves on after being told.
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
  /**
   * "refused" is an answered error. It can be all that is left of a saved order
   * whose reply was lost, so the key is kept.
   */
  status: z.enum(["checking", "ordered", "refused"]),
  orderId: z.string().optional(),
  error: z.string().optional(),
  /** When the page learned of an outcome it has to speak up about. */
  settledAt: z.number().optional(),
});

export type Purchase = z.infer<typeof storedSchema>;

export type PlaceOrder = (prev: PlaceOrderState, formData: FormData) => Promise<PlaceOrderState>;

/** A request without an answer may still make its order for this long. */
const IN_FLIGHT_MS = 60_000;
/** Orders and the reservations behind them have expired by now. */
const KEPT_MS = 20 * 60_000;
/** Far longer than one tab's write takes to reach another. */
const CLAIM_MS = 5_000;

const ticketPrefix = (ticketId: string) => `purchase:${ticketId}:`;
const slotOf = (ticketId: string, buyer: string) => ticketPrefix(ticketId) + buyer;
/** Used when the browser refuses storage: the purchase then does not outlive the page. */
const unstored = new Map<string, string>();
const listeners = new Set<() => void>();
/** Keys this page is sending for the first time, so nothing is being checked yet. */
const sending = new Set<string>();
/** The account this page last learned it is signed in to. Only its record is shown. */
let account: string | null = null;

export const refreshPurchases = () => listeners.forEach((listener) => listener());

export function setAccount(buyer: string | null) {
  if (buyer === account) return;
  account = buyer;
  refreshPurchases();
}

export function subscribePurchases(listener: () => void): () => void {
  listeners.add(listener);
  window.addEventListener("storage", listener);
  // Timers stand still while a device sleeps, so look again on coming back.
  document.addEventListener("visibilitychange", listener);
  return () => {
    listeners.delete(listener);
    window.removeEventListener("storage", listener);
    document.removeEventListener("visibilitychange", listener);
  };
}

/** How long until a record is forgotten. */
export const expiresIn = (purchase: Purchase) => purchase.startedAt + KEPT_MS - Date.now();

export function parsePurchase(raw: string | null): Purchase | null {
  if (!raw) return null;
  try {
    const stored = storedSchema.parse(JSON.parse(raw));
    return expiresIn(stored) > 0 ? stored : null;
  } catch {
    return null;
  }
}

function rawPurchase(slot: string): string | null {
  const kept = unstored.get(slot);
  if (kept !== undefined) return kept;
  try {
    return window.localStorage.getItem(slot);
  } catch {
    return null;
  }
}

const readSlot = (slot: string) => parsePurchase(rawPurchase(slot));

/** The stored text of the purchase this page may show: a stable snapshot for React. */
export function purchaseSnapshot(ticketId: string): string | null {
  if (account === null) return null;
  const raw = rawPurchase(slotOf(ticketId, account));
  return parsePurchase(raw) ? raw : null;
}

export const shownPurchase = (ticketId: string) => parsePurchase(purchaseSnapshot(ticketId));

/** Whether any account has a record for this ticket. */
export function hasPurchases(ticketId: string): boolean {
  const prefix = ticketPrefix(ticketId);
  const slots = [...unstored.keys()];
  try {
    slots.push(...Object.keys(window.localStorage));
  } catch {
    // Storage is refused: only what this page holds itself.
  }
  return slots.some((slot) => slot.startsWith(prefix));
}

export const isSending = (key: string) => sending.has(key);

function writeSlot(slot: string, purchase: Purchase | null) {
  unstored.delete(slot);
  try {
    if (purchase) window.localStorage.setItem(slot, JSON.stringify(purchase));
    else window.localStorage.removeItem(slot);
  } catch {
    if (purchase) unstored.set(slot, JSON.stringify(purchase));
  }
  refreshPurchases();
}

/** The buyer has read that no order could be confirmed and starts afresh. */
export function startOver(ticketId: string, { buyer, key }: Purchase) {
  const slot = slotOf(ticketId, buyer);
  if (readSlot(slot)?.key === key) writeSlot(slot, null);
}

/**
 * Runs `change` on the claims that all tabs share, in one IndexedDB transaction,
 * so that tabs take turns. localStorage cannot settle who starts a purchase: two
 * tabs can both read an empty record, and one tab's write does not reach another
 * at once, not even under a Web Lock. Answers true where the browser offers no
 * IndexedDB, so that buying still works there.
 */
function withClaims(
  change: (claims: IDBObjectStore, refuse: () => void) => void
): Promise<boolean> {
  return new Promise((resolve) => {
    let allowed = true;
    const settle = () => {
      clearTimeout(giveUp);
      resolve(allowed);
    };
    // Some browsers can leave a database request unanswered.
    const giveUp = setTimeout(settle, 1_000);
    try {
      const opening = indexedDB.open("purchases", 1);
      opening.onupgradeneeded = () => opening.result.createObjectStore("claims");
      opening.onerror = settle;
      opening.onsuccess = () => {
        const database = opening.result;
        try {
          const transaction = database.transaction("claims", "readwrite");
          transaction.oncomplete = transaction.onabort = () => {
            database.close();
            settle();
          };
          change(transaction.objectStore("claims"), () => {
            allowed = false;
          });
        } catch {
          database.close();
          settle();
        }
      };
    } catch {
      settle();
    }
  });
}

interface Claim {
  key: string;
  at: number;
}

/**
 * False when another tab has just started a purchase this one has not seen.
 * `replaces` is the key of the record this tab read.
 */
const claim = (slot: string, key: string, replaces: string | undefined) =>
  withClaims((claims, refuse) => {
    const reading = claims.get(slot);
    reading.onsuccess = () => {
      const held = reading.result as Claim | undefined;
      if (held && held.key !== replaces && Date.now() - held.at < CLAIM_MS) refuse();
      else claims.put({ key, at: Date.now() }, slot);
    };
  });

const unclaim = (slot: string) => withClaims((claims) => void claims.delete(slot));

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
  const slot = slotOf(ticketId, purchase.buyer);
  const sentAt = Date.now();
  const form = new FormData();
  for (const [name, value] of purchase.fields) form.append(name, value);
  form.set("idempotencyKey", purchase.key);
  form.set("buyer", purchase.buyer);

  if (quiet) sending.add(purchase.key);
  writeSlot(slot, {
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
    refreshPurchases();
  }
  // Signed in to someone else by now.
  if (answer.otherBuyer) setAccount(null);

  const stored = readSlot(slot);
  const current = stored?.key === purchase.key ? stored : null;
  if (answer.orderId) {
    // Another key in the slot is the buyer's later purchase: leave it be.
    if (!stored || current) {
      writeSlot(slot, {
        ...(current ?? purchase),
        status: "ordered",
        orderId: answer.orderId,
        unanswered: [],
        settledAt: Date.now(),
      });
    }
    return { orderId: answer.orderId };
  }
  if (!current) return { error: answer.error };
  // Another tab may have found the order while this request was out.
  if (current.status === "ordered") return { orderId: current.orderId };
  if (answer.unanswered) return {};

  // True when the request was turned away before it could reach order-service.
  const turnedAway = answer.blocked || answer.otherBuyer;
  const firstAndOnly =
    purchase.status !== "refused" && purchase.unanswered.length === 0 && current.sentAt === sentAt;
  if (turnedAway && firstAndOnly) {
    // Nothing was ever asked for, so nothing was bought.
    writeSlot(slot, null);
    await unclaim(slot);
    return { error: answer.error };
  }

  const others = current.unanswered.filter((time) => time !== sentAt);
  // An earlier request may yet make the order this one was refused for.
  if (
    others.some((time) => Date.now() - time < IN_FLIGHT_MS) ||
    (turnedAway && others.length > 0)
  ) {
    writeSlot(slot, { ...current, unanswered: others });
    return {};
  }
  if (turnedAway) {
    // It says nothing new: the record stays as the earlier answers left it.
    writeSlot(slot, purchase);
    return { error: answer.error };
  }
  // The first answer to a press shows on the form as any refusal does. One that
  // follows a lost answer, or keeps coming, may be hiding an order.
  const inDoubt = others.length > 0 || Date.now() - current.startedAt >= IN_FLIGHT_MS;
  writeSlot(slot, {
    ...current,
    unanswered: others,
    status: "refused",
    error: answer.error,
    settledAt: inDoubt ? Date.now() : undefined,
  });
  return { error: answer.error };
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
  setAccount(buyer);

  const slot = slotOf(ticketId, buyer);
  const earlier = readSlot(slot);
  if (earlier) {
    // Still unresolved, so nothing new may be bought: the page is checking it.
    if (earlier.status === "checking") return {};
    const same =
      earlier.kind === kind &&
      earlier.planId === planId &&
      selection(earlier.fields) === selection(fields);
    if (same && earlier.status === "ordered" && earlier.settledAt! > openedAt) {
      return { orderId: earlier.orderId };
    }
    // The error may have hidden a saved order, so the same key is asked again.
    // Where there is none, order-service treats it as a new attempt.
    if (same && earlier.status === "refused") {
      return sendPurchase(ticketId, earlier, place, { quiet: true });
    }
  }

  const key = newKey();
  if (!(await claim(slot, key, earlier?.key))) return {};
  // The record may have moved on while the claim was being made.
  const latest = readSlot(slot);
  if (latest && (latest.key !== earlier?.key || latest.status === "checking")) return {};

  const now = Date.now();
  return sendPurchase(
    ticketId,
    {
      key,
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
