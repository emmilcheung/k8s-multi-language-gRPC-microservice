/**
 * The purchases a page has asked for on one ticket and may not have seen the end
 * of. They are kept in localStorage, so that after a lost answer, a reload or in
 * a second tab the same idempotency key is sent again and order-service answers
 * with the order it already made instead of making another.
 *
 * localStorage cannot read and write in one step, so tabs never share a record.
 * Each request has its own, named after its account, its purchase's key and
 * itself, and what a purchase has come to is worked out from the records of its
 * requests. Only the tab that sent a request writes or removes its record, until
 * its purchase expires, so however tabs are timed, one cannot overwrite what
 * another knows. A buyer who moves on only marks records, in names of their own.
 *
 * Before a purchase goes out under a new key, every earlier key that may hide an
 * order is given up at order-service, which answers with that order or makes
 * sure that none can be made under the key any more.
 *
 * An order that was not simply confirmed (an error was answered, or the first
 * request did not bring it) is shown by every tab once before that tab buys
 * anything on its ticket, for as long as its record is kept. A tab has shown it
 * once the order, or the notice of it, has been on screen where the buyer could
 * see it.
 */
import { z } from "zod";
import type { AbandonState, PlaceOrderState } from "@/app/actions/orders";

export type PurchaseKind = "ga" | "seats" | "auto";

/** One request for a purchase. */
const requestSchema = z.object({
  key: z.string(),
  buyer: z.string(),
  kind: z.enum(["ga", "seats", "auto"]),
  planId: z.string().optional(),
  fields: z.array(z.tuple([z.string(), z.string()])),
  startedAt: z.number(),
  sentAt: z.number(),
  /** Absent while the request is out, and for good if its answer is lost. */
  answeredAt: z.number().optional(),
  orderId: z.string().optional(),
  /** Set on a record written for an order that giving its key up turned up. */
  found: z.boolean().optional(),
  /**
   * An answered refusal. It can be all that is left of a saved order whose reply
   * was lost, so the key is kept.
   */
  error: z.string().optional(),
  /** Set while a purchase that could not be claimed has yet to be sent. */
  unclaimed: z.boolean().optional(),
});

type Sent = z.infer<typeof requestSchema>;

/** What the requests sent under one key have come to. */
export interface Purchase
  extends Pick<Sent, "key" | "buyer" | "kind" | "planId" | "fields" | "startedAt"> {
  /** When the latest request was sent. */
  sentAt: number;
  status: "checking" | "ordered" | "refused";
  orderId?: string;
  error?: string;
  /** When the page learned of an outcome it has to speak up about. */
  settledAt?: number;
}

export type PlaceOrder = (prev: PlaceOrderState, formData: FormData) => Promise<PlaceOrderState>;
export type Abandon = (key: string, buyer: string) => Promise<AbandonState>;

/** A request without an answer may still make its order for this long. */
const IN_FLIGHT_MS = 60_000;
/**
 * This long after its latest request, any order a purchase made has expired, and
 * so has the reservation behind it.
 */
const KEPT_MS = 20 * 60_000;
/**
 * How long records are kept after their purchase has expired, and after its last
 * answer, which may be an order id learned long after the request went out.
 */
const REMOVE_AFTER_MS = 24 * 60 * 60_000;
/** Far longer than one tab's write takes to reach another. */
const CLAIM_MS = 5_000;
/** How long another tab's record is given to arrive where nothing can be claimed. */
const ARRIVAL_MS = 200;

const ticketPrefix = (ticketId: string) => `purchase:${ticketId}:`;
/** One account's purchases of one ticket. Its requests are kept under this name. */
const slotOf = (ticketId: string, buyer: string) => ticketPrefix(ticketId) + buyer;
/** Added to a record's name to mark that its buyer has moved on from it. */
const DISMISSED = ":dismissed";
/** The name of the mark that order-service has given up a key for good. */
const abandonedMark = (slot: string, key: string) => `${slot}:${key}:abandoned`;
/** Used when the browser refuses storage: the purchase then does not outlive the page. */
const unstored = new Map<string, string>();
const listeners = new Set<() => void>();
/** Keys this page is sending for the first time, so nothing is being checked yet. */
const sending = new Set<string>();
/** The orders this tab's buyer has had on screen. */
const shownHere = new Set<string>();
const SHOWN = "purchase-orders-shown";

/**
 * A reload must not forget what the tab has shown, and a duplicate of the tab,
 * which starts with a copy of sessionStorage, must not take it over. So the list
 * is stored only while no page is there to hold it. Where it is lost, an order is
 * shown once more.
 */
function takeShown() {
  try {
    const left = sessionStorage.getItem(SHOWN);
    if (!left) return;
    z.array(z.string()).parse(JSON.parse(left)).forEach((orderId) => shownHere.add(orderId));
    sessionStorage.removeItem(SHOWN);
  } catch {
    // Storage is refused or unreadable.
  }
}

function leaveShown() {
  try {
    if (shownHere.size) sessionStorage.setItem(SHOWN, JSON.stringify([...shownHere]));
  } catch {
    // Storage is refused.
  }
}

if (typeof window !== "undefined") {
  takeShown();
  window.addEventListener("pagehide", leaveShown);
  // A page restored from the back/forward cache still holds its list.
  window.addEventListener("pageshow", takeShown);
}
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

/** How long until a purchase is forgotten. */
export const expiresIn = ({ sentAt }: { sentAt: number }) => sentAt + KEPT_MS - Date.now();

function names(prefix: string): string[] {
  const found = new Set(unstored.keys());
  try {
    Object.keys(window.localStorage).forEach((name) => found.add(name));
  } catch {
    // Storage is refused: only what this page holds itself.
  }
  return [...found].filter((name) => name.startsWith(prefix));
}

function readRequest(name: string): Sent | null {
  try {
    const raw = unstored.get(name) ?? window.localStorage.getItem(name);
    return raw ? requestSchema.parse(JSON.parse(raw)) : null;
  } catch {
    return null;
  }
}

/**
 * The requests of one account's purchases of one ticket, under their names. One
 * the buyer has moved on from counts again if it turns out to have made an order.
 */
function requestsIn(slot: string): [string, Sent][] {
  const found = new Set(names(`${slot}:`));
  return [...found].flatMap((name): [string, Sent][] => {
    const request = readRequest(name);
    const counts =
      request &&
      (request.orderId ||
        !(found.has(name + DISMISSED) || found.has(abandonedMark(slot, request.key))));
    return counts ? [[name, request]] : [];
  });
}

/** What the requests sent under one key have come to. */
function outcomeOf(requests: Sent[]): Purchase {
  const { key, buyer, kind, planId, fields, startedAt } = requests[0];
  const sentAt = Math.max(...requests.map((request) => request.sentAt));
  const purchase = { key, buyer, kind, planId, fields, startedAt, sentAt };
  const answered = requests
    .filter((request) => request.answeredAt !== undefined)
    .sort((a, b) => a.answeredAt! - b.answeredAt!);
  // An order, once made, stands whatever else was answered.
  const made = answered.find((request) => request.orderId);
  if (made) {
    return { ...purchase, status: "ordered", orderId: made.orderId, settledAt: made.answeredAt };
  }
  const refused = answered.at(-1);
  const unanswered = requests.filter((request) => request.answeredAt === undefined);
  // A request without an answer may yet make the order another was refused for.
  if (!refused || unanswered.some((r) => refused.answeredAt! - r.sentAt < IN_FLIGHT_MS)) {
    return { ...purchase, status: "checking" };
  }
  // The first answer to a press shows on the form as any refusal does. One that
  // follows a lost answer, or keeps coming, may be hiding an order.
  const inDoubt = unanswered.length > 0 || refused.answeredAt! - startedAt >= IN_FLIGHT_MS;
  return {
    ...purchase,
    status: "refused",
    error: refused.error,
    settledAt: inDoubt ? refused.answeredAt : undefined,
  };
}

/** One account's purchases of one ticket that are still remembered, latest first. */
function purchasesIn(slot: string): Purchase[] {
  const byKey = new Map<string, Sent[]>();
  for (const [, request] of requestsIn(slot)) {
    byKey.set(request.key, [...(byKey.get(request.key) ?? []), request]);
  }
  return Array.from(byKey.values(), outcomeOf)
    .filter((purchase) => expiresIn(purchase) > 0)
    .sort((a, b) => b.startedAt - a.startedAt || a.key.localeCompare(b.key));
}

/** The stored text of the purchase this page may show: a stable snapshot for React. */
export function purchaseSnapshot(ticketId: string): string | null {
  if (account === null) return null;
  const purchases = purchasesIn(slotOf(ticketId, account));
  // One still being checked comes before any that is settled.
  const current = purchases.find((p) => p.status === "checking") ?? purchases[0];
  return current ? JSON.stringify(current) : null;
}

export const parsePurchase = (snapshot: string | null): Purchase | null =>
  snapshot ? (JSON.parse(snapshot) as Purchase) : null;

export const shownPurchase = (ticketId: string) => parsePurchase(purchaseSnapshot(ticketId));

/** Whether any account has a record for this ticket. */
export const hasPurchases = (ticketId: string) => names(ticketPrefix(ticketId)).length > 0;

export const isSending = (key: string) => sending.has(key);

/** Records that the buyer has had an order on screen in this tab. */
export const orderShown = (orderId: string) => void shownHere.add(orderId);

/** Stores a record or a mark under its name, or removes it. */
function write(name: string, value: Sent | true | null) {
  unstored.delete(name);
  try {
    if (value) window.localStorage.setItem(name, JSON.stringify(value));
    else window.localStorage.removeItem(name);
  } catch {
    if (value) unstored.set(name, JSON.stringify(value));
  }
  refreshPurchases();
}

/** Removes all records of the purchases that expired long ago. */
function clearExpired(slot: string) {
  const byKey = new Map<string, string[]>();
  for (const name of names(`${slot}:`)) {
    const [key] = name.slice(slot.length + 1).split(":");
    byKey.set(key, [...(byKey.get(key) ?? []), name]);
  }
  byKey.forEach((named) => {
    const requests = named.flatMap((name) => readRequest(name.replace(DISMISSED, "")) ?? []);
    // One recent request keeps every record of its purchase, an order id included.
    // Records that cannot be read are left alone.
    const old = (request: Sent) =>
      expiresIn(request) <= -REMOVE_AFTER_MS &&
      Date.now() - (request.answeredAt ?? 0) >= KEPT_MS + REMOVE_AFTER_MS;
    if (requests.length > 0 && requests.every(old)) named.forEach((name) => write(name, null));
  });
}

/**
 * The keys that may have made an order nobody was told of, or may still make one:
 * those without a known order that order-service has not given up. Purchases the
 * buyer has moved on from count, and so do expired ones.
 */
function unsettledKeys(slot: string): string[] {
  const found = names(`${slot}:`);
  const ordered = new Map<string, boolean>();
  for (const name of found) {
    const request = readRequest(name);
    if (request) ordered.set(request.key, !!request.orderId || !!ordered.get(request.key));
  }
  return [...ordered]
    .filter(([key, made]) => !made && !found.includes(abandonedMark(slot, key)))
    .map(([key]) => key);
}

/**
 * The orders that were not simply confirmed, by the key they were made under,
 * each with the request that first brought it. Requests set aside count, and so
 * do expired purchases: their order id may have only just arrived.
 */
function doubtedOrders(slot: string): Map<string, Sent> {
  const byKey = new Map<string, Sent[]>();
  for (const name of names(`${slot}:`)) {
    const request = readRequest(name);
    // An intent is not yet a request.
    if (!request || request.unclaimed) continue;
    byKey.set(request.key, [...(byKey.get(request.key) ?? []), request]);
  }
  const doubted = new Map<string, Sent>();
  byKey.forEach((requests, key) => {
    const [made] = requests
      .filter((request) => request.orderId)
      .sort((a, b) => a.answeredAt! - b.answeredAt!);
    const [firstTry] = requests
      .filter((request) => !request.found)
      .sort((a, b) => a.sentAt - b.sentAt);
    if (made && (!firstTry?.orderId || requests.some((r) => r.error !== undefined))) {
      doubted.set(key, made);
    }
  });
  return doubted;
}

/** The latest such order that this tab has not shown. */
function orderToShow(slot: string): Sent | undefined {
  return [...doubtedOrders(slot).values()]
    .filter((made) => !shownHere.has(made.orderId!))
    .sort((a, b) => b.answeredAt! - a.answeredAt!)[0];
}

/**
 * Takes the buyer to an order in place of a purchase. `earlier` has the page say
 * that the new selection was not ordered.
 */
function showInstead(
  made: Sent,
  wanted: Pick<Sent, "kind" | "planId" | "fields">
): PlaceOrderState {
  const same =
    made.kind === wanted.kind &&
    made.planId === wanted.planId &&
    selection(made.fields) === selection(wanted.fields);
  return same ? { orderId: made.orderId } : { orderId: made.orderId, earlier: true };
}

/**
 * Gives up an earlier purchase. The result is null once it can never become an
 * order, and otherwise what the press comes to instead of a new purchase.
 */
async function giveUp(
  slot: string,
  buyer: string,
  key: string,
  abandon: Abandon
): Promise<PlaceOrderState | null> {
  const records = names(`${slot}:${key}:`).flatMap((name): [string, Sent][] => {
    const request = readRequest(name);
    return request ? [[name, request]] : [];
  });
  // Set aside first: should the answer be lost, the key must not be sent again.
  records.forEach(([name]) => write(name + DISMISSED, true));

  let answer: AbandonState;
  try {
    answer = await abandon(key, buyer);
  } catch (error) {
    if (isRedirect(error)) return {};
    answer = {};
  }
  if (answer.otherBuyer) {
    setAccount(null);
    return {};
  }
  if (answer.orderId) {
    const latest = records.map(([, request]) => request).sort((a, b) => b.sentAt - a.sentAt)[0];
    const made = { ...latest, orderId: answer.orderId, found: true, answeredAt: Date.now() };
    write(`${slot}:${key}:${newKey()}`, made);
    return { orderId: answer.orderId, earlier: true };
  }
  if (!answer.abandoned) {
    return {
      error: "We couldn’t check your earlier purchase, so nothing new was ordered. Please try again.",
    };
  }
  write(abandonedMark(slot, key), true);
  return null;
}

/**
 * The buyer has read that no order could be confirmed and starts afresh. This
 * sets aside only the requests that said so and those too old to make an order:
 * one another tab has just sent still counts, and keeps the purchase unresolved.
 */
export function startOver(ticketId: string, { buyer, key }: Purchase) {
  const slot = slotOf(ticketId, buyer);
  for (const [name, request] of requestsIn(slot)) {
    if (request.key !== key || request.orderId) continue;
    if (request.answeredAt !== undefined || Date.now() - request.sentAt >= IN_FLIGHT_MS) {
      write(name + DISMISSED, true);
    }
  }
  void unclaim(slot, key);
}

type Claimed = "claimed" | "taken" | "unavailable";

/**
 * Runs `change` on the claims that all tabs share, in one IndexedDB transaction,
 * so that tabs take turns. localStorage cannot settle who starts a purchase: two
 * tabs can both read no record, and one tab's write does not reach another at
 * once, not even under a Web Lock. Answers "unavailable" where the browser gives
 * no IndexedDB.
 */
function withClaims(
  change: (claims: IDBObjectStore, refuse: () => void) => void
): Promise<Claimed> {
  return new Promise((resolve) => {
    let refused = false;
    const settle = (claimed: Claimed) => {
      clearTimeout(giveUp);
      resolve(claimed);
    };
    const unavailable = () => settle("unavailable");
    // Some browsers can leave a database request unanswered.
    const giveUp = setTimeout(unavailable, 1_000);
    try {
      const opening = indexedDB.open("purchases", 1);
      opening.onupgradeneeded = () => opening.result.createObjectStore("claims");
      opening.onerror = unavailable;
      opening.onsuccess = () => {
        const database = opening.result;
        try {
          const transaction = database.transaction("claims", "readwrite");
          transaction.oncomplete = () => {
            database.close();
            settle(refused ? "taken" : "claimed");
          };
          transaction.onabort = () => {
            database.close();
            unavailable();
          };
          change(transaction.objectStore("claims"), () => {
            refused = true;
          });
        } catch {
          database.close();
          unavailable();
        }
      };
    } catch {
      unavailable();
    }
  });
}

interface Claim {
  key: string;
  at: number;
}

/**
 * Claims the slot for the request about to be sent under `key`. "taken" when
 * another tab has just sent one that this tab has not seen among `purchases`.
 */
const claim = (slot: string, key: string, purchases: Purchase[]) =>
  withClaims((claims, refuse) => {
    const reading = claims.get(slot);
    reading.onsuccess = () => {
      const held = reading.result as Claim | undefined;
      const unseen =
        held && !purchases.some((p) => p.key === held.key && p.sentAt >= held.at);
      if (unseen && Date.now() - held.at < CLAIM_MS) refuse();
      else claims.put({ key, at: Date.now() }, slot);
    };
  });

/** Gives up a claim, unless another purchase holds it by now. */
const unclaim = (slot: string, key: string) =>
  withClaims((claims) => {
    const reading = claims.get(slot);
    reading.onsuccess = () => {
      if ((reading.result as Claim | undefined)?.key === key) claims.delete(slot);
    };
  });

/**
 * Stands in for the claim where there is no IndexedDB to make one. The tab has
 * stored what it is about to send; this gives other tabs' records time to arrive
 * and says whether one of them goes first. Two orders become much less likely
 * this way, but unlike a claim it cannot rule them out.
 */
async function givesWay(slot: string, mine: Sent, seen: Set<string>): Promise<boolean> {
  await new Promise((resolve) => setTimeout(resolve, ARRIVAL_MS));
  return requestsIn(slot).some(
    ([, other]) =>
      other.key !== mine.key &&
      !seen.has(other.key) &&
      (!other.unclaimed ||
        other.startedAt < mine.startedAt ||
        (other.startedAt === mine.startedAt && other.key < mine.key))
  );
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
  const { key, buyer, kind, planId, fields, startedAt } = purchase;
  const slot = slotOf(ticketId, buyer);
  const request: Sent = { key, buyer, kind, planId, fields, startedAt, sentAt: Date.now() };
  // This request's own record.
  const name = `${slot}:${key}:${newKey()}`;
  const form = new FormData();
  for (const [field, value] of fields) form.append(field, value);
  form.set("idempotencyKey", key);
  form.set("buyer", buyer);

  if (quiet) sending.add(key);
  write(name, request);

  let answer: PlaceOrderState;
  try {
    answer = await place({}, form);
  } catch (error) {
    // Sent to sign in: the request was not passed on.
    answer = isRedirect(error) ? { blocked: true } : { unanswered: true };
  }
  if (quiet) {
    sending.delete(key);
    refreshPurchases();
  }
  // Signed in to someone else by now.
  if (answer.otherBuyer) setAccount(null);

  if (answer.orderId) {
    write(name, { ...request, orderId: answer.orderId, answeredAt: Date.now() });
    return { orderId: answer.orderId };
  }
  if (answer.blocked || answer.otherBuyer) {
    // Turned away before it could reach order-service: it asked for nothing.
    write(name, null);
    await unclaim(slot, key);
  } else if (!answer.unanswered) {
    write(name, { ...request, error: answer.error, answeredAt: Date.now() });
  }

  const now = purchasesIn(slot).find((p) => p.key === key);
  // Nothing was ever asked for, or the buyer has moved on.
  if (!now) return { error: answer.error };
  // Another request may have found the order while this one was out.
  if (now.status === "ordered") {
    return { orderId: now.orderId };
  }
  if (answer.unanswered || now.status === "checking") return {};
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
  abandon: Abandon;
  /** Resolves to the signed-in account. */
  identify: () => Promise<string>;
}

/**
 * One press of a buy button. `openedAt` is when the pressing view appeared: the
 * same selection ordered since then is that order, not a second one. Whether an
 * order has to be shown first does not depend on it.
 */
export async function buy(
  ticketId: string,
  { kind, planId, place, abandon, identify }: Intent,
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
  clearExpired(slot);
  const purchases = purchasesIn(slot);
  // Still unresolved, so nothing new may be bought: the page is checking it.
  if (purchases.some((p) => p.status === "checking")) return {};
  const wanted = { kind, planId, fields };
  const unshown = orderToShow(slot);
  if (unshown) return showInstead(unshown, wanted);
  const [earlier] = purchases;
  const same =
    earlier &&
    earlier.kind === kind &&
    earlier.planId === planId &&
    selection(earlier.fields) === selection(fields);
  if (
    same &&
    earlier.status === "ordered" &&
    earlier.settledAt! > openedAt &&
    // One that had to be shown, and has been, does not hold this tab again.
    !(shownHere.has(earlier.orderId!) && doubtedOrders(slot).has(earlier.key))
  ) {
    return { orderId: earlier.orderId };
  }
  // The error may have hidden a saved order, so the same key is asked again.
  // Where there is none, order-service treats it as a new attempt.
  const refused = same && earlier.status === "refused" ? earlier : undefined;

  const seen = new Set(purchases.map((p) => p.key));
  // Before claiming: a claim would run out while order-service is being asked.
  for (const old of unsettledKeys(slot)) {
    if (old === refused?.key) continue;
    const instead = await giveUp(slot, buyer, old, abandon);
    if (instead) return instead;
    // A claim left by a purchase set aside earlier must not hold off this one. That
    // of a purchase just read stays: another tab may have sent it again since.
    if (!seen.has(old)) await unclaim(slot, old);
  }

  const key = refused?.key ?? newKey();
  const claimed = await claim(slot, key, purchases);
  if (claimed === "taken") return {};
  // Another tab may have started something since the purchases were read.
  if (purchasesIn(slot).some((p) => p.status === "checking" || !seen.has(p.key))) {
    await unclaim(slot, key);
    return {};
  }
  if (refused) return sendPurchase(ticketId, refused, place, { quiet: true });

  const now = Date.now();
  const purchase: Purchase = {
    key,
    buyer,
    kind,
    planId,
    fields,
    startedAt: now,
    sentAt: now,
    status: "checking",
  };
  if (claimed === "claimed") {
    return sendPurchase(ticketId, purchase, place, { quiet: true });
  }

  const intent = `${slot}:${key}:intent`;
  const mine: Sent = { key, buyer, kind, planId, fields, startedAt: now, sentAt: now };
  sending.add(key);
  write(intent, { ...mine, unclaimed: true });
  if (await givesWay(slot, mine, seen)) {
    sending.delete(key);
    write(intent, null);
    return {};
  }
  // The request's own record is stored before this first waits, so the purchase
  // is never without one.
  const sent = sendPurchase(ticketId, purchase, place, { quiet: true });
  write(intent, null);
  return sent;
}
