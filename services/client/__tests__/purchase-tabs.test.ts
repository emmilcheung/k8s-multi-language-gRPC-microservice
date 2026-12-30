/**
 * Several tabs of one browser working on the same purchases. Each tab is its own
 * copy of the page's modules over one shared storage, and the test decides when
 * each request is answered. order-service is stood in for by one order per key.
 *
 * localStorage cannot read and write in one step, so any step of one tab may work
 * from what it read before another tab's step. The pairs below are each run both
 * ways round, with the second step reading storage as it is and as it was.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { PlaceOrderState } from "@/app/actions/orders";
import { fakeIndexedDB } from "./fake-indexeddb";

type Reply = PlaceOrderState | "redirect";

interface Request {
  key: string;
  quantity: string;
  reply: (reply: Reply) => void;
  answered?: boolean;
  /** Ends once the tab that sent it has dealt with the reply. */
  done?: Promise<PlaceOrderState>;
}

/** What order-service keeps. */
const orders = new Map<string, string>();
const save = (key: string): PlaceOrderState => {
  if (!orders.has(key)) orders.set(key, `order-${orders.size + 1}`);
  return { orderId: orders.get(key)! };
};

/** Every request any tab has sent, in the order they left. */
let requests: Request[] = [];

async function tab(buyer = "buyer-1") {
  vi.resetModules();
  const page = await import("@/lib/purchase-intent");
  page.setAccount(buyer);
  const place = (_previous: PlaceOrderState, form: FormData) =>
    new Promise<PlaceOrderState>((resolve, reject) => {
      const request: Request = {
        key: String(form.get("idempotencyKey")),
        quantity: String(form.get("quantity")),
        reply: (reply) => {
          request.answered = true;
          if (reply !== "redirect") resolve(reply);
          else reject(Object.assign(new Error(reply), { digest: "NEXT_REDIRECT;replace;/signin" }));
        },
      };
      requests.push(request);
    });

  /** Runs `act` until it has ended or sent its request, whichever comes first. */
  async function untilSent(act: () => Promise<PlaceOrderState>) {
    const before = requests.length;
    const done = act();
    let outcome: PlaceOrderState | undefined;
    void done.then((value) => (outcome = value));
    await vi.waitFor(() => expect(requests.length > before || outcome).toBeTruthy(), {
      interval: 1,
      // Longer than a tab waits for a database that does not answer.
      timeout: 3_000,
    });
    const request = requests[before] as Request | undefined;
    if (request) request.done = done;
    return { done, outcome, request };
  }

  const opened = Date.now();
  return {
    page,
    /** A press of the buy button, on a view that appeared when the tab did. */
    press(quantity = "1", openedAt = opened) {
      const form = new FormData();
      form.set("quantity", quantity);
      const identify = async () => buyer;
      return untilSent(() => page.buy("t", { kind: "ga", place, identify }, form, openedAt));
    },
    /** What the page's background check does. */
    check() {
      const current = page.shownPurchase("t");
      return untilSent(async () =>
        current?.status === "checking" ? page.sendPurchase("t", current, place) : {}
      );
    },
    /** The "Start a new order" button, which the page shows with a refusal. */
    async startOver() {
      const current = page.shownPurchase("t");
      if (current?.status === "refused") page.startOver("t", current);
    },
    shown: () => page.shownPurchase("t"),
  };
}

type Tab = Awaited<ReturnType<typeof tab>>;

/**
 * Presses in a newly opened tab and lets the page finish: it checks while the
 * purchase is unresolved, and every request is answered with the order.
 */
async function buyAgain(quantity = "1") {
  await passes(6_000);
  const page = await tab();
  let sent = await page.press(quantity, Date.now());
  if (!sent.request && !sent.outcome?.orderId) sent = await page.check();
  sent.request?.reply(save(sent.request.key));
  return { ...(await sent.done), key: sent.request?.key };
}

/** Time passes, as it does for the claim a new purchase makes. */
const passes = async (ms: number) => vi.setSystemTime(Date.now() + ms);

const snapshot = () =>
  new Map(Object.keys(localStorage).map((name) => [name, localStorage.getItem(name)!]));

const restore = (stored: Map<string, string>) => {
  localStorage.clear();
  stored.forEach((value, name) => localStorage.setItem(name, value));
};

/**
 * Runs `write` as a tab that was paused after reading: it reads storage as it was
 * at `seen`, and what it then writes or removes lands on what is there now.
 * Returns the names it wrote.
 */
async function paused(seen: Map<string, string>, write: () => Promise<unknown>) {
  const now = snapshot();
  restore(seen);
  const writes: [string, string | null][] = [];
  const { setItem, removeItem } = Storage.prototype;
  const spies = [
    vi.spyOn(Storage.prototype, "setItem").mockImplementation(function (this: Storage, name, value) {
      writes.push([name, value]);
      setItem.call(this, name, value);
    }),
    vi.spyOn(Storage.prototype, "removeItem").mockImplementation(function (this: Storage, name) {
      writes.push([name, null]);
      removeItem.call(this, name);
    }),
  ];
  try {
    await write();
  } finally {
    spies.forEach((spy) => spy.mockRestore());
    restore(now);
    for (const [name, value] of writes) {
      if (value === null) localStorage.removeItem(name);
      else localStorage.setItem(name, value);
    }
  }
  return writes.map(([name]) => name);
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.stubGlobal("indexedDB", fakeIndexedDB());
  orders.clear();
  requests = [];
  localStorage.clear();
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

/** Two tabs have sent the first purchase, which order-service has saved. */
async function twoRequestsOut() {
  const first = await tab();
  const second = await tab();
  const pressed = await first.press();
  const key = pressed.request!.key;
  save(key);
  await passes(6_000);
  const checked = await second.check();
  return { first, second, pressed, checked, key };
}

describe("a late answer in one tab while another starts a newer purchase", () => {
  it("leaves the newer purchase to be recovered, so two purchases make two orders", async () => {
    const { pressed, checked } = await twoRequestsOut();
    pressed.request!.reply(save(pressed.request!.key));
    await pressed.done;
    // The second tab reads storage here, and is paused before it writes.
    const seen = snapshot();

    await passes(6_000);
    const later = await tab();
    const bought = await later.press("1", Date.now());
    const newer = bought.request!.key;
    save(newer);
    bought.request!.reply({ unanswered: true });
    await bought.done;

    await paused(seen, async () => {
      checked.request!.reply(save(checked.request!.key));
      await checked.done;
    });

    expect(await buyAgain()).toEqual({ orderId: "order-2", key: newer });
    expect(orders.size).toBe(2);
  });
});

describe("a repeat sent near the end of the time a purchase is kept", () => {
  it("is still remembered after it, so its saved order is not made again", async () => {
    await answer(await (await tab()).press(), "a refusal");
    await passes(20 * 60_000 - 1_000);
    const repeated = await (await tab()).press("1", Date.now());
    const { key } = repeated.request!;
    await answer(repeated, "no answer although it saved");
    await passes(2_000);

    expect(await buyAgain()).toEqual({ orderId: "order-1", key });
    expect(orders.size).toBe(1);
  });
});

/** What became of one request: whether order-service saved it, and what came back. */
const replies = {
  "the order": { saves: true, reply: (key: string) => save(key) },
  "an error although it saved": { saves: true, reply: () => ({ error: "Failed" }) },
  "a refusal": { saves: false, reply: () => ({ error: "Sold out" }) },
  "no answer although it saved": { saves: true, reply: () => ({ unanswered: true }) },
  "no answer": { saves: false, reply: () => ({ unanswered: true }) },
  "the gateway turning it away": { saves: false, reply: () => ({ error: "No", blocked: true }) },
  "the sign-in redirect": { saves: false, reply: () => "redirect" as const },
  "another account": { saves: false, reply: () => ({ otherBuyer: true }) },
};
type ReplyName = keyof typeof replies;
const replyNames = Object.keys(replies) as ReplyName[];

type Sent = Awaited<ReturnType<Tab["press"]>>;

async function answer({ request, done }: Sent, name: ReplyName) {
  if (replies[name].saves) save(request!.key);
  request!.reply(replies[name].reply(request!.key));
  await done;
}

/** One thing a tab does, and the keys of the purchases it may touch while doing it. */
interface Step {
  name: string;
  run: () => Promise<unknown>;
  keys: () => (string | undefined)[];
}

interface World {
  /** Keys of purchases too old to matter, whose records any press may clear away. */
  expired?: string[];
  /** The steps that can come next, by two different tabs. */
  steps: () => Promise<Step[]>;
}

const replySteps = (who: string, sent: Sent) =>
  replyNames.map(
    (name): Step => ({
      name: `${who} gets ${name}`,
      run: () => answer(sent, name),
      keys: () => [sent.request!.key],
    })
  );

/** The buttons of newly opened tabs, on views older than any purchase made next. */
async function buttons(): Promise<Step[]> {
  const openedAt = Date.now();
  const tabs = [await tab(), await tab(), await tab()];
  const press = (who: string, page: Tab, quantity: string): Step => {
    let sent: Sent | undefined;
    return {
      name: `${who} presses for ${quantity}`,
      run: async () => (sent = await page.press(quantity, openedAt)),
      keys: () => [sent?.request?.key],
    };
  };
  let givenUp: string | undefined;
  return [
    press("a third tab", tabs[0], "1"),
    press("a fourth tab", tabs[1], "2"),
    {
      name: "a fifth tab starts over",
      run: async () => {
        givenUp = tabs[2].shown()?.key;
        await tabs[2].startOver();
      },
      keys: () => [givenUp],
    },
  ];
}

const worlds: Record<string, () => Promise<World>> = {
  "nothing bought yet": async () => ({ steps: buttons }),
  "two requests out": async () => {
    const [first, second] = [await tab(), await tab()];
    const pressed = await first.press();
    await passes(6_000);
    const checked = await second.check();
    return {
      steps: async () => [
        ...replySteps("the first tab", pressed),
        ...replySteps("the second tab", checked),
        ...(await buttons()),
      ],
    };
  },
  "a slow request out after a refusal": async () => {
    const [first, second] = [await tab(), await tab()];
    const pressed = await first.press();
    await passes(61_000);
    await answer(await second.check(), "a refusal");
    return {
      steps: async () => [...replySteps("the first tab", pressed), ...(await buttons())],
    };
  },
  "a refusal that may hide an order": async () => {
    const [first, second] = [await tab(), await tab()];
    await answer(await first.press(), "no answer although it saved");
    await passes(61_000);
    await answer(await second.check(), "an error although it saved");
    return { steps: buttons };
  },
  "a refusal answered at once": async () => {
    await answer(await (await tab()).press(), "a refusal");
    await passes(6_000);
    return { steps: buttons };
  },
  "a purchase too old to keep": async () => {
    const [first, second] = [await tab(), await tab()];
    const pressed = await first.press();
    await passes(61_000);
    await answer(await second.check(), "a refusal");
    await (await tab()).startOver();
    await passes(20 * 60_000);
    return {
      expired: [pressed.request!.key],
      steps: async () => [...replySteps("the first tab", pressed), ...(await buttons())],
    };
  },
  "an order made": async () => {
    await answer(await (await tab()).press(), "the order");
    await passes(6_000);
    return { steps: buttons };
  },
};

/** The tab a step belongs to: one tab takes one step of a pair. */
const who = (step: Step) => step.name.split(/ (?=gets|presses|starts)/)[0];

/** The request records, and the marks of those a buyer has moved on from. */
const stored = () =>
  [...snapshot()]
    .filter(([name]) => !name.endsWith(":dismissed"))
    .map(([name, value]) => ({
      ...(JSON.parse(value) as { key: string; orderId?: string }),
      dismissed: localStorage.getItem(`${name}:dismissed`) !== null,
    }));

async function runPair(world: string, one: string, two: string, stale: boolean) {
  localStorage.clear();
  orders.clear();
  requests = [];
  vi.stubGlobal("indexedDB", fakeIndexedDB());
  const { expired = [], steps: next } = await worlds[world]();
  const steps = await next();
  const find = (name: string) => steps.find((step) => step.name === name)!;
  const [first, second] = [find(one), find(two)];
  const context = `${one}, then ${two}${stale ? " from what it read before" : ""}`;

  const before = snapshot();
  const firstWrote = await paused(before, first.run);
  const sentBefore = requests.length;
  let unresolved = false;
  const secondWrote = await paused(stale ? before : snapshot(), async () => {
    unresolved = (await tab()).shown()?.status === "checking";
    await second.run();
  });

  // Neither step wrote or removed anything but what belonged to its own purchase.
  const isExpired = (name: string) => expired.some((key) => name.includes(`:${key}:`));
  for (const [step, wrote] of [[first, firstWrote], [second, secondWrote]] as const) {
    for (const name of wrote.filter((name) => !isExpired(name))) {
      expect(step.keys().some((key) => key && name.includes(`:${key}:`)), context).toBe(true);
    }
  }
  const both = firstWrote.filter((name) => secondWrote.includes(name));
  expect(both.filter((name) => !isExpired(name)), context).toEqual([]);

  // A press that read an unresolved purchase asked for nothing new.
  if (unresolved && two.includes("presses")) expect(requests.length, context).toBe(sentBefore);

  // Two presses at the same instant send one request between them.
  if (stale && one.includes("presses") && two.includes("presses")) {
    expect(requests.length, context).toBe(sentBefore);
  }

  const told = [one, two].some((name) => name.endsWith("gets the order"));
  for (const [key, orderId] of orders) {
    if (expired.includes(key)) continue;
    // A saved order's key is still there to ask again with, and an order id any
    // tab was told is not lost.
    expect(recordsOf(key).length, context).toBeGreaterThan(0);
    if (told) expect(recordsOf(key).map((request) => request.orderId), context).toContain(orderId);
  }

  await recover(context, expired);
}

const recordsOf = (key: string) => stored().filter((request) => request.key === key);

/**
 * Answers whatever is still out, then buys the same again wherever a saved order
 * is not yet known: that asks with its own key, so no further order is made.
 */
async function recover(context: string, expired: string[]) {
  for (const request of requests.filter((r) => !r.answered)) {
    request.reply(save(request.key));
    await request.done;
  }
  for (const [key, orderId] of [...orders]) {
    const kept = recordsOf(key);
    if (expired.includes(key)) continue;
    if (kept.some((r) => r.orderId) || kept.every((r) => r.dismissed)) continue;
    await passes(6_000);
    const page = await tab();
    const first = requests.findIndex((request) => request.key === key);
    const { quantity } = requests[first];
    // Once the buyer changes the selection, an order hidden by errors is not asked for again.
    if (requests.slice(first).some((request) => request.quantity !== quantity)) continue;
    let sent = await page.press(quantity, Date.now());
    if (!sent.request) sent = await page.check();
    expect(sent.request?.key, context).toBe(key);
    await answer(sent, "the order");
    expect(recordsOf(key).map((r) => r.orderId), context).toContain(orderId);
  }
}

describe.each(Object.keys(worlds))("two tabs with %s", (world) => {
  it("lose no purchase, whichever of their steps reads first", async () => {
    const names = (await (await worlds[world]()).steps()).map((step) => step.name);
    let pairs = 0;
    for (const one of names) {
      for (const two of names) {
        if (who({ name: one } as Step) === who({ name: two } as Step)) continue;
        for (const stale of [false, true]) {
          await runPair(world, one, two, stale);
          pairs++;
        }
      }
    }
    expect(pairs).toBeGreaterThan(0);
  }, 60_000);
});

describe("one tab after another", () => {
  it.each([0, 6_000])("buys again on purpose %i ms after an order", async (later) => {
    await answer(await (await tab()).press(), "the order");
    await passes(later);
    await passes(1);

    const again = await (await tab()).press("1", Date.now());
    await answer(again, "the order");

    expect(orders.size).toBe(2);
  });

  it("can press again at once after a repeat was turned away", async () => {
    await answer(await (await tab()).press(), "a refusal");
    await passes(6_000);
    await answer(await (await tab()).press(), "the gateway turning it away");

    expect((await (await tab()).press()).request).toBeDefined();
  });

  it("looks again before sending, however old its first read", async () => {
    const [first, second] = [await tab(), await tab()];
    await first.press();
    // The first tab's claim no longer holds anyone off.
    await passes(6_000);
    const blind = vi.spyOn(Storage.prototype, "getItem").mockReturnValue(null);
    const database = fakeIndexedDB();
    // The first tab's record arrives after the second has read, before it sends.
    vi.stubGlobal("indexedDB", { open: () => (blind.mockRestore(), database.open()) });

    await second.press("2");

    expect(requests).toHaveLength(1);
  });

  it("can buy at once after starting over", async () => {
    const [first, second] = [await tab(), await tab()];
    await answer(await first.press(), "no answer");
    await passes(61_000);
    await answer(await second.check(), "a refusal");
    const page = await tab();
    await page.startOver();

    const next = await page.press();

    expect(next.request!.key).not.toBe(requests[0].key);
  });
});

/** A browser whose database never answers. */
const silent = { open: () => ({}) };

describe.each([
  ["has no IndexedDB", undefined],
  ["gets no answer from IndexedDB", silent],
])("where the browser %s", (_case, indexed) => {
  beforeEach(() => vi.stubGlobal("indexedDB", indexed));

  it("sends one request for tabs pressing at the same instant", async () => {
    const pages = [await tab(), await tab(), await tab()];

    const sent = await Promise.all(pages.map((page) => page.press()));

    expect(requests).toHaveLength(1);
    expect(sent.filter((press) => press.request?.done === press.done)).toHaveLength(1);
    // What a tab wrote before giving way is gone again.
    expect(stored()).toHaveLength(1);
  });

  it("lets the earlier of two tabs that wrote unseen go ahead", async () => {
    const [first, second] = [await tab(), await tab()];
    const blind = vi.spyOn(Storage.prototype, "getItem").mockReturnValue(null);
    setTimeout(() => blind.mockRestore(), 60);

    const earlier = first.press("1");
    await new Promise((resolve) => setTimeout(resolve, 20));
    await passes(5);
    await Promise.all([earlier, second.press("2")]);

    expect(requests.map((request) => request.quantity)).toEqual(["1"]);
  });

  it("gives way to a request its first read missed", async () => {
    const [first, second] = [await tab(), await tab()];
    await first.press();
    const blind = vi.spyOn(Storage.prototype, "getItem").mockReturnValue(null);
    setTimeout(() => blind.mockRestore(), 50);

    await second.press("2");

    expect(requests).toHaveLength(1);
  });

  it("still blocks a purchase for an older one that is unresolved", async () => {
    // Writes that take longer than a tab waits leave two requests out.
    const [first, second] = [await tab(), await tab()];
    const seen = snapshot();
    const lost = await first.press();
    await passes(1);
    let made!: Sent;
    await paused(seen, async () => (made = await second.press("2")));
    await answer(made, "the order");
    await answer(lost, "no answer");
    await passes(6_000);

    await (await tab()).press("2", Date.now());

    expect(requests).toHaveLength(2);
  });
});
