/**
 * An order that takes longer than the page waits, for each way of buying. The
 * real buy components and server actions run against a stand-in for
 * order-service that keeps one order per idempotency key, as the real one does.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { HoldSeatsDocument } from "@/lib/graphql/generated";
import type { SeatingPlan } from "@/lib/types";
import { fakeIndexedDB } from "./fake-indexeddb";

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
  /** Keys no order will ever be made under. */
  abandoned: new Set<string>(),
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
  executeMutation: async (
    _document: unknown,
    variables: { input?: { idempotencyKey?: string }; idempotencyKey?: string }
  ) => {
    const { input } = variables;
    if (!input) {
      const orderId = shop.orders.get(variables.idempotencyKey!) ?? null;
      if (!orderId) shop.abandoned.add(variables.idempotencyKey!);
      return { abandonPurchase: { orderId } };
    }
    const key = input.idempotencyKey ?? `unkeyed-${shop.keys.length}`;
    shop.keys.push(key);
    const save = () => {
      if (shop.abandoned.has(key)) throw new Error("given up");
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
      return <PurchaseButton ticketId="t" maxQuantity={4} />;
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

/** A press of the general admission button, without the view. */
async function pressing(answer: (key: string) => Promise<object> | object) {
  vi.resetModules();
  const { buy } = await import("@/lib/purchase-intent");
  return (quantity = "1") => {
    const form = new FormData();
    form.set("quantity", quantity);
    const place = async (_previous: unknown, data: FormData) =>
      answer(String(data.get("idempotencyKey")));
    const abandon = async () => ({ abandoned: true });
    return buy(
      "t",
      { kind: "ga", place, abandon, identify: async () => shop.account },
      form,
      Date.now()
    );
  };
}

const button = () => screen.getByRole("button", { name: "Purchase Ticket" });
/** What is stored for each request one account has sent for the ticket. */
const records = (buyer: string): Record<string, string | number>[] =>
  Object.keys(window.localStorage)
    .filter((name) => name.startsWith(`purchase:t:${buyer}:`))
    .sort()
    .map((name) => JSON.parse(window.localStorage.getItem(name)!));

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
  shop.abandoned.clear();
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

/** The quantity field of each way that has one. */
const quantities = {
  "general admission": "Quantity",
  "chosen seats": undefined,
  "priced zones": "Quantity",
  "automatically assigned seats": "Number of seats",
} as const;

describe.each(Object.keys(ways) as (keyof typeof ways)[])(
  "an order that was not simply confirmed, buying %s",
  (way) => {
    const field = () =>
      quantities[way] ? screen.getByLabelText<HTMLInputElement>(quantities[way]) : undefined;
    const dialog = () => screen.queryByRole("alertdialog");
    const choose = (name: string) => fireEvent.click(screen.getByRole("button", { name }));

    /**
     * A saved order hidden by an error; then the buyer is back on the buy view
     * and has pressed for three places.
     */
    async function asked() {
      // Twice, as the action itself asks once more after an error.
      shop.steps = Array(2).fill("saved, answered with an error");
      const first = await open(way);
      await first.press();
      await waitFor(() => expect(shop.keys).toHaveLength(2));
      first.unmount();
      await passes(6_000);

      const view = await open(way);
      if (field()) fireEvent.change(field()!, { target: { value: "3" } });
      await view.press();
      await screen.findByRole("alertdialog");
      return view;
    }

    it("asks instead of ordering", async () => {
      await asked();

      expect(dialog()).toHaveTextContent(
        "An earlier purchase did become an order (ORDER-1). Nothing has been ordered now."
      );
      await waitFor(() =>
        expect(screen.getByRole("alertdialog")).toHaveFocus()
      );
      expect(push).not.toHaveBeenCalled();
      expect(shop.orders.size).toBe(1);
      expect(shop.keys).toHaveLength(2);
    });

    it.each(["the close button", "the Escape key"])(
      "orders nothing and keeps the selection when closed with %s, and asks again",
      async (how) => {
        const view = await asked();

        if (how === "the close button") choose("Close");
        else fireEvent.keyDown(document.activeElement!, { key: "Escape" });

        await waitFor(() => expect(dialog()).toBeNull());
        expect(shop.keys).toHaveLength(2);
        expect(push).not.toHaveBeenCalled();
        if (field()) expect(field()).toHaveValue(3);

        await view.press();
        await screen.findByRole("alertdialog");
        expect(shop.keys).toHaveLength(2);
      }
    );

    it("makes one new order of the selection for Buy another, also pressed twice", async () => {
      await asked();

      const another = screen.getByRole("button", { name: "Buy another" });
      fireEvent.click(another);
      fireEvent.click(another);

      await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-2"));
      expect(shop.orders.size).toBe(2);
      expect(new Set(shop.keys).size).toBe(2);
      if (field()) {
        const made = records("buyer-1").find((record) => record.orderId === "order-2")!;
        const sent = made.fields as unknown as [string, string][];
        expect(Object.fromEntries(sent).quantity).toBe("3");
      }
    });

    it("goes to the earlier order when that is chosen", async () => {
      await asked();

      choose("View that order");

      expect(push).toHaveBeenCalledWith("/orders/order-1");
      await waitFor(() => expect(dialog()).toBeNull());
      expect(shop.keys).toHaveLength(2);
    });

    it("asks when the same selection is pressed again after nothing but errors", async () => {
      shop.steps = Array(2).fill("saved, answered with an error");
      const { press } = await open(way);
      await press();
      await waitFor(() => expect(shop.keys).toHaveLength(2));
      await passes(6_000);

      await press();

      await screen.findByRole("alertdialog");
      expect(push).not.toHaveBeenCalled();
      expect(shop.keys).toHaveLength(2);
      expect(shop.orders.size).toBe(1);
    });
  }
);

describe("a buyer whose order was found after a lost reply", () => {
  const way = "general admission";
  const question = () => screen.findByRole("alertdialog");

  /** The page checks, finds the order, says so and goes to it. */
  async function found() {
    shop.steps = ["saved, answer lost"];
    const view = await open(way);
    await view.press();
    await waitFor(() => expect(notice()).toBeInTheDocument());
    await passes(6_000);
    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
    await screen.findByText(/Your order was placed/);
    await waitFor(() => expect(button()).toBeEnabled());
    push.mockClear();
    await passes(6_000);
    return view;
  }

  /** The same storage, and the page's modules loaded afresh. */
  async function loadedAgain(view: Awaited<ReturnType<typeof found>>) {
    window.dispatchEvent(new Event("pagehide"));
    view.unmount();
    vi.resetModules();
    return open(way);
  }

  it("is asked by the buy button under the notice of that order", async () => {
    const view = await found();

    await view.press();

    await question();
    expect(shop.orders.size).toBe(1);
  });

  /** A tab that has never had the order on screen. */
  async function newTab(first: Awaited<ReturnType<typeof found>>) {
    window.sessionStorage.clear();
    first.unmount();
    vi.resetModules();
    return open(way);
  }

  it("is asked in a duplicate of a tab that has been to the order", async () => {
    const view = await loadedAgain(await found());

    await view.press();

    await question();
    expect(shop.orders.size).toBe(1);
  });

  it("is told that nothing was ordered, in a new tab buying the same again", async () => {
    const view = await newTab(await found());

    await view.press();

    expect(await question()).toHaveTextContent("Nothing has been ordered now.");
    expect(push).not.toHaveBeenCalled();
  });

  it("can buy another once the hold of that order has run out", async () => {
    const first = await found();
    await passes(16 * 60_000);
    const view = await newTab(first);

    await view.press();
    await question();
    fireEvent.click(screen.getByRole("button", { name: "Buy another" }));

    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-2"));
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

    // The next press gives that key up first, so a saved order would be found.
    shop.steps = [{ refuse: "Sold out" }, { refuse: "Sold out" }];
    const sent = shop.keys.length;
    await press();
    await waitFor(() => expect(shop.keys).toHaveLength(sent + 2));
    expect(shop.abandoned).toContain(shop.keys[0]);
    expect(shop.keys.at(-1)).not.toBe(shop.keys[0]);

    await waitFor(() => expect(button()).toBeEnabled());
    expect(screen.queryByText(/couldn’t confirm an order/)).toBeNull();
    await press();
    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
  });

  it("asks about the saved order that Start a new order turns up, and makes no second", async () => {
    shop.steps = ["saved, answer lost", ...Array(40).fill("saved, answered with an error")];
    const { press } = await open(way);
    await press();
    await passes(75_000);

    fireEvent.click(await screen.findByRole("button", { name: "Start a new order" }));
    await waitFor(() => expect(button()).toBeEnabled());
    await press();

    await screen.findByRole("alertdialog");
    expect(push).not.toHaveBeenCalled();
    expect(shop.orders.size).toBe(1);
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
      const abandon = async () => ({ abandoned: true });
      const identify = async () => "buyer-1";
      return buy("t", { kind: "ga", place, abandon, identify }, form, Date.now());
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
    await screen.findByRole("alertdialog");
    expect(push).not.toHaveBeenCalled();
    expect(shop.orders.size).toBe(1);
    expect(shop.keys).toHaveLength(2);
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
    expect(records("buyer-1")).toEqual([]);
    blocked = false;
    expect(await press()).toEqual({ orderId: "order-1" });
  });

  it("does not write a late answer over a later purchase", async () => {
    let answer: (value: object) => void = () => {};
    const press = await pressing(() => new Promise<object>((resolve) => (answer = resolve)));
    const first = press();
    await waitFor(() => expect(records("buyer-1")).toHaveLength(1));

    const name = "purchase:t:buyer-1:a-later-purchase:its-request";
    const later = JSON.stringify({ ...records("buyer-1")[0], key: "a-later-purchase" });
    window.localStorage.setItem(name, later);
    answer({ orderId: "order-1" });

    expect(await first).toEqual({ orderId: "order-1" });
    expect(window.localStorage.getItem(name)).toBe(later);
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
    const mine = records("buyer-1");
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
    await waitFor(() => expect(records("buyer-2")[0]?.answeredAt).toBeDefined());
    expect(shop.keys.at(-1)).not.toBe(mine[0].key);
    expect(records("buyer-1")).toEqual(mine);
    other.unmount();
    const before = shop.orders.size;

    shop.account = "buyer-1";
    shop.steps = [];
    await open("general admission");
    await passes(6_000);
    await waitFor(() => expect(records("buyer-1").some((r) => r.orderId)).toBe(true));
    expect(shop.keys.at(-1)).toBe(mine[0].key);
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
    expect(records("buyer-1")).toHaveLength(1);
    expect(records("buyer-1")[0].answeredAt).toBeUndefined();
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

describe("a press that orders nothing", () => {
  const press = async (abandoned: object) => {
    vi.resetModules();
    const { buy } = await import("@/lib/purchase-intent");
    return (answer: object) =>
      buy(
        "t",
        {
          kind: "ga",
          place: async () => answer,
          abandon: async () => abandoned,
          identify: async () => "buyer-1",
        },
        new FormData(),
        Date.now()
      );
  };

  it.each([
    ["the request turns out to be another account's", { otherBuyer: true }, {}],
    ["the key to give up turns out to be another account's", { error: "Failed" }, { otherBuyer: true }],
  ])("says why when %s", async (_when, first, abandoned) => {
    const send = await press(abandoned);
    const outcomes = [await send(first), await send({ orderId: "order-1" })];

    expect(outcomes).toContainEqual({ error: expect.stringMatching(/another account/) });
  });

  it("says why when another purchase has just claimed the ticket", async () => {
    const send = await press({ abandoned: true });
    await send({ orderId: "order-1" });
    // That purchase's records have not reached this tab yet.
    window.localStorage.clear();

    expect(await send({ orderId: "order-2" })).toEqual({
      error: expect.stringMatching(/just started, so nothing new was ordered/),
    });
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

  it("asks before it buys what the first tab has just bought", async () => {
    const { first, second } = await twoTabs();
    await passes(10);
    fireEvent.click(first);
    await waitFor(() => expect(push).toHaveBeenCalledWith("/orders/order-1"));
    push.mockClear();
    await waitFor(() => expect(second).toBeEnabled());

    fireEvent.click(second);
    expect(await screen.findByRole("alertdialog")).toHaveTextContent("Nothing has been ordered now.");
    expect(push).not.toHaveBeenCalled();
    expect(shop.keys).toHaveLength(1);
  });

  it("does not ask about the order of a press made while that one was still out", async () => {
    const { first } = await twoTabs();
    await passes(10);
    // Twice before the page has drawn the button as busy.
    await act(async () => {
      fireEvent.submit(first.closest("form")!);
      fireEvent.submit(first.closest("form")!);
    });
    await passes(1_000);

    await waitFor(() => expect(push).toHaveBeenCalledTimes(2));
    expect(push.mock.calls).toEqual([["/orders/order-1"], ["/orders/order-1"]]);
    expect(screen.queryByRole("alertdialog")).toBeNull();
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
      // The refused key is given up, and the next press has its own.
      expect(new Set(shop.keys).size).toBe(2);
      expect(shop.keys).toHaveLength(3);
    }
  );
});
