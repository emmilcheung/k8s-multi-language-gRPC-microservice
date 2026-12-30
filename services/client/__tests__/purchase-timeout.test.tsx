/**
 * An order that takes longer than the page waits, for each way of buying. The
 * real buy components and server actions run against a stand-in for
 * order-service that keeps one order per idempotency key, as the real one does.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { HoldSeatsDocument } from "@/lib/graphql/generated";
import type { SeatingPlan } from "@/lib/types";

const shop = vi.hoisted(() => ({
  /** What the next requests do, in turn; once used up they are answered. */
  steps: [] as (string | { refuse: string })[],
  orders: new Map<string, string>(),
  keys: [] as string[],
  /** Requests still running on the server after the page stopped waiting. */
  unfinished: [] as (() => void)[],
  /** Ends the requests that were left hanging, so that no test inherits one. */
  hanging: [] as (() => void)[],
  account: "buyer-1",
}));
const push = vi.hoisted(() => vi.fn());

vi.mock("next/navigation", () => ({
  useRouter: () => ({ push, replace: vi.fn(), refresh: vi.fn() }),
  redirect: vi.fn(),
  notFound: vi.fn(),
}));
vi.mock("next/cache", () => ({ revalidatePath: vi.fn() }));
vi.mock("next/headers", () => ({ cookies: async () => ({ get: () => ({ value: "t" }) }) }));
vi.mock("@/lib/server-utils", async () => ({
  ...(await vi.importActual<object>("@/lib/server-utils")),
  getValidAccessToken: async () =>
    `h.${Buffer.from(JSON.stringify({ sub: shop.account })).toString("base64url")}.s`,
  isTokenLive: () => true,
}));

vi.mock("@/lib/graphql/execute", () => ({
  executeQuery: async () => ({
    ticket: { id: "t", title: "Show", priceDecimal: "20", seatingPlan: { id: "p" } },
  }),
  executeMutation: async (_document: unknown, { input }: { input: { idempotencyKey?: string } }) => {
    const key = input.idempotencyKey ?? `unkeyed-${shop.keys.length}`;
    shop.keys.push(key);
    const save = () => {
      if (!shop.orders.has(key)) shop.orders.set(key, `order-${shop.orders.size + 1}`);
      const order = { id: shop.orders.get(key)! };
      return { createOrder: order, createSeatedOrder: order };
    };
    const { ApiError } = await import("@/lib/api-error");
    const lost = () => new ApiError(502, "The operation was aborted due to timeout");
    const refused = (message: string) =>
      new ApiError(400, message, { graphQLErrors: [{ message }] });
    const step = shop.steps.shift();
    if (step === "saved, answer lost") {
      save();
      throw lost();
    }
    if (step === "not saved yet, answer lost") {
      shop.unfinished.push(save);
      throw lost();
    }
    if (step === "never answers") {
      shop.unfinished.push(save);
      return new Promise((_, reject) => shop.hanging.push(() => reject(lost())));
    }
    if (step === "saved, answered with an error") {
      save();
      throw refused("INTERNAL_ERROR");
    }
    // A repeat of a key that already has an order is answered with it.
    if (shop.orders.has(key)) return save();
    if (typeof step === "object") {
      throw refused(step.refuse);
    }
    return save();
  },
}));

const seatPlan = vi.hoisted(() => ({
  id: "p", name: "Hall", status: "active", maxSeatsPerOrder: 4, assignmentMode: "manual",
  sections: [{ id: "floor", name: "Floor", type: "seated", rowCount: 1, columnCount: 2, price: null }],
}));
vi.mock("@/lib/api", async () => ({
  ...(await vi.importActual<object>("@/lib/api")),
  serverApi: async () => seatPlan,
}));
vi.mock("@/app/actions/venues", () => ({ fetchPriceTiers: async () => [] }));
vi.mock("@/app/_lib/urql-client", () => ({
  UrqlProvider: ({ children }: React.PropsWithChildren) => children,
}));
vi.mock("urql", () => {
  const seats = {
    seatingPlan: {
      sections: [{ id: "floor", seats: [{ id: "s1", label: "A1", status: "AVAILABLE" }] }],
    },
  };
  const zones = {
    seatingPlan: {
      status: "ACTIVE",
      sections: [{ id: "a", name: "Floor", type: "GA", price: "20", availableSeats: 6 }],
    },
  };
  const hold = async ({ seatIds }: { seatIds: string[] }) => ({
    data: { holdSeats: { held: seatIds } },
  });
  return {
    useQuery: ({ query }: { query: { definitions: { name?: { value: string } }[] } }) => [
      {
        data: query.definitions[0].name?.value === "ZoneBalances" ? zones : seats,
        operation: { context: {} },
      },
      () => {},
    ],
    useMutation: (document: unknown) => [{}, document === HoldSeatsDocument ? hold : async () => ({})],
  };
});

const zonePlan = {
  id: "p", maxSeatsPerOrder: 5, sections: [{ id: "a", type: "ga", price: "20" }],
} as SeatingPlan;

// Imported when used, so that a test can reload the page's modules.
const purchaseButton = async () => (await import("@/components/purchase-button")).PurchaseButton;
const seatsPage = async () =>
  (await import("@/app/tickets/[ticketId]/seats/page")).default({
    params: Promise.resolve({ ticketId: "t" }),
  });

const ways = {
  "general admission": {
    open: async () => {
      const PurchaseButton = await purchaseButton();
      return <PurchaseButton ticketId="t" />;
    },
    press: async () => fireEvent.click(screen.getByRole("button", { name: "Purchase Ticket" })),
    busy: /Processing/,
  },
  "chosen seats": {
    open: seatsPage,
    press: async () => {
      if (!screen.queryByRole("button", { name: "Reserve 1 Seat" })) {
        fireEvent.click(screen.getByRole("button", { name: /Seat A1/ }));
      }
      fireEvent.click(await screen.findByRole("button", { name: "Reserve 1 Seat" }));
    },
    busy: /Reserving/,
  },
  "priced zones": {
    open: async () => {
      const { ZonePicker } = await import("@/components/zone-picker");
      return <ZonePicker ticketId="t" plan={zonePlan} basePrice="20" />;
    },
    press: async () => fireEvent.click(screen.getByRole("button", { name: "Continue to order" })),
    busy: /Reserving/,
  },
  "automatically assigned seats": {
    open: seatsPage,
    press: async () => fireEvent.click(screen.getByRole("button", { name: "Find Best Seats" })),
    busy: /Reserving/,
  },
};

/** The little of IndexedDB the claim uses. Transactions take turns, as real ones do. */
function fakeIndexedDB() {
  const rows = new Map<string, unknown>();
  let turn = Promise.resolve();
  const database = {
    createObjectStore: () => {},
    close: () => {},
    transaction: () => {
      const steps: (() => void)[] = [];
      const transaction = {
        oncomplete: null as null | (() => void),
        onabort: null,
        objectStore: () => ({
          get: (key: string) => {
            const request = { result: undefined as unknown, onsuccess: null as null | (() => void) };
            steps.push(() => {
              request.result = rows.get(key);
              request.onsuccess?.();
            });
            return request;
          },
          put: (value: unknown, key: string) => void steps.push(() => rows.set(key, value)),
          delete: (key: string) => void steps.push(() => rows.delete(key)),
        }),
      };
      turn = turn.then(() => {
        while (steps.length) steps.shift()!();
        transaction.oncomplete?.();
      });
      return transaction;
    },
  };
  return {
    open: () => {
      const request = {
        result: database,
        onupgradeneeded: null as null | (() => void),
        onsuccess: null as null | (() => void),
        onerror: null,
      };
      void Promise.resolve().then(() => {
        request.onupgradeneeded?.();
        request.onsuccess?.();
      });
      return request;
    },
  };
}

/** A press of the general admission button, without the view. */
async function pressing(answer: (key: string) => Promise<object> | object) {
  vi.resetModules();
  const { buy } = await import("@/lib/purchase-intent");
  return (quantity = "1") => {
    const form = new FormData();
    form.set("quantity", quantity);
    const place = async (_previous: unknown, data: FormData) =>
      answer(String(data.get("idempotencyKey")));
    return buy("t", { kind: "ga", place, identify: async () => shop.account }, form, Date.now());
  };
}

const button = () => screen.getByRole("button", { name: "Purchase Ticket" });
const kept = (buyer: string) =>
  JSON.parse(window.localStorage.getItem(`purchase:t:${buyer}`) ?? "null");

async function open(way: keyof typeof ways) {
  seatPlan.assignmentMode = way === "chosen seats" ? "manual" : "auto";
  const { PurchaseRecovery } = await import("@/components/purchase-recovery");
  const view = render(
    <>
      <PurchaseRecovery ticketId="t" />
      {await ways[way].open()}
    </>
  );
  return { ...view, press: ways[way].press };
}

const passes = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));
const notice = () => screen.queryByText(/still checking your order/i);
const failure = () => screen.queryByText(/timeout|aborted|couldn’t reserve|INTERNAL_ERROR/i);

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  shop.steps = [];
  shop.orders.clear();
  shop.keys = [];
  shop.unfinished = [];
  shop.hanging = [];
  shop.account = "buyer-1";
  push.mockClear();
  window.localStorage.clear();
  vi.stubGlobal("indexedDB", fakeIndexedDB());
});
afterEach(async () => {
  await act(async () => shop.hanging.forEach((end) => end()));
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe.each(Object.keys(ways) as (keyof typeof ways)[])("buying %s", (way) => {
  it.each(["not saved yet, answer lost", "saved, answer lost"])(
    "takes the buyer to the one order when it was %s",
    async (step) => {
      shop.steps = [step];
      const { press } = await open(way);
      await press();

      await waitFor(() => expect(notice()).toBeInTheDocument());
      expect(failure()).toBeNull();
      expect(screen.getByRole("link", { name: "My orders" })).toHaveAttribute("href", "/orders");
      for (const button of screen.getAllByRole("button", { name: ways[way].busy })) {
        expect(button).toBeDisabled();
      }

      await passes(6_000);
      await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
      // The first request finishes on the server after all of that.
      shop.unfinished.forEach((finish) => finish());
      expect(shop.orders.size).toBe(1);
      expect(new Set(shop.keys).size).toBe(1);
    }
  );

  it("goes to the order again, not to a second one, when bought once more after a reload", async () => {
    shop.steps = ["never answers"];
    const first = await open(way);
    await first.press();
    await waitFor(() => expect(shop.keys).toHaveLength(1));
    first.unmount();
    vi.resetModules();

    await open(way);
    await passes(6_000);
    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
    expect(shop.orders.size).toBe(1);
    expect(new Set(shop.keys).size).toBe(1);
  });

  it("makes a second order when the buyer comes back and buys again on purpose", async () => {
    const first = await open(way);
    await first.press();
    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
    first.unmount();
    await passes(1_000);

    const later = await open(way);
    await later.press();
    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-2"));
    expect(shop.orders.size).toBe(2);
  });
});

describe("an unanswered purchase", () => {
  const way = "general admission";

  it("keeps checking when a check is refused while the first request may still finish", async () => {
    // With one place per buyer, the unfinished first request is why the check is refused.
    shop.steps = [
      "not saved yet, answer lost",
      { refuse: "Purchase limit exceeded" },
      { refuse: "Purchase limit exceeded" },
    ];
    const { press } = await open(way);
    await press();
    await waitFor(() => expect(notice()).toBeInTheDocument());

    await passes(6_000);
    await waitFor(() => expect(shop.keys).toHaveLength(3));
    expect(notice()).toBeInTheDocument();
    expect(screen.queryByText(/limit exceeded/)).toBeNull();

    shop.unfinished.forEach((finish) => finish());
    await passes(6_000);
    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
    expect(shop.orders.size).toBe(1);
  });

  it("says why once nothing can still be running, without claiming nothing was bought", async () => {
    // The hold ran out before the first request reached the seats, so it made no order.
    shop.steps = ["not saved yet, answer lost", ...Array(40).fill({ refuse: "Seats are no longer held" })];
    const { press } = await open(way);
    await press();
    await waitFor(() => expect(notice()).toBeInTheDocument());

    await passes(75_000);
    await waitFor(() =>
      expect(screen.getByText(/couldn’t confirm an order: Seats are no longer held/)).toBeInTheDocument()
    );
    expect(screen.getByRole("link", { name: "My orders" })).toBeInTheDocument();
    expect(shop.orders.size).toBe(0);

    // The next press asks under the same key, so a saved order would be found.
    shop.steps = [{ refuse: "Sold out" }, { refuse: "Sold out" }];
    const sent = shop.keys.length;
    await press();
    await waitFor(() => expect(shop.keys).toHaveLength(sent + 2));
    expect(new Set(shop.keys).size).toBe(1);

    fireEvent.click(await screen.findByRole("button", { name: "Start a new order" }));
    expect(screen.queryByText(/couldn’t confirm an order/)).toBeNull();
    await waitFor(() => expect(button()).toBeEnabled());
    await press();
    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
    expect(shop.keys.at(-1)).not.toBe(shop.keys[0]);
  });

  it("stops checking by itself and leaves a button when no answer comes", async () => {
    shop.steps = Array(60).fill("not saved yet, answer lost");
    const { press } = await open(way);
    await press();

    await passes(90_000);
    await waitFor(() =>
      expect(screen.getByText(/couldn’t confirm your order yet/)).toBeInTheDocument()
    );
    const sent = shop.keys.length;
    await passes(60_000);
    expect(shop.keys).toHaveLength(sent);
    expect(sent).toBeLessThan(20);

    shop.steps = [];
    fireEvent.click(screen.getByRole("button", { name: "Check again" }));
    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
    expect(new Set(shop.keys).size).toBe(1);
  });

  it("never sends a key again with another selection", async () => {
    const { buy } = await import("@/lib/purchase-intent");
    const sent: string[] = [];
    const press = (quantity: string, answer: object) => {
      const form = new FormData();
      form.set("quantity", quantity);
      const place = async (_previous: unknown, data: FormData) => {
        sent.push(`${data.get("quantity")} under ${data.get("idempotencyKey")}`);
        return answer;
      };
      return buy("t", { kind: "ga", place, identify: async () => "buyer-1" }, form, Date.now());
    };

    await press("1", { error: "Ticket is sold out" });
    await press("2", { orderId: "order-1" });

    expect(sent.map((line) => line.split(" under ")[0])).toEqual(["1", "2"]);
    expect(new Set(sent.map((line) => line.split(" under ")[1])).size).toBe(2);
  });

  it("makes no second order when two replies in a row hid the saved one", async () => {
    shop.steps = ["saved, answered with an error", "saved, answered with an error"];
    const { press } = await open(way);
    await press();
    expect(await screen.findByRole("alert")).toHaveTextContent("INTERNAL_ERROR");
    await waitFor(() => expect(button()).toBeEnabled());

    await press();
    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
    expect(shop.orders.size).toBe(1);
    expect(new Set(shop.keys).size).toBe(1);
  });

  it("releases the button when the record expires, without a reload", async () => {
    shop.steps = Array(60).fill("not saved yet, answer lost");
    const { press } = await open(way);
    await press();
    await passes(90_000);
    await waitFor(() => expect(screen.getByRole("button", { name: /Processing/ })).toBeDisabled());

    await passes(20 * 60_000);
    await waitFor(() => expect(button()).toBeEnabled());
    expect(screen.queryByRole("button", { name: "Check again" })).toBeNull();
  });

  it.each([
    ["Check again is pressed", () => fireEvent.click(screen.getByText("Check again"))],
    ["the page is shown again", () => fireEvent(document, new Event("visibilitychange"))],
  ])("releases an expired record when %s, if timers stood still", async (_when, wake) => {
    shop.steps = Array(60).fill("not saved yet, answer lost");
    const { press } = await open(way);
    await press();
    await passes(90_000);
    await screen.findByRole("button", { name: "Check again" });

    // The device slept: the clock moved on, but no timer ran.
    vi.setSystemTime(Date.now() + 20 * 60_000);
    wake();
    await waitFor(() => expect(button()).toBeEnabled());
    expect(screen.queryByRole("button", { name: "Check again" })).toBeNull();
  });

  it("leaves nothing behind when the request was never passed on", async () => {
    let blocked = true;
    const press = await pressing(() =>
      blocked ? { blocked: true, error: "Too many requests" } : { orderId: "order-1" }
    );

    expect(await press()).toEqual({ error: "Too many requests" });
    expect(kept("buyer-1")).toBeNull();
    blocked = false;
    expect(await press()).toEqual({ orderId: "order-1" });
  });

  it("does not write a late answer over a later purchase", async () => {
    let answer: (value: object) => void = () => {};
    const press = await pressing(() => new Promise<object>((resolve) => (answer = resolve)));
    const first = press();
    await waitFor(() => expect(kept("buyer-1")).not.toBeNull());

    const later = { ...kept("buyer-1"), key: "a-later-purchase" };
    window.localStorage.setItem("purchase:t:buyer-1", JSON.stringify(later));
    answer({ orderId: "order-1" });

    expect(await first).toEqual({ orderId: "order-1" });
    expect(kept("buyer-1")).toEqual(later);
  });

  it("can still be bought where the browser has no IndexedDB", async () => {
    vi.stubGlobal("indexedDB", undefined);
    const { press } = await open(way);
    await press();
    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
  });

  it("finds an order whose reply was an error", async () => {
    shop.steps = ["saved, answered with an error"];
    const { press } = await open(way);
    await press();

    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
    expect(screen.queryByRole("alert")).toBeNull();
    expect(shop.orders.size).toBe(1);
    expect(shop.keys).toEqual([shop.keys[0], shop.keys[0]]);
  });

  it("is not sent again once another account is signed in", async () => {
    shop.steps = ["not saved yet, answer lost"];
    const { press } = await open(way);
    await press();
    await waitFor(() => expect(notice()).toBeInTheDocument());

    shop.account = "buyer-2";
    await passes(6_000);
    await waitFor(() => expect(notice()).toBeNull());
    expect(shop.keys).toHaveLength(1);

    await press();
    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
    expect(shop.keys[1]).not.toBe(shop.keys[0]);
  });
});

describe("two accounts in one browser", () => {
  it.each([
    ["is refused", [{ refuse: "Sold out" }, { refuse: "Sold out" }]],
    ["succeeds", []],
  ])("keep the first one's unresolved purchase when the second %s", async (_outcome, steps) => {
    shop.steps = ["not saved yet, answer lost"];
    const first = await open("general admission");
    await first.press();
    await waitFor(() => expect(notice()).toBeInTheDocument());
    const mine = kept("buyer-1");
    first.unmount();

    shop.account = "buyer-2";
    shop.steps = [...steps];
    const other = await open("general admission");
    await passes(6_000);
    // The second account sees nothing of the first one's purchase and can buy.
    expect(notice()).toBeNull();
    expect(button()).toBeEnabled();
    expect(shop.keys).toHaveLength(1);
    await other.press();
    await waitFor(() => expect(kept("buyer-2")?.status).not.toBe("checking"));
    expect(shop.keys.at(-1)).not.toBe(mine.key);
    expect(kept("buyer-1")).toEqual(mine);
    other.unmount();
    const before = shop.orders.size;

    shop.account = "buyer-1";
    shop.steps = [];
    await open("general admission");
    await passes(6_000);
    await waitFor(() => expect(kept("buyer-1").status).toBe("ordered"));
    expect(shop.keys.at(-1)).toBe(mine.key);
    expect(shop.orders.size).toBe(before + 1);
  });

  it("hides the first one's purchase once the page sees the second is signed in", async () => {
    shop.steps = Array(60).fill("not saved yet, answer lost");
    const { press } = await open("general admission");
    await press();
    await waitFor(() => expect(notice()).toBeInTheDocument());

    shop.account = "buyer-2";
    fireEvent(document, new Event("visibilitychange"));
    await waitFor(() => expect(notice()).toBeNull());
    expect(button()).toBeEnabled();
    expect(kept("buyer-1").status).toBe("checking");
  });
});

describe("two tabs pressing buy at the same instant", () => {
  it("send one request between them", async () => {
    const sent: string[] = [];
    const answer = (key: string) => {
      sent.push(key);
      return { orderId: "order-1" };
    };
    // Two copies of the page's modules over one storage, as two tabs have.
    const first = await pressing(answer);
    const second = await pressing(answer);
    // Neither tab sees the other's write in time, as between browser processes.
    vi.spyOn(Storage.prototype, "getItem").mockReturnValue(null);

    await Promise.all([first(), second()]);

    expect(sent).toHaveLength(1);
  });
});

describe("a second tab showing the same purchase", () => {
  const twoTabs = async () => {
    const PurchaseButton = await purchaseButton();
    render(
      <>
        <PurchaseButton ticketId="t" />
        <PurchaseButton ticketId="t" />
      </>
    );
    const [first, second] = screen.getAllByRole("button", { name: "Purchase Ticket" });
    return { first, second };
  };

  it("cannot buy while the first tab's request is out", async () => {
    shop.steps = ["never answers"];
    const { first, second } = await twoTabs();
    fireEvent.click(first);
    await waitFor(() => expect(second).toBeDisabled());
    fireEvent.submit(second.closest("form")!);
    await passes(1_000);
    expect(shop.keys).toHaveLength(1);
  });

  it("is taken to the order the first tab made", async () => {
    const { first, second } = await twoTabs();
    await passes(10);
    fireEvent.click(first);
    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
    push.mockClear();
    await waitFor(() => expect(second).toBeEnabled());

    fireEvent.click(second);
    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
    expect(shop.orders.size).toBe(1);
    expect(shop.keys).toHaveLength(1);
  });
});

describe("a refusal that is answered", () => {
  it.each(["Purchase limit exceeded", "Ticket is sold out"])(
    "shows '%s' as before, and the next press can buy",
    async (refusal) => {
      shop.steps = [{ refuse: refusal }, { refuse: refusal }];
      const { press } = await open("general admission");
      await press();

      expect(await screen.findByRole("alert")).toHaveTextContent(refusal);
      expect(notice()).toBeNull();
      expect(screen.queryByText(/couldn’t confirm/)).toBeNull();
      await waitFor(() => expect(button()).toBeEnabled());
      await press();
      await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
      // One key throughout: with no order behind it, order-service tries afresh.
      expect(new Set(shop.keys).size).toBe(1);
      expect(shop.keys).toHaveLength(3);
    }
  );
});
