import { cleanup, render, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import TicketDetailPage from "@/app/tickets/[ticketId]/page";
import { TicketDetailPublicDocument, TicketsBrowseDocument, ZoneBalancesDocument } from "@/lib/graphql/generated";

const gateway = vi.hoisted(() => ({ query: vi.fn(), panel: vi.fn() }));
vi.mock("next/navigation", () => ({ notFound: () => { throw new Error("NEXT_NOT_FOUND"); }, useRouter: () => ({}) }));
vi.mock("next/link", () => ({ default: (props: React.ComponentProps<"a">) => <a {...props} /> }));
vi.mock("@/lib/graphql/execute-public", () => ({ executePublicQuery: gateway.query }));
vi.mock("@/components/purchase-button", () => ({ PurchaseButton: () => <button>Buy</button> }));
vi.mock("@/app/tickets/[ticketId]/_components/save-event-button", () => ({ SaveEventButton: () => null }));
vi.mock("@/app/tickets/[ticketId]/_components/purchase-panel", async load => {
  const { PurchasePanel } = await load<typeof import("@/app/tickets/[ticketId]/_components/purchase-panel")>();
  return { PurchasePanel: (props: React.ComponentProps<typeof PurchasePanel>) => {
    gateway.panel(props);
    return <PurchasePanel {...props} />;
  } };
});

const hang = () => new Promise(() => {});
const fail = () => Promise.reject(new Error("venue-service is down"));
const zones = (availableSeats: number, status = "ACTIVE") => async () => ({ seatingPlan: {
  status, assignmentMode: "AUTO", sections: [{ id: "a", type: "GA", name: "Floor", price: "15.00", availableSeats }],
} });

type Item = { id: string; seatingPlan: { id: string } | null; available?: number };
const zoned = (id: string): Item => ({ id, seatingPlan: { id: "plan-" + id } });
const plain = (id: string, available?: number): Item => ({ id, seatingPlan: null, available });

let others: Item[];
let plans: Record<string, () => unknown>;

beforeEach(() => {
  vi.resetAllMocks();
  others = [];
  plans = {};
  const stored = { priceDecimal: "99.99", quota: 7777, reserved: 1, sold: 2, available: 7774 };
  gateway.query.mockImplementation(async (document, { id, first }) => {
    if (document === TicketDetailPublicDocument) {
      return { ticket: { ...stored, id: "self", title: "Main show", userId: "o", ticketType: "SEATED", seatingPlan: { id: "plan-self" },
        event: { title: "Main show", startsAt: "2099-01-01T00:00:00Z", venueName: "Hall" } } };
    }
    if (document === ZoneBalancesDocument) return (plans[id] ?? zones(4))();
    expect(document).toBe(TicketsBrowseDocument);
    return { ticketsConnection: { edges: others.slice(0, first).map(item => ({ node: {
      ...stored, title: "Show " + item.id, event: null, ...item,
    } })) } };
  });
});
afterEach(() => { cleanup(); vi.useRealTimers(); });

async function visit() {
  const { container } = render(await TicketDetailPage({ params: Promise.resolve({ ticketId: "self" }) }));
  const related = [...container.querySelectorAll<HTMLElement>('a[href^="/tickets/"]')]
    .filter(a => !a.getAttribute("href")!.startsWith("/tickets/self"));
  return {
    container, text: container.textContent!,
    related: related.map(a => [a.getAttribute("href")!.slice(9), a.textContent!]),
    lookups: gateway.query.mock.calls.filter(([document]) => document === ZoneBalancesDocument).length - 1,
  };
}

const UNAVAILABLE = /price unavailable right now/i;

it.each<[string, () => unknown]>([
  ["cannot be reached", fail],
  ["sends no answer to the question", async () => ({})],
  ["sends null", async () => null],
  ["sends an unreadable stock", async () => ({ seatingPlan: { status: "ACTIVE", assignmentMode: "AUTO",
    sections: [{ id: "a", type: "GA", name: "Floor", price: "15.00", availableSeats: "3" }] } })],
])("states no price and no availability when venue-service %s", async (_, answer) => {
  plans["plan-self"] = answer;
  const { container, text } = await visit();
  expect(text).toMatch(UNAVAILABLE);
  expect(text).not.toMatch(/on sale|sold out|few left|\d left|99\.99|NaN/i);
  expect(container.innerHTML).not.toMatch(/99\.99|777\d/);
  // Whatever the panel receives is sent to the browser, shown or not.
  expect(JSON.stringify(gateway.panel.mock.calls)).not.toMatch(/99\.99|777\d/);
  expect(within(container).getAllByRole("link").map(a => a.getAttribute("href"))).toContain("/tickets/self/seats");
});

it("still says that it sells when only the price is unreadable", async () => {
  plans["plan-self"] = async () => ({ seatingPlan: { status: "ACTIVE", assignmentMode: "AUTO",
    sections: [{ id: "a", type: "GA", name: "Floor", price: "x", availableSeats: 30 }] } });
  const { container, text } = await visit();
  expect(text).toMatch(UNAVAILABLE);
  expect(text).toContain("StatusOn sale");
  expect(text).toContain("Floor · GA—");
  expect(text).not.toMatch(/sold out|99\.99|NaN/i);
  expect(container.innerHTML + JSON.stringify(gateway.panel.mock.calls)).not.toMatch(/99\.99|777\d/);
});

it("does not wait for a plan that never answers", async () => {
  vi.useFakeTimers();
  plans["plan-self"] = hang;
  others = Array.from({ length: 30 }, (_, i) => zoned("r" + i));
  for (const { seatingPlan } of others) plans[seatingPlan!.id] = hang;
  const started = Date.now();
  let waited = Infinity;
  const page = visit().then(result => { waited = Date.now() - started; return result; });
  await vi.advanceTimersByTimeAsync(120_000);
  const { text, related } = await page;
  expect(waited).toBeLessThanOrEqual(5_000);
  expect(text).toMatch(UNAVAILABLE);
  expect(related).toHaveLength(3);
});

it("shows the live price again once venue-service answers", async () => {
  const { text } = await visit();
  expect(text).toContain("$15.00");
  expect(text).not.toMatch(UNAVAILABLE);
});

it("looks past sold-out and paused events for three that can be bought", async () => {
  others = [
    zoned("sold"), plain("self"), zoned("paused"), zoned("gone"), plain("empty", 0), zoned("a"),
    zoned("draft"), zoned("sold2"), zoned("sold3"), plain("b", 5), zoned("sold4"), zoned("c"), zoned("d"),
  ];
  for (const id of ["sold", "sold2", "sold3", "sold4"]) plans["plan-" + id] = zones(0);
  plans["plan-paused"] = zones(4, "ARCHIVED");
  plans["plan-draft"] = zones(4, "DRAFT");
  plans["plan-gone"] = async () => ({ seatingPlan: null });
  const { related } = await visit();
  expect(related.map(([id]) => id)).toEqual(["a", "b", "c"]);
  expect(related[0][1]).toContain("$15.00");
});

it("gives up on related events after a fixed number of lookups", async () => {
  others = Array.from({ length: 60 }, (_, i) => zoned("s" + i));
  for (const { seatingPlan } of others) plans[seatingPlan!.id] = zones(0);
  const { related, lookups } = await visit();
  expect(related).toEqual([]);
  expect(lookups).toBeLessThanOrEqual(20);
});

it.each([["fail", fail], ["hang", hang]])("finds events on sale behind ten whose lookups %s", async (_, broken) => {
  vi.useFakeTimers();
  others = Array.from({ length: 20 }, (_, i) => zoned("r" + i));
  for (const { seatingPlan } of others.slice(0, 10)) plans[seatingPlan!.id] = broken;
  for (const { seatingPlan } of others.slice(10, 17)) plans[seatingPlan!.id] = zones(0);
  plans["plan-r12"] = zones(4);
  const started = Date.now();
  let waited = Infinity;
  const page = visit().then(result => { waited = Date.now() - started; return result; });
  await vi.advanceTimersByTimeAsync(120_000);
  const { related } = await page;
  expect(related.map(([id]) => id)).toEqual(["r12", "r17", "r18"]);
  for (const [, text] of related) expect(text).toContain("$15.00");
  expect(waited).toBeLessThanOrEqual(5_000);
});

it("checks all candidates in time also when the list itself was slow and nearly nothing answers", async () => {
  vi.useFakeTimers();
  others = Array.from({ length: 20 }, (_, i) => zoned("r" + i));
  for (const { seatingPlan } of others) plans[seatingPlan!.id] = hang;
  plans["plan-r19"] = zones(4);
  const answer = gateway.query.getMockImplementation()!;
  gateway.query.mockImplementation(async (document, variables) => {
    if (document === TicketsBrowseDocument) await new Promise(resolve => setTimeout(resolve, 3_000));
    return answer(document, variables);
  });
  const started = Date.now();
  let waited = Infinity;
  const page = visit().then(result => { waited = Date.now() - started; return result; });
  await vi.advanceTimersByTimeAsync(120_000);
  const { related } = await page;
  expect(related.map(([id]) => id)).toEqual(["r19", "r0", "r1"]);
  expect(waited).toBeLessThanOrEqual(5_000);
});

it("fills places left over with events that could not be read, in their usual order", async () => {
  others = [zoned("down"), zoned("sold"), zoned("a"), zoned("b")];
  plans["plan-down"] = fail;
  plans["plan-sold"] = zones(0);
  const { related, container } = await visit();
  expect(related.map(([id]) => id)).toEqual(["a", "b", "down"]);
  expect(related[2][1]).toMatch(UNAVAILABLE);
  expect(related[2][1]).not.toContain("$");
  expect(container.innerHTML).not.toContain("99.99");
});
