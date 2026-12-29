import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { print } from "graphql";
import OrdersPage from "@/app/orders/page";
import { OrdersPageDocument, SavedEventsDocument, ZoneBalancesDocument } from "@/lib/graphql/generated";

const query = vi.hoisted(() => vi.fn());
vi.mock("next/headers", () => ({ cookies: async () => ({ get: () => ({ value: "t" }), toString: () => "token=t" }) }));
vi.mock("next/navigation", () => ({ redirect: vi.fn() }));
vi.mock("next/link", () => ({ default: (props: React.ComponentProps<"a">) => <a {...props} /> }));
vi.mock("@/lib/graphql/execute", () => ({ executeQuery: query }));

const plan = (...sections: [string | null, number][]) => async () => ({ seatingPlan: {
  status: "ACTIVE", assignmentMode: "MANUAL", sections: sections.map(([price, availableSeats]) => ({ price, availableSeats })),
} });

let orders: unknown[];
let saved: { id: string; priceDecimal: string; seatingPlan: { id: string } | null }[];
let plans: Record<string, () => unknown>;

beforeEach(() => {
  vi.resetAllMocks();
  orders = [];
  saved = [];
  plans = {};
  query.mockImplementation(async (document, { id }) => {
    if (document === OrdersPageDocument) return { orders };
    if (document === ZoneBalancesDocument) return plans[id]();
    if (document === SavedEventsDocument) {
      return { savedEvents: { edges: saved.map(node => ({ node: { title: "Show " + node.id, event: null, ...node } })) } };
    }
    return { ticket: null };
  });
});
afterEach(() => { cleanup(); vi.useRealTimers(); });

async function savedRows() {
  const { container } = render(await OrdersPage());
  fireEvent.click(screen.getByRole("tab", { name: /saved/i }));
  return Object.fromEntries(saved.map(({ id }) =>
    [id, container.querySelector(`a[href="/tickets/${id}"]`)!.parentElement!.textContent!]));
}

const seated = (id: string, priceDecimal = "0.00") => ({ id, priceDecimal, seatingPlan: { id } });

it("prices a saved event with a seating plan from the plan", async () => {
  saved = [seated("sections"), seated("single", "48.00"), seated("soldout"), { id: "plain", priceDecimal: "20.00", seatingPlan: null }];
  plans = { sections: plan(["15.00", 0], ["45.00", 2], ["25.00", 3]), single: plan([null, 3]), soldout: plan(["30.00", 0]) };
  const rows = await savedRows();
  expect(rows.sections).toContain("From $25.00");
  expect(rows.single).toMatch(/^\$48\.00/);
  expect(rows.soldout).toMatch(/^\$30\.00/);
  expect(rows.plain).toMatch(/^\$20\.00/);
});

it("keeps a saved event without a price when its plan cannot be read", async () => {
  vi.useFakeTimers();
  saved = [seated("down", "99.99"), seated("gone", "99.99"), seated("hangs", "99.99")];
  plans = {
    down: () => Promise.reject(new Error("venue-service is down")),
    gone: async () => ({ seatingPlan: null }),
    hangs: () => new Promise(() => {}),
  };
  const rows = savedRows();
  await vi.advanceTimersByTimeAsync(3_000);
  for (const row of Object.values(await rows)) {
    expect(row).toContain("Price unavailable right now");
    expect(row).not.toContain("$");
  }
});

it("adds up what the seats of an order cost, not the price stored on the event", async () => {
  const order = { userId: "b", status: "COMPLETE", quantity: 2, expiresAt: null, createdAt: "2026-12-01T19:00:00Z" };
  orders = [
    { ...order, id: "seated-order", ticket: { id: "a", title: "Seated show", price: "0" },
      seats: [{ seatId: "1", sectionId: "s", seatLabel: "A1", price: "25.00" }, { seatId: "2", sectionId: "s", seatLabel: "A2", price: "45.00" }] },
    { ...order, id: "plain-order", ticket: { id: "b", title: "Plain show", price: "20.00" }, seats: [] },
  ];
  const { container } = render(await OrdersPage());
  fireEvent.click(screen.getByRole("tab", { name: /upcoming/i }));
  expect(container).toHaveTextContent("$70.00");
  expect(container).toHaveTextContent("$40.00");
  expect(container).toHaveTextContent("$110.00");
  expect(container).not.toHaveTextContent("$0.00");
});

it("shows the total an order is charged with, fees included", async () => {
  const order = { userId: "b", quantity: 2, expiresAt: "2099-01-01T00:00:00Z", createdAt: "2026-12-01T19:00:00Z", seats: [] };
  orders = [
    { ...order, id: "open", status: "CREATED", total: "28.73", ticket: { id: "a", title: "Open show", price: "10.075" } },
    { ...order, id: "older", status: "CREATED", total: null, ticket: { id: "b", title: "Older show", price: "10.075" } },
    { ...order, id: "bad", status: "CREATED", total: null, ticket: { id: "c", title: "Bad show", price: "-5.00" } },
  ];
  const { container } = render(await OrdersPage());
  expect(container).toHaveTextContent("Pay $28.73");
  expect(container).toHaveTextContent("Pay $20.16");
  expect(container).toHaveTextContent("Pay —");
  expect(container).not.toHaveTextContent(/-5|NaN|\$20\.15/);
});

it("asks for the plan and the seat prices it needs", () => {
  expect(print(SavedEventsDocument)).toMatch(/seatingPlan\s*\{\s*id/);
  expect(print(SavedEventsDocument)).toContain("available");
  expect(print(OrdersPageDocument)).toContain("total");
  expect(print(OrdersPageDocument)).toMatch(/seats\s*\{[^}]*price/);
});

it("counts a refunded order only in Refunded and excludes its charge from spending", async () => {
  orders = [{
    id: "returned", userId: "buyer", status: "REFUNDED", quantity: 1, seats: [],
    total: "23.45", ticket: { id: "show", title: "Returned show", price: "89.00" },
  }];
  const { container } = render(await OrdersPage());
  expect(screen.getByRole("tab", { name: /upcoming/i })).toHaveTextContent("Upcoming0");
  expect(container).not.toHaveTextContent(/Returned show|23.45/);
  expect(container).toHaveTextContent("$0.00");
  const tab = screen.getByRole("tab", { name: /refunded/i });
  expect(tab).toHaveTextContent("Refunded1");
  fireEvent.click(tab);
  expect(container).toHaveTextContent("Returned show");
  expect(container).toHaveTextContent("$23.45");
  expect(container).not.toHaveTextContent(/Pay now|Pay \$|Open pass|No refunded orders/);
  expect(screen.getByRole("link", { name: /view order/i })).toHaveAttribute("href", "/orders/returned");
});
