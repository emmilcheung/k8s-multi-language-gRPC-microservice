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
type Row = { id: string; plan: string; price?: string };
const row = (i: number, plan = ""): Row => ({ id: "row-" + i, plan });
const mixed = (count: number) => Array.from({ length: count }, (_, i) => row(i, ["", "zoned", "seated"][i % 3] && ["", "zoned", "seated"][i % 3] + i));

const site = {
  rows: [] as Row[], ranked: false, routerDown: false, venueDown: false,
  // Only the router's list is down, so the REST list answers while zones can still be read.
  listDown: false,
  answer: undefined as undefined | ((plan: string, read: "plan" | "balances" | "availability") => unknown),
};

function open() {
  const stored = (r: Row) => ({
    // A seated event sells at its ticket price, so that price is right
    // whenever its seats could be counted. Only the REST route is up here.
    title: "Show " + r.id, price: "price" in r ? r.price : !r.plan || (site.routerDown && String(r.plan).startsWith("seated")) ? "20.00" : STORED, quota: 7777, reserved: 1, sold: 2, available: 7774,
    createdAt: new Date(1700000000000 - Number(r.id.slice(4))).toISOString(),
    event: { title: "Show " + r.id, startsAt: "2099-01-01T00:00:00Z", venueName: "Hall" },
  });
  const at = (i: number, sort?: string) => sort === "DATE" ? `d1:${site.ranked ? "o" : "m"}:${i}:row-${i}`
    : sort === "PRICE" ? `p1:${site.ranked ? "o" : "m"}:1.00:row-${i}`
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
    if (site.listDown) throw new Error("list unavailable");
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

let warn: ReturnType<typeof vi.spyOn>;

beforeEach(() => {
  Object.assign(site, { rows: [], ranked: false, routerDown: false, venueDown: false, listDown: false, answer: undefined });
  warn = vi.spyOn(console, "warn").mockImplementation(() => {});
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
  // Running out of time says nothing about the stored prices.
  expect(warn).not.toHaveBeenCalled();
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

// Stored prices that no retry can turn into a price.
const OVER_LIMIT = "10000000000.00";
const UNUSABLE: Array<Partial<Row> & { plan: string }> = [
  { plan: "", price: OVER_LIMIT },
  { plan: "", price: "12,50" },
  { plan: "zonedbad", price: "20.00" },
  { plan: "zonednone", price: "" },
  { plan: "seated", price: OVER_LIMIT },
];
const unusable = (i: number, kind = i): Row => {
  const { plan, price } = UNUSABLE[kind % UNUSABLE.length];
  return { id: "row-" + i, plan: plan && plan + i, price };
};
// On sale within every filter used here.
const usable = (i: number, kind = i): Row => {
  const plan = ["", "zoned", "seated"][kind % 3];
  return { id: "row-" + i, plan: plan && plan + i, price: "20.00" };
};
const zonePrices = (plan: string, read: string) => {
  if (read !== "balances" || !/^zoned(bad|none)/.test(plan)) return undefined;
  return { seatingPlan: { status: "ACTIVE", sections: [{ availableSeats: 3, price: plan.startsWith("zonedbad") ? OVER_LIMIT : null }] } };
};

const SOURCES = [["GraphQL", false], ["REST", true]] as const;
const NOTICE = /some events could not be checked/i;

/** Every page from `url` on, with the ids each request warned about. */
async function pages(url: string) {
  const seen: Array<Awaited<ReturnType<typeof visit>> & { url: string; warned: string[] }> = [];
  for (let next: string | undefined | null = url; next;) {
    if (seen.length > 8) throw new Error("Catalog did not end");
    warn.mockClear();
    const page = await visit(next);
    expect(warn.mock.calls.length).toBeLessThanOrEqual(1);
    const warned = warn.mock.calls.length ? String(warn.mock.calls[0][0]).match(/row-\d+/g)! : [];
    expect(page.container.innerHTML).not.toContain(OVER_LIMIT);
    expect(page.container.innerHTML).not.toContain(STORED);
    expect(page.container.querySelector('[role="alert"]')).toBeNull();
    seen.push({ ...page, url: next, warned });
    next = page.next;
  }
  return seen;
}

it.each(SOURCES.flatMap(([source, listDown]) => ["price=0-25", "maxPrice=50", "sort=price&price=0-25", "q=Show&price=0-25"]
  .map(query => [source, query, listDown] as const)))(
  "leaves an unusable stored price out without a notice and logs it (%s, %s)", async (_, query, listDown) => {
    Object.assign(site, { listDown, answer: zonePrices, rows: Array.from({ length: 60 }, (_, i) => (i % 2 ? unusable : usable)(i, i >> 1)) });
    const seen = await pages("/?" + query);
    expect(seen.length).toBeGreaterThan(1);
    for (const page of seen) {
      expect(page.text).not.toMatch(NOTICE);
      expect(page.retry).toBeUndefined();
      expect(page.text).not.toMatch(UNAVAILABLE);
    }
    expect(seen.flatMap(page => [...page.cards.keys()])).toEqual(site.rows.filter((_, i) => !(i % 2)).map(r => r.id));
    expect(seen.flatMap(page => page.warned)).toEqual(site.rows.filter((_, i) => i % 2).map(r => r.id));
  });

const UNREAD: Record<string, [row: Partial<Row>, answer: (plan: string, read: string) => unknown]> = {
  "a failed plan read": [{ plan: "seated-odd" }, plan => plan === "seated-odd" ? new Response("", { status: 500 }) : undefined],
  "a failed seat count": [{ plan: "seated-odd" }, (plan, read) => plan === "seated-odd" && read === "availability" ? new Response("", { status: 502 }) : undefined],
  "a failed zone read": [{ plan: "zoned-odd" }, (plan, read) => plan === "zoned-odd" && read === "balances" ? Promise.reject(new Error("unavailable")) : undefined],
  "an unclear plan link": [{ plan: 7 as unknown as string }, () => undefined],
  "a price that is not text": [{ plan: "", price: 20 as unknown as string }, () => undefined],
  "no event price for a zone without one": [{ plan: "zonednone-odd", price: undefined }, () => undefined],
};

it.each(SOURCES.flatMap(([source, listDown]) => Object.keys(UNREAD).map(cause => [source, cause, listDown] as const)))(
  "shows the notice only on the page with a price it could not read (%s, %s)", async (_, cause, listDown) => {
    const [odd, answer] = UNREAD[cause];
    // Unusable prices on every page, one unreadable price on the second.
    const rows = Array.from({ length: 75 }, (_, i) => i % 5 === 4 ? unusable(i, (i - 4) / 5) : { id: "row-" + i, plan: "", price: "20.00" });
    rows[30] = { id: "row-30", price: "20.00", plan: "", ...odd };
    Object.assign(site, { listDown, rows, answer: (plan: string, read: "plan" | "balances") => answer(plan, read) ?? zonePrices(plan, read) });
    const seen = await pages("/?price=0-25");
    expect(seen.map(page => NOTICE.test(page.text))).toEqual([false, true, false]);
    expect(seen[1].retry).toBe(seen[1].url);
    expect(seen.flatMap(page => [...page.cards.keys()])).toEqual(rows.filter((r, i) => i % 5 !== 4 && i !== 30).map(r => r.id));
    expect(seen.flatMap(page => page.warned)).toEqual(rows.filter((_, i) => i % 5 === 4).map(r => r.id));
  });

it.each(SOURCES.flatMap(([source, listDown]) => ["", "sort=price", "q=Show"].map(query => [source, query, listDown] as const)))(
  "lists both kinds without a price when no price filter is on (%s, %s)", async (_, query, listDown) => {
    const rows = Array.from({ length: 30 }, (_, i) => i % 2 ? unusable(i, i >> 1) : { id: "row-" + i, plan: "", price: "20.00" });
    rows[24] = { id: "row-24", plan: "seated-odd", price: "20.00" };
    Object.assign(site, { listDown, rows, answer: (plan: string, read: "plan" | "balances") =>
      plan === "seated-odd" ? new Response("", { status: 500 }) : zonePrices(plan, read) });
    const seen = await pages("/?" + query);
    expect(seen).toHaveLength(2);
    const cards = seen.flatMap(page => [...page.cards]);
    expect(cards.map(([id]) => id)).toEqual(rows.map(r => r.id));
    for (const [i, [, text]] of cards.entries()) {
      if (i % 2 || i === 24) {
        expect(text).toMatch(UNAVAILABLE);
        expect(text).not.toContain("$");
      } else expect(text).toContain("$20.00");
    }
    for (const page of seen) {
      expect(page.text).not.toMatch(NOTICE);
      expect(page.warned).toEqual([]);
    }
  });

it.each(SOURCES)("gives the normal empty result when only unusable prices matched (%s, one read)", async (_, listDown) => {
  Object.assign(site, { listDown, rows: Array.from({ length: 45 }, (_, i) => unusable(i, i % 2)) });
  const seen = await pages("/?price=0-25");
  expect(seen).toHaveLength(1);
  expect(seen[0].text).toMatch(/no events available/i);
  expect(seen[0].text).not.toMatch(NOTICE);
  expect([seen[0].next, seen[0].retry]).toEqual([undefined, undefined]);
  // Both reads of this request end in one warning.
  expect(seen[0].warned).toEqual(site.rows.map(r => r.id));
});

it.each(SOURCES)("never offers a Next page that only unusable prices would fill (%s, plan checks used up)", async (_, listDown) => {
  Object.assign(site, { listDown, answer: zonePrices, rows: Array.from({ length: 90 }, (_, i) => unusable(i)) });
  const seen = await pages("/?price=0-25");
  expect(seen.length).toBeGreaterThan(1);
  for (const page of seen) {
    expect(page.cards.size).toBe(0);
    expect(page.text).not.toMatch(NOTICE);
    expect(page.text).not.toMatch(/next page/i);
  }
  expect(seen.at(-1)!.text).toMatch(/no more events/i);
  expect(seen.flatMap(page => page.warned)).toEqual(site.rows.map(r => r.id));
});
