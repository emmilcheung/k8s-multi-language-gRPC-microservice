import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import TicketDetailPage from "@/app/tickets/[ticketId]/page";
import { TicketDetailPublicDocument, ZoneBalancesDocument } from "@/lib/graphql/generated";
import { ApiError } from "@/lib/api-error";
import { listingOffer } from "@/lib/listing-price";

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

type Section = [price: string | null, availableSeats: number, type?: "SEATED" | "GA"];
const seating = (assignmentMode: "AUTO" | "MANUAL", status: string, ...sections: Section[]) => ({
  assignmentMode, status,
  sections: sections.map(([price, availableSeats, type = "SEATED"], i) =>
    ({ id: "s" + i, name: "Section " + i, type, price, availableSeats })),
});

let stored: Record<string, unknown>;
let plan: unknown;
let planId: string | null;

beforeEach(() => {
  vi.resetAllMocks();
  // What the create form stores for an event priced per section.
  stored = { priceDecimal: "0.00", quota: 0, reserved: 0, sold: 0, available: 0, ticketType: "SEATED" };
  planId = "plan";
  gateway.query.mockImplementation(async document => {
    if (document === TicketDetailPublicDocument) {
      return { ticket: { ...stored, id: "self", title: "Main show", userId: "o", seatingPlan: planId && { id: planId }, event: null } };
    }
    if (document === ZoneBalancesDocument) return { seatingPlan: plan };
    return { ticketsConnection: { edges: [] } };
  });
});
afterEach(cleanup);

/** What each of the page's four places says about price and status. */
async function visit() {
  const { container } = render(await TicketDetailPage({ params: Promise.resolve({ ticketId: "self" }) }));
  const text = (node: Element | null | undefined) => (node?.textContent ?? "").replace(/\s+/g, " ");
  const fact = (label: RegExp) =>
    text([...container.querySelectorAll(".uppercase")].find(n => label.test(n.textContent!) && n.closest(".grid-cols-2"))?.parentElement);
  const aside = container.querySelector("aside")!;
  return {
    all: text(container),
    html: container.innerHTML,
    hero: text(container.querySelector("h1")!.closest(".h-80")!.firstElementChild!.parentElement!.querySelector(".top-4")),
    price: fact(/^(from|price)$/i),
    status: fact(/^status$/i),
    panel: text(aside),
    bar: text(aside.nextElementSibling),
    links: [...container.querySelectorAll('a[href="/tickets/self/seats"]')].map(text),
    props: JSON.stringify(gateway.panel.mock.calls),
  };
}

/** Words that tell the buyer what kind of page or ticket follows. */
const NAMES_A_KIND = /seat|zone|section|general admission/i;

const SELF_PICK = "MANUAL";
const AUTOMATIC = "AUTO";

it.each([
  ["self-pick", SELF_PICK],
  ["automatic with seated sections only", AUTOMATIC],
] as const)("sells section prices from the lowest one: %s", async (_, mode) => {
  plan = seating(mode, "ACTIVE", ["45.00", 30], ["25.00", 40]);
  const page = await visit();
  expect(page.price).toBe("From$25.00");
  expect(page.status).toBe("StatusOn sale");
  expect(page.panel).toMatch(/From\$25\.00.*On sale/);
  expect(page.bar).toContain("From$25.00");
  expect(page.hero).toContain("On sale");
  expect(page.all).not.toMatch(/\$0\.00|sold out|\d left/i);
  expect(page.links).toEqual(["View seat map", "Continue to seat map", "Continue to seat map"]);
});

it("drops an older stored price that no section charges", async () => {
  stored.priceDecimal = "7.77";
  plan = seating(SELF_PICK, "ACTIVE", ["25.00", 40], ["45.00", 30]);
  const page = await visit();
  expect(page.all).toContain("$25.00");
  expect(page.html + page.props).not.toContain("7.77");
});

it("never tells the stock stored on the ticket", async () => {
  Object.assign(stored, { quota: 7777, reserved: 7001, sold: 7002, available: 7003 });
  plan = seating(SELF_PICK, "ACTIVE", ["25.00", 40]);
  const page = await visit();
  expect(page.html + page.props).not.toMatch(/7777|700\d/);
});

it("shows one price for all seats as the price", async () => {
  stored.priceDecimal = "48.00";
  plan = seating(SELF_PICK, "ACTIVE", [null, 30], [null, 40]);
  const page = await visit();
  expect(page.price).toBe("Price$48.00");
  expect(page.status).toBe("StatusOn sale");
  expect(page.panel).toContain("$48.00");
  expect(page.all).not.toMatch(/sold out|\d left/i);
});

it("skips the cheapest section once it is sold out", async () => {
  plan = seating(SELF_PICK, "ACTIVE", ["25.00", 0], ["45.00", 30], ["60.00", 1]);
  const page = await visit();
  expect(page.price).toBe("From$45.00");
  expect(page.panel).toContain("$45.00");
  expect(page.bar).toContain("$45.00");
  expect(page.all).not.toContain("$25.00");
});

it("says sold out in every place, with a real price", async () => {
  plan = seating(SELF_PICK, "ACTIVE", ["45.00", 0], ["25.00", 0]);
  const page = await visit();
  expect(page.price).toBe("From$25.00");
  expect(page.status).toBe("StatusSold out");
  expect(page.panel).toMatch(/\$25\.00.*Sold out/);
  expect(page.hero).toContain("Sold out");
  expect(page.all).not.toMatch(/\$0\.00|on sale/i);
  // The way to the seat map stays: a held seat can come back at any time.
  expect(page.links).toHaveLength(3);
});

it.each([[SELF_PICK, "SEATED"], [AUTOMATIC, "GA"]] as const)(
  "shows no price when a sold-out %s plan has none, only the placeholder", async (mode, type) => {
    plan = seating(mode, "ACTIVE", [null, 0, type]);
    const page = await visit();
    expect(page.price).toBe("Price—");
    expect(page.status).toBe("StatusSold out");
    expect(page.panel).toContain("Sold out");
    expect(page.bar).toContain("Sold out");
    expect(page.panel + page.bar + page.price).not.toMatch(/\$|right now/);
  });

it.each(["ARCHIVED", "DRAFT"])("says that sales are paused when the plan is %s", async status => {
  plan = seating(SELF_PICK, status, ["25.00", 40], ["45.00", 30]);
  const page = await visit();
  expect(page.price).toBe("From$25.00");
  expect(page.status).toBe("StatusSales paused");
  expect(page.panel).toMatch(/\$25\.00.*Sales paused/);
  expect(page.hero).toContain("Sales paused");
  expect(page.all).not.toMatch(/\$0\.00|on sale|sold out/i);
});

it.each<[string, unknown]>([
  ["is missing from the answer", undefined],
  ["does not exist", null],
  ["has a negative stock", seating(SELF_PICK, "ACTIVE", ["25.00", -1])],
  ["has an unknown status", seating(SELF_PICK, "SOMETHING", ["25.00", 4])],
])("states no price and no status when the plan %s", async (_, answer) => {
  Object.assign(stored, { priceDecimal: "99.99", quota: 7777, available: 7774 });
  plan = answer;
  const page = await visit();
  expect(page.price).toBe("PricePrice unavailable right now");
  expect(page.status).toBe("StatusStatus unavailable right now");
  expect(page.panel).toMatch(/price unavailable right now/i);
  expect(page.bar).toMatch(/price unavailable right now/i);
  expect(page.all).not.toMatch(/\$|on sale|sold out|few left|paused|\d left/i);
  expect(page.html + page.props).not.toMatch(/99\.99|777\d/);
  expect(page.links).toEqual(["Choose your places", "Choose your places", "Choose your places"]);
  expect(page.all).not.toMatch(NAMES_A_KIND);
});

it.each<[string, unknown]>([
  ["a standing zone whose stock makes no sense", seating(AUTOMATIC, "ACTIVE", ["15.00", -1, "GA"])],
  ["a paused plan whose zones cannot be read", { status: "DRAFT", assignmentMode: "AUTO" }],
])("names no kind of page for %s", async (_, answer) => {
  plan = answer;
  const page = await visit();
  expect(page.links).toEqual(["Choose your places", "Choose your places", "Choose your places"]);
  expect(page.all).not.toMatch(NAMES_A_KIND);
});

it.each([
  ["that is no number", seating(SELF_PICK, "ACTIVE", ["free", 4], ["45.00", 4])],
  ["below zero", seating(SELF_PICK, "ACTIVE", ["-5.00", 4])],
])("states no price but keeps the status when a selling section has a price %s", async (_, answer) => {
  Object.assign(stored, { priceDecimal: "99.99", quota: 7777, available: 7774 });
  plan = answer;
  const page = await visit();
  expect(page.price).toBe("PricePrice unavailable right now");
  expect(page.status).toBe("StatusOn sale");
  expect(page.panel).toMatch(/price unavailable right now.*on sale/i);
  expect(page.bar).toMatch(/price unavailable right now/i);
  expect(page.hero).toContain("On sale");
  expect(page.all).not.toMatch(/\$|sold out|paused|\d left/i);
  expect(page.html + page.props).not.toMatch(/99\.99|777\d/);
});

it("answers a missing event with 'not found', but not a gateway that knows no answer", async () => {
  const visitWith = (answer: () => unknown) => {
    gateway.query.mockImplementation(async () => answer());
    return visit();
  };
  await expect(visitWith(() => ({ ticket: null }))).rejects.toThrow("NEXT_NOT_FOUND");
  await expect(visitWith(() => ({}))).rejects.toThrow("Missing event answer");
  await expect(visitWith(() => { throw new ApiError(404, "no Route matched"); })).rejects.toThrow("no Route matched");
});

it.each<[string, string, ReturnType<typeof seating>]>([
  ["section prices", "0.00", seating(SELF_PICK, "ACTIVE", ["45.00", 3], ["25.00", 4])],
  ["one section at the event price", "30.00", seating(AUTOMATIC, "ACTIVE", ["45.00", 3], [null, 4])],
  ["one price", "48.00", seating(SELF_PICK, "ACTIVE", [null, 4])],
  ["a price per seat", "0.00", seating(SELF_PICK, "ACTIVE", [null, 4])],
])("states the same price as the event's card: %s", async (_, price, answer) => {
  stored.priceDecimal = price;
  plan = answer;
  const card = "$" + listingOffer(answer, price)!.price;
  const page = await visit();
  for (const place of [page.price, page.panel, page.bar]) expect(place).toContain(card);
});

it("leaves zone events as they were", async () => {
  plan = seating(AUTOMATIC, "ACTIVE", ["15.00", 6, "GA"], ["15.00", 5]);
  const page = await visit();
  expect(page.hero).toBe("Few leftGA zones");
  expect(page.price).toBe("From$15.00");
  expect(page.status).toBe("StatusOn sale");
  expect(page.panel).toMatch(/From\$15\.00\+ fees at checkoutGA zonesOn saleChoose a zone/);
  expect(page.links).toEqual(["Choose a zone", "Choose a zone", "Choose a zone"]);
});

it("leaves plain general admission as it was", async () => {
  planId = null;
  stored = { priceDecimal: "20.00", quota: 100, reserved: 5, sold: 15, available: 80, ticketType: "GA" };
  const page = await visit();
  expect(page.hero).toBe("On saleGA");
  expect(page.price).toBe("Price$20.00");
  expect(page.status).toBe("StatusOn sale");
  expect(page.panel).toMatch(/From\$20\.00\+ fees at checkout80 leftGAOn saleBuy/);
  expect(page.bar).toContain("From$20.00");
});

const NOT_FOR_SALE = "The price can’t be shown right now, so this ticket can’t be ordered. Please try again later.";
const plainEvent = (priceDecimal: unknown, sold = 15) => {
  planId = null;
  stored = { priceDecimal, quota: 100, reserved: 5, sold, available: 95 - sold, ticketType: "GA" };
};

it.each([
  ["below zero", "-5.00"], ["above the limit", "10000000000.00"], ["empty", ""], ["no number", "free"],
])("does not offer a plain event for sale when its price is %s, and says why", async (_, price) => {
  plainEvent(price);
  const page = await visit();
  expect(screen.queryByRole("button", { name: "Buy" })).toBeNull();
  const buttons = screen.getAllByRole("button", { name: "Purchase Ticket" });
  expect(buttons).toHaveLength(2);
  for (const button of buttons) expect(button).toBeDisabled();
  for (const place of [page.panel, page.bar]) {
    expect(place).toContain("Price unavailable right now");
    expect(place).toContain(NOT_FOR_SALE);
  }
  expect(page.price).toBe("PricePrice unavailable right now");
  expect(page.status).toBe("StatusOn sale");
  expect(page.all).not.toContain("$");
});

it.each([["0", "$0.00"], ["24.755", "$24.76"], ["9999999999.99", "$9999999999.99"]])(
  "offers a plain event for sale at a price of %s", async (price, shown) => {
    plainEvent(price);
    const page = await visit();
    const buttons = screen.getAllByRole("button", { name: "Buy" });
    expect(buttons).toHaveLength(2);
    for (const button of buttons) expect(button).toBeEnabled();
    for (const place of [page.panel, page.bar]) expect(place).toContain(shown);
    expect(page.all).not.toMatch(/can’t be ordered|unavailable/);
  });

it.each(["-5.00", "20.00"])("says sold out before anything about a price of %s", async price => {
  plainEvent(price, 95);
  const page = await visit();
  const buttons = screen.getAllByRole("button", { name: "Sold Out" });
  expect(buttons).toHaveLength(2);
  for (const button of buttons) expect(button).toBeDisabled();
  expect(screen.queryByRole("button", { name: /buy|purchase/i })).toBeNull();
  expect(page.panel).toContain("This ticket is sold out.");
  expect(page.all).not.toMatch(/can’t be ordered|unavailable/);
});

it("does not list a plan that does not exist as for sale", () => {
  expect(listingOffer(null, "20.00")).toBeNull();
});
