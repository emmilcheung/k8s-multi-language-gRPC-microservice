import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import HomePage from "@/app/page";
import OrdersPage from "@/app/orders/page";
import TicketDetailPage from "@/app/tickets/[ticketId]/page";
import { ZonePicker } from "@/components/zone-picker";
import {
  SavedEventsDocument, TicketDetailPublicDocument, TicketsBrowseDocument, ZoneBalancesDocument,
} from "@/lib/graphql/generated";
import type { SeatingPlan } from "@/lib/types";

const gateway = vi.hoisted(() => ({ query: vi.fn(), balances: vi.fn() }));
vi.mock("next/cache", () => ({ revalidatePath: vi.fn() }));
vi.mock("next/headers", () => ({ cookies: async () => ({ get: () => ({ value: "t" }), toString: () => "token=t" }) }));
vi.mock("next/navigation", () => ({
  useRouter: () => ({ push: vi.fn() }), useSearchParams: () => new URLSearchParams(),
  redirect: vi.fn(), notFound: () => { throw new Error("NEXT_NOT_FOUND"); },
}));
vi.mock("next/link", () => ({ default: (props: React.ComponentProps<"a">) => <a {...props} /> }));
vi.mock("urql", () => ({ useQuery: () => [{ data: gateway.balances() }, vi.fn()] }));
vi.mock("@/lib/server-utils", () => ({ base: () => "http://qa.invalid", authHeaders: async () => ({}) }));
vi.mock("@/lib/graphql/execute", () => ({ executeQuery: gateway.query, executeMutation: vi.fn() }));
vi.mock("@/lib/graphql/execute-public", () => ({ executePublicQuery: gateway.query }));
vi.mock("@/app/actions/venues", () => ({ createSeatingPlanForTicket: vi.fn() }));
vi.mock("@/app/actions/orders", () => ({ createAutoAssignSeatedOrder: vi.fn() }));
vi.mock("@/components/purchase-button", () => ({ PurchaseButton: () => <button>Buy</button> }));
vi.mock("@/app/tickets/[ticketId]/_components/save-event-button", () => ({ SaveEventButton: () => null }));

type Section = [price: string | null, availableSeats: number, type?: "GA" | "SEATED"];
type Plan = { status: string; mode: "AUTO" | "MANUAL"; pricing: "single" | "section" | "seat"; sections: Section[] };
type Offer = { plan: Plan | "missing" | "unreadable" | null; price: string; stock?: number };

const plan = (pricing: Plan["pricing"], sections: Section[], status = "ACTIVE"): Plan => ({ status, mode: "MANUAL", pricing, sections });
const zones = (sections: Section[], status = "ACTIVE"): Plan => ({
  status, mode: "AUTO", pricing: "section", sections: sections.map(([price, left, type = "GA"]) => [price, left, type]),
});

let event: Offer;

const balancesOf = ({ status, mode, sections }: Plan) => ({ seatingPlan: {
  status, assignmentMode: mode,
  sections: sections.map(([price, availableSeats, type = "SEATED"], i) => ({ id: "z" + i, name: "Zone " + i, type, price, availableSeats })),
} });

/** venue-service's REST answers for the same plan. */
function venueRest(url: string) {
  if (event.plan === "missing") return Response.json({ error: "seating plan not found" }, { status: 404 });
  if (event.plan === "unreadable" || !event.plan) return Response.json(null);
  const { status, mode, pricing, sections } = event.plan;
  if (url.endsWith("/availability")) {
    return Response.json({ counts: { available: sections.reduce((sum, [, left]) => sum + left, 0) } });
  }
  return Response.json({
    status: status === "ARCHIVED" ? "inactive" : status.toLowerCase(), assignmentMode: mode.toLowerCase(), pricingMode: pricing,
    sections: sections.map(([price, , type = "SEATED"]) => ({ type: type.toLowerCase(), price })),
  });
}

beforeEach(() => {
  vi.resetAllMocks();
  vi.stubGlobal("fetch", vi.fn(async (url: string) => venueRest(url)));
  gateway.query.mockImplementation(async (document, { id, filter }) => {
    const stock = event.stock ?? 0;
    const node = {
      id: "show", title: "The show", priceDecimal: event.price, userId: "o", ticketType: "GA",
      quota: 100, reserved: 0, sold: 100 - stock, available: stock, seatingPlan: event.plan && { id: "plan" },
      event: { title: "The show", startsAt: "2099-01-01T00:00:00Z", venueName: "Hall" },
    };
    const cursor = filter?.sort === "DATE" ? "d1:m:1:show" : filter?.sort === "PRICE" ? "p1:m:1:show" : "1700000000000:show";
    const page = (nodes: unknown[]) => ({ edges: nodes.map(node => ({ node, cursor })), pageInfo: { endCursor: cursor, hasNextPage: false } });
    if (document === ZoneBalancesDocument) {
      if (event.plan === "missing") return { seatingPlan: null };
      if (event.plan === "unreadable") return { seatingPlan: {} };
      return balancesOf(event.plan!);
    }
    if (document === TicketDetailPublicDocument) return { ticket: id === "show" ? node : { ...node, id, seatingPlan: null } };
    if (document === SavedEventsDocument) return { savedEvents: page([node]) };
    // ticket-service leaves out plain events without stock itself.
    if (document === TicketsBrowseDocument) return { ticketsConnection: page(filter?.availableOnly && !event.plan && !stock ? [] : [node]) };
    return { orders: [] };
  });
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

const HIDDEN = "not listed";
const UNKNOWN = "price unavailable";

/** The one price in a text, or what stands in its place. */
function priceIn(text: string | null | undefined) {
  if (text == null) return HIDDEN;
  const prices = [...new Set(text.match(/\$(?:NaN|-?[\d,]+(?:\.\d{2})?)/g))];
  expect(prices.length).toBeLessThanOrEqual(1);
  return prices[0] ?? (/price unavailable right now/i.test(text) ? UNKNOWN : "none");
}
const stateIn = (text?: string | null) => /on sale|sold out|sales paused/i.exec(text ?? "")?.[0].toLowerCase() ?? "unknown";

async function card(page: Promise<React.ReactElement>) {
  const { container, unmount } = render(await page);
  const text = container.querySelector('a[href="/tickets/show"]')?.textContent;
  unmount();
  return priceIn(text);
}
/** The card in a search with a highest price, as the price chip sends it. */
const searchUpTo = (maxPrice: number) =>
  card(HomePage({ searchParams: Promise.resolve({ q: "show", maxPrice: String(maxPrice) }) }));

async function visitAll() {
  const home = await card(HomePage({ searchParams: Promise.resolve({}) }));
  const search = await card(HomePage({ searchParams: Promise.resolve({ q: "show" }) }));
  const byPrice = await card(HomePage({ searchParams: Promise.resolve({ sort: "price" }) }));
  const related = await card(TicketDetailPage({ params: Promise.resolve({ ticketId: "other" }) }));

  const page = render(await TicketDetailPage({ params: Promise.resolve({ ticketId: "show" }) }));
  const fact = (label: RegExp) => [...page.container.querySelectorAll(".grid-cols-2 .uppercase")]
    .find(node => label.test(node.textContent!))!.parentElement!.textContent;
  const panel = page.container.querySelector("aside")!;
  const eventPage = { price: priceIn(fact(/^(from|price)$/i)), state: stateIn(fact(/^status$/i)) };
  const panels = [panel, panel.nextElementSibling!].map(node => priceIn(node.textContent));
  const panelState = stateIn(panel.textContent);
  const zoneList = [...page.container.querySelectorAll(".break-words + .font-mono")].map(node => node.textContent!);
  page.unmount();

  const orders = render(await OrdersPage());
  fireEvent.click(screen.getByRole("tab", { name: /saved/i }));
  const row = orders.container.querySelector('a[href="/tickets/show"]')!.parentElement!.textContent;
  orders.unmount();

  return { home, search, byPrice, related, eventPage, panels, panelState, zoneList, saved: { price: priceIn(row), state: stateIn(row) } };
}

/** What the zone picker says about the same zones; it only opens while the event sells. */
function pickerPrices(sections: Plan) {
  gateway.balances.mockReturnValue(balancesOf(sections));
  const { container, unmount } = render(
    <ZonePicker ticketId="show" plan={{ id: "plan", maxSeatsPerOrder: 5 } as SeatingPlan} basePrice={event.price} />);
  const prices = [...container.querySelectorAll("section button .font-mono")].map(node => node.textContent!);
  unmount();
  return prices;
}

type Row = [
  name: string, event: Offer,
  /** The price on every page; null when it cannot be told. */
  price: string | null,
  state: "on sale" | "sold out" | "sales paused" | "unknown",
  zones?: string[],
];

const rows: Row[] = [
  ["plain", { plan: null, price: "20.00", stock: 80 }, "$20.00", "on sale"],
  ["plain, half a cent", { plan: null, price: "24.755", stock: 80 }, "$24.76", "on sale"],
  ["plain, 50.004", { plan: null, price: "50.004", stock: 80 }, "$50.00", "on sale"],
  ["plain, 24.995", { plan: null, price: "24.995", stock: 80 }, "$25.00", "on sale"],
  ["plain, free", { plan: null, price: "0", stock: 80 }, "$0.00", "on sale"],
  ["plain, below zero", { plan: null, price: "-5.00", stock: 80 }, null, "on sale"],
  ["plain, no number", { plan: null, price: "abc", stock: 80 }, null, "on sale"],
  ["plain, below zero and sold out", { plan: null, price: "-5.00", stock: 0 }, null, "sold out"],
  ["plain, sold out", { plan: null, price: "20.00", stock: 0 }, "$20.00", "sold out"],

  ["single price", { plan: plan("single", [[null, 30], [null, 0]]), price: "48.00" }, "$48.00", "on sale"],
  ["single price of 24.755", { plan: plan("single", [[null, 30]]), price: "24.755" }, "$24.76", "on sale"],
  ["single price of 1.005", { plan: plan("single", [[null, 30]]), price: "1.005" }, "$1.01", "on sale"],
  ["single price of 10.075", { plan: plan("single", [[null, 30]]), price: "10.075" }, "$10.08", "on sale"],
  ["single price below zero", { plan: plan("single", [[null, 30]]), price: "-5.00" }, null, "on sale"],
  ["single price that is empty", { plan: plan("single", [[null, 30]]), price: "" }, null, "on sale"],
  ["single price that is no number", { plan: plan("single", [[null, 30]]), price: "free" }, null, "on sale"],
  ["single price, sold out", { plan: plan("single", [[null, 0]]), price: "48.00" }, "$48.00", "sold out"],
  ["single price below zero, sold out", { plan: plan("single", [[null, 0]]), price: "-5.00" }, null, "sold out"],
  ["single price below zero, paused", { plan: plan("single", [[null, 30]], "ARCHIVED"), price: "-5.00" }, null, "sales paused"],

  ["price per seat, stored as 0", { plan: plan("seat", [[null, 30]]), price: "0" }, "$0.00", "on sale"],
  ["price per seat, sold out", { plan: plan("seat", [[null, 0]]), price: "0" }, null, "sold out"],

  ["section prices", { plan: plan("section", [["45.00", 30], ["25.00", 40]]), price: "0" }, "$25.00", "on sale"],
  ["section prices, stored price below zero", { plan: plan("section", [["45.00", 30], ["25.00", 40]]), price: "-5.00" }, "$25.00", "on sale"],
  ["cheapest section sold out", { plan: plan("section", [["45.00", 30], ["25.00", 0]]), price: "0" }, "$45.00", "on sale"],
  ["all sections sold out", { plan: plan("section", [["45.00", 0], ["25.00", 0]]), price: "0" }, "$25.00", "sold out"],
  ["paused", { plan: plan("section", [["45.00", 30], ["25.00", 40]], "ARCHIVED"), price: "0" }, "$25.00", "sales paused"],
  ["draft", { plan: plan("section", [["45.00", 30], ["25.00", 40]], "DRAFT"), price: "0" }, "$25.00", "sales paused"],
  ["missing plan", { plan: "missing", price: "99.99" }, null, "unknown"],
  ["unreadable plan", { plan: "unreadable", price: "99.99" }, null, "unknown"],

  ["priced and unpriced sections", { plan: plan("section", [["45.00", 30], [null, 40]]), price: "30.00" }, "$30.00", "on sale"],
  ["sold-out unpriced section, stored price below zero",
    { plan: plan("section", [["45.00", 30], [null, 0]]), price: "-5.00" }, "$45.00", "on sale"],
  ["selling unpriced section, stored price below zero",
    { plan: plan("section", [["45.00", 30], [null, 40]]), price: "-5.00" }, null, "on sale"],

  ["GA zones", { plan: zones([["15.00", 30], ["35.00", 30], ["60.00", 30, "SEATED"]]), price: "0" }, "$15.00", "on sale", ["$15.00", "$35.00", "$60.00"]],
  ["GA zones, half a cent", { plan: zones([["35.00", 30], [null, 30]]), price: "1.005" }, "$1.01", "on sale", ["$35.00", "$1.01"]],
  ["GA zones, cheapest sold out", { plan: zones([["15.00", 0], ["35.00", 30]]), price: "0" }, "$35.00", "on sale", ["$15.00", "$35.00"]],
  ["GA zones, all sold out", { plan: zones([["15.00", 0], ["35.00", 0]]), price: "0" }, "$15.00", "sold out", ["$15.00", "$35.00"]],
  ["GA zones, paused", { plan: zones([["15.00", 30], ["35.00", 30]], "ARCHIVED"), price: "0" }, "$15.00", "sales paused", ["$15.00", "$35.00"]],
  ["GA zones, sold-out unpriced zone, stored price below zero",
    { plan: zones([["45.00", 30], [null, 0]]), price: "-5.00" }, "$45.00", "on sale", ["$45.00", "—"]],
  ["GA zones, sold-out unpriced zone, stored as 0",
    { plan: zones([["45.00", 30], [null, 0]]), price: "0" }, "$45.00", "on sale", ["$45.00", "—"]],
  ["GA zones, selling unpriced zone, stored price below zero",
    { plan: zones([["45.00", 30], [null, 30]]), price: "-5.00" }, null, "on sale", ["$45.00", "—"]],
];

it.each(rows)("says the same on every page: %s", async (_, offer, price, state, zonePrices = []) => {
  event = offer;
  const seen = await visitAll();
  // An answer that is not clear keeps the event in the lists; a missing plan is clear.
  const listed = state === "on sale" || offer.plan === "unreadable";
  const card = listed ? price ?? UNKNOWN : HIDDEN;
  const own = price ?? (state === "on sale" || state === "unknown" ? UNKNOWN : "none");
  expect(seen).toEqual({
    home: card, search: card, byPrice: card, related: card,
    eventPage: { price: own, state }, panels: [own, own], panelState: state,
    zoneList: zonePrices, saved: { price: own, state },
  });
  if (listed && price) {
    // A limit at the printed amount keeps the event, and one cent less leaves it out.
    const limit = Number(price.slice(1));
    expect(await searchUpTo(limit)).toBe(price);
    if (limit > 0) expect(await searchUpTo((Math.round(limit * 100) - 1) / 100)).toBe(HIDDEN);
  }
  if (zonePrices.length && state !== "sales paused") expect(pickerPrices(offer.plan as Plan)).toEqual(zonePrices);
});

it.each([["24.995", "$25.00"], ["24.994", HIDDEN], ["50.004", "$50.00"], ["50.005", HIDDEN]])(
  "finds %s between 25 and 50 dollars by the price it shows", async (price, expected) => {
    event = { plan: plan("section", [[price, 5]]), price: "0" };
    expect(await card(HomePage({ searchParams: Promise.resolve({ q: "show", price: "25-50" }) }))).toBe(expected);
  });
