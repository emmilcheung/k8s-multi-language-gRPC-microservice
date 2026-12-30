import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import HomePage from "@/app/page";
import { fetchTicketPageViaGraphQL } from "@/app/actions/tickets";
import { ApiError } from "@/lib/api";
import type { TicketFilter } from "@/lib/graphql/generated";

const gateway = vi.hoisted(() => ({ query: vi.fn(), rest: vi.fn(), push: vi.fn(), searchParams: new URLSearchParams() }));
vi.mock("next/cache", () => ({ revalidatePath: vi.fn() }));
vi.mock("next/headers", () => ({ cookies: async () => ({ toString: () => "" }) }));
vi.mock("next/navigation", () => ({
  useRouter: () => ({ push: gateway.push }), useSearchParams: () => gateway.searchParams,
  redirect: vi.fn(), notFound: vi.fn(),
}));
vi.mock("next/link", () => ({ default: (props: React.ComponentProps<"a">) => <a {...props} /> }));
vi.mock("@/lib/server-utils", () => ({ base: () => "http://qa.invalid", authHeaders: async () => ({}) }));
vi.mock("@/lib/graphql/execute", () => ({ executeQuery: gateway.query, executeMutation: vi.fn() }));
vi.mock("@/app/actions/venues", () => ({ createSeatingPlanForTicket: vi.fn() }));
vi.mock("@/lib/api", async (load) => ({ ...(await load<object>()), serverApi: gateway.rest }));

type Row = { id: string; title: string; category?: string };
const row = (id: string, category?: string): Row => ({ id, title: "Show " + id, ...(category && { category }) });
const ALL = [row("music", "CONCERT"), row("match", "SPORTS"), row("standup", "COMEDY"), row("play", "THEATRE"), row("fair", "FESTIVAL"), row("misc", "OTHER")];

function connection(rows: Row[], sort: string | undefined = "DATE", hasNextPage = false) {
  const cursor = (r: Row, i: number) => sort === "DATE" ? `d1:m:${i}:${r.id}` : sort === "PRICE" ? `p1:m:10:${r.id}` : `${1700000000000 - i}:${r.id}`;
  return { ticketsConnection: {
    edges: rows.map((r, i) => ({ node: { ...r, price: "10", priceDecimal: "10", seatingPlan: null }, cursor: cursor(r, i) })),
    pageInfo: { hasNextPage, endCursor: rows.length ? cursor(rows.at(-1)!, rows.length - 1) : null },
  } };
}

beforeEach(() => {
  vi.resetAllMocks();
  gateway.query.mockResolvedValue(connection([]));
});
afterEach(cleanup);

async function show(url: string) {
  cleanup();
  gateway.searchParams = new URL(url, "http://localhost").searchParams;
  return render(await HomePage({ searchParams: Promise.resolve(Object.fromEntries(gateway.searchParams)) }));
}
/** Clicks a sidebar button and returns the address it asked for. */
function click(name: string): string {
  fireEvent.click(screen.getByRole("button", { name }));
  return gateway.push.mock.lastCall![0];
}
const params = (url: string) => Object.fromEntries(new URL(url, "http://localhost").searchParams);
const sent = () => gateway.query.mock.lastCall![1].filter;
const shown = () => screen.queryAllByRole("link").map(a => a.getAttribute("href")!).filter(h => h.startsWith("/tickets/")).map(h => h.slice("/tickets/".length));

const SIDEBAR = [
  ["Concerts", "concert", "CONCERT"],
  ["Sports", "sport", "SPORTS"],
  ["Comedy", "comedy", "COMEDY"],
  ["Theatre", "theatre", "THEATRE"],
  ["Festivals", "festival", "FESTIVAL"],
] as const;

describe("choosing categories in the sidebar", () => {
  it.each(SIDEBAR)("asks only for %s", async (label, slug, category) => {
    await show("/");
    const url = click(label);
    expect(params(url)).toEqual({ category: slug });
    await show(url);
    expect(sent()).toMatchObject({ category });
    expect(sent()).not.toHaveProperty("categories");
  });

  it("asks for any of several, and drops one that is clicked again", async () => {
    await show("/");
    let url = "/";
    for (const [label] of SIDEBAR) {
      url = click(label);
      await show(url);
    }
    expect(sent().categories).toEqual(SIDEBAR.map(c => c[2]));
    expect(sent()).not.toHaveProperty("category");
    for (const [label] of SIDEBAR.slice(1)) {
      url = click(label);
      await show(url);
    }
    expect(params(url)).toEqual({ category: "concert" });
    url = click("Concerts");
    expect(url).toBe("/");
  });

  it("keeps a first choice when a second is clicked before the page has changed", async () => {
    await show("/");
    click("Concerts");
    expect(params(click("Comedy"))).toEqual({ category: "concert,comedy" });
  });
});

const ACTIVE: Record<string, string>[] = [
  { q: "Show", price: "25-50", date: "week", availability: "on-sale", category: "comedy", sort: "price", view: "list" },
  { q: "Show", maxPrice: "50", date: "month", availability: "resale-only", category: "concert,theatre", sort: "date" },
];

describe.each(ACTIVE)("changing one filter with $category active", active => {
  const start = "/?" + new URLSearchParams({ ...active, after: "d1:m:1:a~stale" });

  it.each([
    ["date", "Tonight", { date: "tonight" }],
    ["category", "Sports", { category: active.category + ",sport" }],
    ["availability", "Hide sold out", { availability: "hide-sold-out" }],
  ])("keeps the others when the %s changes", async (_, label, changed) => {
    await show(start);
    expect(params(click(label))).toEqual({ ...active, ...changed });
  });

  it("keeps the others when a price range is chosen", async () => {
    await show(start);
    // A range and the "Under $50" chip are the same filter, so one replaces the other.
    const rest: Record<string, string> = { ...active };
    delete rest.maxPrice;
    const price = rest.price ? rest.price + ",100+" : "100+";
    expect(params(click("$100+"))).toEqual({ ...rest, price });
  });

  it("clears them all with Reset", async () => {
    await show(start);
    expect(click("Reset")).toBe("/");
  });

  it("keeps them when new search words are submitted", async () => {
    const { container } = await show(start);
    const form = container.querySelector("form")!;
    fireEvent.change(form.querySelector('input[name="q"]')!, { target: { value: "Other" } });
    const submitted = Object.fromEntries(new FormData(form) as unknown as Iterable<[string, string]>);
    expect(submitted).toEqual({ ...active, q: "Other" });
  });
});

it.each(["q=Show", "maxPrice=50", "sort=price"])("offers Reset when only %s is set", async query => {
  await show("/?" + query);
  expect(click("Reset")).toBe("/");
});

describe("links written earlier", () => {
  it.each([
    ["concert", "CONCERT"], ["concerts", "CONCERT"], ["Concerts", "CONCERT"], ["sport", "SPORTS"], ["sports", "SPORTS"],
    ["theatre", "THEATRE"], ["theater", "THEATRE"], ["festival", "FESTIVAL"], ["festivals", "FESTIVAL"],
    ["comedy", "COMEDY"], ["other", "OTHER"],
  ])("reads category=%s", async (value, category) => {
    await show("/?category=" + value);
    expect(sent()).toMatchObject({ category });
  });

  it("reads both spellings in one list and can switch one off", async () => {
    await show("/?category=concerts,sport");
    expect(sent().categories).toEqual(["CONCERT", "SPORTS"]);
    expect(params(click("Concerts"))).toEqual({ category: "sport" });
  });

  it("shows nothing and says why when no category is known", async () => {
    gateway.query.mockResolvedValue(connection(ALL));
    await show("/?category=jazz&q=Show");
    expect(screen.getByRole("status")).toHaveTextContent(/no category called “jazz”/i);
    expect(shown()).toEqual([]);
    expect(gateway.query).not.toHaveBeenCalled();
    expect(screen.getByRole("link", { name: /all categories/i })).toHaveAttribute("href", "/?q=Show");
  });

  it("filters by the known categories and names the unknown one", async () => {
    await show("/?category=concert,jazz");
    expect(sent()).toMatchObject({ category: "CONCERT" });
    expect(screen.getByRole("status")).toHaveTextContent(/no category called “jazz”/i);
  });
});

describe("the REST list, when GraphQL fails", () => {
  beforeEach(() => { gateway.query.mockRejectedValue(new Error("unavailable")); });
  const asked = () => Object.fromEntries(new URL(gateway.rest.mock.calls[0][0], "http://localhost").searchParams);

  it.each(SIDEBAR)("asks only for %s", async (_, slug, category) => {
    gateway.rest.mockResolvedValue([]);
    await show("/?sort=price&category=" + slug);
    expect(asked()).toMatchObject({ category, available: "true" });
  });

  it("asks for several categories and lists no other", async () => {
    gateway.rest.mockResolvedValue(ALL.map((r, i) => ({ ...r, price: "10", createdAt: new Date(1700000000000 - i).toISOString() })));
    await show("/?q=Show&category=concerts,comedy");
    expect(asked()).toMatchObject({ category: "CONCERT,COMEDY", available: "true", search: "Show" });
    expect(shown()).toEqual(["music", "standup"]);
  });

  it("includes sold-out events only when the availability filter allows them", async () => {
    gateway.rest.mockResolvedValue([]);
    await show("/?availability=resale-only&category=comedy");
    expect(asked()).not.toHaveProperty("available");
    expect(asked()).toMatchObject({ category: "COMEDY" });
  });

  it("fails rather than list everything when an older ticket-service cannot filter", async () => {
    gateway.rest.mockResolvedValue([{ id: "music", title: "Show music", price: "10", createdAt: new Date().toISOString() }]);
    await show("/?q=Show&category=comedy");
    expect(screen.getByRole("alert")).toBeInTheDocument();
    expect(shown()).toEqual([]);
  });
});

describe("when the server refuses a list of categories", () => {
  const refused = new ApiError(400, "unknown field", { graphQLErrors: [{ message: "unknown field" }] });

  it.each(["/?category=concert,comedy", "/?category=concert,comedy&q=Show", "/?category=concert,comedy&sort=price"])(
    "shows the load error and asks for nothing else (%s)", async url => {
      gateway.query.mockRejectedValueOnce(refused).mockResolvedValue(connection(ALL));
      gateway.rest.mockResolvedValue(ALL.map(r => ({ ...r, price: "10", createdAt: new Date().toISOString() })));
      await show(url);
      expect(screen.getByRole("alert")).toBeInTheDocument();
      expect(shown()).toEqual([]);
      expect(gateway.query).toHaveBeenCalledTimes(1);
      expect(gateway.rest).not.toHaveBeenCalled();
    });
});

describe("a caller that sends both category fields", () => {
  const both: TicketFilter = { category: "CONCERT", categories: ["SPORTS"] };
  const ids = async () => (await fetchTicketPageViaGraphQL(null, both)).tickets.map(t => t.id);

  it("lists either of them from GraphQL", async () => {
    gateway.query.mockResolvedValue(connection(ALL, "RELEVANCE"));
    expect(await ids()).toEqual(["music", "match"]);
  });

  it("asks the REST list for either of them", async () => {
    gateway.query.mockRejectedValue(new Error("unavailable"));
    gateway.rest.mockResolvedValue(ALL.map((r, i) => ({ ...r, price: "10", createdAt: new Date(1700000000000 - i).toISOString() })));
    expect(await ids()).toEqual(["music", "match"]);
    expect(new URL(gateway.rest.mock.calls[0][0], "http://localhost").searchParams.get("category")).toBe("CONCERT,SPORTS");
  });
});

it("keeps the categories in the next page link and refuses it under other ones", async () => {
  gateway.query.mockResolvedValue(connection(Array.from({ length: 21 }, (_, i) => row(String(i), "CONCERT")), "DATE", true));
  await show("/?category=concert,comedy&availability=on-sale");
  const next = screen.getByRole("link", { name: /next page/i }).getAttribute("href")!;
  expect(params(next)).toMatchObject({ category: "concert,comedy", availability: "on-sale" });
  gateway.query.mockClear();
  await show(next.replace("comedy", "sport"));
  expect(screen.getByRole("alert")).toHaveTextContent(/link does not match/i);
  expect(gateway.query).not.toHaveBeenCalled();
});
