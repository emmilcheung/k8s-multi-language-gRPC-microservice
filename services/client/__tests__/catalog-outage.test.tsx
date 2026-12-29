import { cleanup, render } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import HomePage from "@/app/page";
import { fetchTicketPageViaGraphQL } from "@/app/actions/tickets";
import { ApiError } from "@/lib/api-error";

const gateway = vi.hoisted(() => ({ query: vi.fn(), rest: vi.fn(), searchParams: new URLSearchParams() }));
vi.mock("next/cache", () => ({ revalidatePath: vi.fn() }));
vi.mock("next/headers", () => ({ cookies: async () => ({ toString: () => "" }) }));
vi.mock("next/navigation", () => ({
  useRouter: () => ({ push: vi.fn() }), useSearchParams: () => gateway.searchParams,
  redirect: vi.fn(), notFound: vi.fn(),
}));
vi.mock("next/link", () => ({ default: (props: React.ComponentProps<"a">) => <a {...props} /> }));
vi.mock("@/lib/server-utils", () => ({ base: () => "http://qa.invalid", authHeaders: async () => ({}) }));
vi.mock("@/lib/graphql/execute", () => ({ executeQuery: gateway.query, executeMutation: vi.fn() }));
vi.mock("@/app/actions/venues", () => ({ createSeatingPlanForTicket: vi.fn() }));
vi.mock("@/lib/api", async (load) => ({ ...(await load<object>()), serverApi: gateway.rest }));

beforeEach(() => { vi.resetAllMocks(); });
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.useRealTimers(); });

// A plan id says what its event is: zoned plans take their price from the
// router, seated ones from the venue REST route.
const STORED = "99.99";
const openPlan = { status: "active", pricingMode: "single", assignmentMode: "auto" };
type Row = { id: string; plan: string };
const row = (i: number, plan = ""): Row => ({ id: "row-" + i, plan });
const mixed = (count: number) => Array.from({ length: count }, (_, i) => row(i, ["", "zoned", "seated"][i % 3] && ["", "zoned", "seated"][i % 3] + i));

const site = {
  rows: [] as Row[], ranked: false, routerDown: false, venueDown: false,
  answer: undefined as undefined | ((plan: string, read: "plan" | "balances" | "availability") => unknown),
};

function open() {
  const stored = (r: Row) => ({
    // A seated event sells at its ticket price, so that price is right
    // whenever its seats could be counted. Only the REST route is up here.
    title: "Show " + r.id, price: !r.plan || (site.routerDown && String(r.plan).startsWith("seated")) ? "20.00" : STORED, quota: 7777, reserved: 1, sold: 2, available: 7774,
    createdAt: new Date(1700000000000 - Number(r.id.slice(4))).toISOString(),
    event: { title: "Show " + r.id, startsAt: "2099-01-01T00:00:00Z", venueName: "Hall" },
  });
  const at = (i: number, sort?: string) => sort === "DATE" ? `d1:${site.ranked ? "o" : "m"}:${i}:row-${i}`
    : site.ranked ? `os:${1000 - i}:row-${i}` : `${1700000000000 - i}:row-${i}`;
  const from = (after?: string | null) => after ? Number(after.split("row-")[1]) + 1 : 0;

  vi.stubGlobal("fetch", vi.fn(async (url: string) => {
    const [, plan, live] = /seating-plans\/([^/]+)(\/availability)?$/.exec(url)!;
    const custom = site.answer?.(plan, live ? "availability" : "plan");
    if (custom !== undefined) return custom;
    if (site.venueDown) return Response.json({ message: "unavailable" }, { status: 503 });
    if (live) return Response.json({ counts: { available: 4 } });
    return Response.json({ ...openPlan, sections: [{ type: plan.startsWith("zoned") ? "ga" : "seated", price: null }] });
  }));
  gateway.query.mockImplementation(async (_, { first, after, id, filter }) => {
    if (site.routerDown) throw new Error("connect ECONNREFUSED");
    if (id) {
      const custom = site.answer?.(id, "balances");
      if (custom !== undefined) return custom;
      if (site.venueDown) throw new ApiError(400, "subgraph unavailable", { graphQLErrors: [{ message: "venue" }] });
      return { seatingPlan: { status: "ACTIVE", sections: [{ availableSeats: 3, price: "15.00" }] } };
    }
    const start = from(after);
    const edges = site.rows.slice(start, start + first).map((r, i) => ({
      cursor: at(start + i, filter?.sort),
      node: { id: r.id, ...stored(r), priceDecimal: stored(r).price, seatingPlan: r.plan ? { id: r.plan } : null },
    }));
    return { ticketsConnection: { edges, pageInfo: {
      endCursor: edges.at(-1)?.cursor ?? null, hasNextPage: start + first < site.rows.length,
    } } };
  });
  gateway.rest.mockImplementation(async (path: string) => {
    const params = new URL(path, "http://localhost").searchParams;
    const start = from(params.get("after"));
    return site.rows.slice(start, start + Number(params.get("limit"))).map((r, i) => ({
      id: r.id, ...stored(r), seatingPlanId: r.plan, cursor: at(start + i, params.get("sort")?.toUpperCase()),
    }));
  });
}

beforeEach(() => {
  Object.assign(site, { rows: [], ranked: false, routerDown: false, venueDown: false, answer: undefined });
  open();
});

const UNAVAILABLE = /price unavailable right now/i;
const NOTHING = /no events available|no more events|no matches/i;

async function visit(url: string) {
  cleanup();
  gateway.searchParams = new URL(url, "http://localhost").searchParams;
  const { container } = render(await HomePage({ searchParams: Promise.resolve(Object.fromEntries(gateway.searchParams)) }));
  const cards = [...container.querySelectorAll<HTMLAnchorElement>('a[href^="/tickets/row-"]')];
  const link = (name: RegExp) => [...container.querySelectorAll("a")].find(a => name.test(a.textContent!))?.getAttribute("href");
  return {
    container, text: container.textContent!, next: link(/^(Next page|Keep looking)$/), retry: link(/^Retry$/),
    cards: new Map(cards.map(card => [card.getAttribute("href")!.slice(9), card.textContent!])),
  };
}

async function walk(url: string) {
  const cards: Array<[string, string]> = [];
  let pages = 0;
  for (let next: string | undefined | null = url; next; pages++) {
    if (pages > 8) throw new Error("Catalog did not end");
    const page = await visit(next);
    expect(page.container.innerHTML).not.toContain(STORED);
    expect(page.container.innerHTML).not.toMatch(/777\d/);
    expect(page.text).not.toMatch(NOTHING);
    if (pages) expect(page.cards.size).toBeGreaterThan(0);
    cards.push(...page.cards);
    next = page.next;
  }
  return { cards, pages };
}

it.each([
  ["router", "home", "/", false],
  ["router", "search", "/?q=Show", false],
  ["venue-service", "home", "/", false],
  ["venue-service", "search", "/?q=Show", true],
  ["venue-service", "search by date", "/?q=Show&sort=date", true],
])("keeps every event in place while the %s is down: %s", async (down, _, url, ranked) => {
  Object.assign(site, { rows: mixed(45), ranked, routerDown: down === "router", venueDown: down === "venue-service" });
  const { cards, pages } = await walk(url);
  expect(pages).toBe(3);
  expect(cards.map(([id]) => id)).toEqual(site.rows.map(r => r.id));
  for (const [i, [, text]] of cards.entries()) {
    const plan = site.rows[i].plan;
    const unknown = down === "router" ? plan.startsWith("zoned") : Boolean(plan);
    if (unknown) {
      expect(text).toMatch(UNAVAILABLE);
      expect(text).not.toMatch(/\$|on sale|left|available now|get tickets/i);
    } else {
      expect(text).not.toMatch(UNAVAILABLE);
    }
  }
});

// Bodies that say nothing about the plan, whichever read they answer.
const noAnswer: Record<string, () => unknown> = {
  "null": () => Response.json(null),
  "an empty object": () => Response.json({}),
  "a list": () => Response.json([]),
  "no body": () => new Response(""),
  "a page of HTML": () => new Response("<html></html>"),
  "a gateway without the route": () => Response.json({ message: "no Route matched with those values" }, { status: 404 }),
  "a 404 without a body": () => new Response("", { status: 404 }),
  "a 404 with null": () => Response.json(null, { status: 404 }),
  "another service's 404": () => Response.json({ error: "not found" }, { status: 404 }),
  "a refusal": () => Response.json({ error: "seating plan not found" }, { status: 403 }),
};

const failures: Record<string, [plan: string, read: string, answer: () => unknown]> = {
  ...Object.fromEntries(Object.entries(noAnswer).flatMap(([name, answer]) => [
    [`plan read with ${name}`, ["seated", "plan", answer]],
    [`seat count with ${name}`, ["seated", "availability", answer]],
  ])),
  "zone answer of null": ["zoned", "balances", () => null],
  "plan without zones": ["zoned", "balances", () => ({ seatingPlan: { status: "ACTIVE", sections: [] } })],
  "plan with zones of null": ["zoned", "balances", () => ({ seatingPlan: { status: "ACTIVE", sections: null } })],
  "empty plan": ["zoned", "balances", () => ({ seatingPlan: {} })],
  "refused connection": ["seated", "plan", () => Promise.reject(new TypeError("fetch failed"))],
  "server error": ["seated", "plan", () => new Response("", { status: 500 })],
  "rate limit": ["seated", "plan", () => new Response("", { status: 429 })],
  "cut-off body": ["seated", "plan", () => new Response("{")],
  "unknown status": ["seated", "plan", () => Response.json({ ...openPlan, status: "zzz", sections: [{ type: "ga", price: null }] })],
  "unreadable plan": ["seated", "plan", () => Response.json({ ...openPlan, sections: "many" })],
  "failed seat count": ["seated", "availability", () => new Response("", { status: 502 })],
  "unreadable seat count": ["seated", "availability", () => Response.json({ counts: { available: "4" } })],
  "GraphQL error": ["zoned", "balances", () => Promise.reject(new ApiError(400, "boom", { graphQLErrors: [{ message: "boom" }] }))],
  "unreadable zone": ["zoned", "balances", () => ({ seatingPlan: { status: "ACTIVE", sections: [{ availableSeats: "3", price: "x" }] } })],
  "missing zone answer": ["zoned", "balances", () => ({})],
};

it.each(Object.keys(failures))("shows one event without a price after a %s", async name => {
  const [plan, read, answer] = failures[name];
  site.rows = [row(0), row(1, plan + "-odd"), row(2, "zoned2")];
  site.answer = (id, asked) => id === plan + "-odd" && asked === read ? answer() : undefined;
  const { cards, text, container, next } = await visit("/?q=Show");
  expect([...cards.keys()]).toEqual(["row-0", "row-1", "row-2"]);
  expect(cards.get("row-1")).toMatch(UNAVAILABLE);
  expect(cards.get("row-1")).not.toContain("$");
  expect(cards.get("row-2")).toContain("$15.00");
  expect(container.innerHTML).not.toContain(STORED);
  expect(text).not.toMatch(/could not be checked/i);
  expect(next).toBeUndefined();
});

const refusals: Record<string, [plan: string, read: string, answer: () => unknown]> = {
  "sold-out seats": ["seated", "availability", () => Response.json({ counts: { available: 0 } })],
  "sold-out zones": ["zoned", "balances", () => ({ seatingPlan: { status: "ACTIVE", sections: [{ availableSeats: 0, price: "15.00" }] } })],
  "a paused plan": ["seated", "plan", () => Response.json({ ...openPlan, status: "inactive", sections: [{ type: "seated", price: null }] })],
  "a plan that is not open yet": ["zoned", "plan", () => Response.json({ status: "draft" })],
  "a plan paused between the two reads": ["zoned", "balances", () => ({ seatingPlan: { status: "ARCHIVED", sections: [{ availableSeats: 3, price: "15.00" }] } })],
  "no such plan": ["seated", "plan", () => Response.json({ error: "seating plan not found" }, { status: 404 })],
  "a plan removed between the two reads": ["zoned", "balances", () => ({ seatingPlan: null })],
  "a plan removed before its seats were counted": ["seated", "availability", () => Response.json({ error: "seating plan not found" }, { status: 404 })],
};

it.each(Object.keys(refusals))("hides an event after a clear answer: %s", async name => {
  const [plan, read, answer] = refusals[name];
  site.rows = [row(0), row(1, plan + "-odd"), row(2, "zoned2")];
  site.answer = (id, asked) => id === plan + "-odd" && asked === read ? answer() : undefined;
  for (const url of ["/?q=Show", "/?q=Show&price=0-25"]) {
    const { cards, text } = await visit(url);
    expect([...cards.keys()]).toEqual(["row-0", "row-2"]);
    expect(text).not.toMatch(UNAVAILABLE);
    expect(text).not.toMatch(/could not be checked/i);
  }
});

it("features an event without a price or a sales claim when its price is unknown", async () => {
  Object.assign(site, { rows: [row(0, "zoned0"), row(1)], venueDown: true });
  const { cards, container } = await visit("/");
  const hero = cards.get("row-0")!;
  expect(hero).toContain("Featured event");
  expect(hero).toMatch(UNAVAILABLE);
  expect(hero).not.toMatch(/\$|starting at|get tickets/i);
  expect(container.innerHTML).not.toContain(STORED);
});

it.each([true, false])("never returns the stored price or stock of an unchecked event (router down: %s)", async routerDown => {
  Object.assign(site, { rows: [row(0, "zoned0")], routerDown, venueDown: !routerDown });
  const page = await fetchTicketPageViaGraphQL(null);
  expect(page.tickets).toHaveLength(1);
  expect(JSON.stringify(page)).not.toMatch(/99\.99|777\d|quota|reserved|"available"/);
});

for (const [filter, query] of [["bands", "price=0-25"], ["limit", "maxPrice=50"]]) {
  it(`leaves unchecked events out of a price ${filter} and says so on every page`, async () => {
    Object.assign(site, { rows: mixed(45), ranked: true, venueDown: true });
    let url: string | null | undefined = `/?q=Show&${query}&date=year`;
    const ids: string[] = [];
    while (url) {
      const page = await visit(url);
      expect(page.text).toMatch(/some events could not be checked/i);
      expect(page.retry).toBe(url);
      expect(page.text).not.toMatch(NOTHING);
      expect(page.text).not.toMatch(UNAVAILABLE);
      expect(page.container.innerHTML).not.toContain(STORED);
      ids.push(...page.cards.keys());
      url = page.next;
    }
    expect(ids).toEqual(site.rows.filter(r => !r.plan).map(r => r.id));
  });
}

it("offers a retry instead of an empty result when no event could be checked against the price", async () => {
  Object.assign(site, { rows: [row(0, "zoned0"), row(1, "seated1")], venueDown: true });
  const down = await visit("/?price=0-25");
  expect(down.cards.size).toBe(0);
  expect(down.text).toMatch(/some events could not be checked/i);
  expect(down.text).not.toMatch(NOTHING);
  expect(down.retry).toBe("/?price=0-25");

  site.venueDown = false;
  const back = await visit(down.retry!);
  expect([...back.cards.keys()]).toEqual(["row-0"]);
  expect(back.text).not.toMatch(/could not be checked/i);
});

it("still says nothing matches when every event was checked", async () => {
  site.rows = [row(0, "seated0")];
  expect((await visit("/?price=0-25")).text).toMatch(/no events available/i);
});

it.each([
  ["home", "/", 21], ["a price band", "/?price=0-25", 100],
])("does not wait for one slow lookup after another on %s", async (_, url, count) => {
  vi.useFakeTimers();
  site.rows = Array.from({ length: count }, (_, i) => row(i, "seated" + i));
  site.answer = () => new Promise(() => {});
  const started = Date.now();
  let waited = Infinity;
  const page = visit(url).then(result => { waited = Date.now() - started; return result; });
  await vi.advanceTimersByTimeAsync(120_000);
  const { cards, text } = await page;
  expect(waited).toBeLessThanOrEqual(5_000);
  expect(cards.size).toBe(url === "/" ? 20 : 0);
  expect(text).toMatch(url === "/" ? UNAVAILABLE : /some events could not be checked/i);
});

it("does not let one hanging lookup spoil the rest of the page", async () => {
  vi.useFakeTimers();
  site.rows = Array.from({ length: 20 }, (_, i) => row(i, "zoned" + i));
  site.answer = plan => plan === "zoned3" ? new Promise(() => {}) : undefined;
  const page = visit("/?q=Show");
  await vi.advanceTimersByTimeAsync(120_000);
  const { cards } = await page;
  expect([...cards].filter(([, text]) => UNAVAILABLE.test(text)).map(([id]) => id)).toEqual(["row-3"]);
  expect(cards.size).toBe(20);
});

it("lists an event without a price when the REST list does not say clearly which plan it has", async () => {
  site.rows = [row(0), { id: "row-1", plan: 7 as unknown as string }];
  site.routerDown = true;
  const { cards, container } = await visit("/?q=Show");
  expect(cards.get("row-1")).toMatch(UNAVAILABLE);
  expect(cards.get("row-0")).toContain("$20.00");
  expect(container.innerHTML).not.toContain(STORED);
});
