import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { catalogLinkCursor } from "@/lib/catalog-link";
import HomePage from "@/app/page";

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

beforeEach(() => vi.resetAllMocks());
afterEach(cleanup);

const events = Array.from({ length: 63 }, (_, i) => ({
  id: "event-" + i, title: "Show " + i, price: "24.75", priceDecimal: "24.75", seatingPlan: null,
  createdAt: new Date(1700000000000 + i).toISOString(),
}));

it.each(["ranked", "mongo"])("walks every %s match once across outages and recovery", async start => {
  let url = "/?q=Show&maxPrice=50";
  const seen: string[] = [];
  for (let visit = 0; visit < 9; visit++) {
    gateway.searchParams = new URL(url, "http://localhost").searchParams;
    // Model an older resolver that silently restarts on a foreign cursor.
    gateway.query.mockImplementationOnce(async (_, { first, after }) => {
      if ((visit % 2 === 1) === (start === "ranked")) throw new Error("unavailable");
      const offset = after?.startsWith("os:") ? 63 - Number(after.split(":")[1]) : 0;
      const page = events.slice(offset, offset + first);
      return { ticketsConnection: {
        edges: page.map((node, i) => ({ node, cursor: `os:${63-offset-i-1}:${node.id}` })),
        pageInfo: { hasNextPage: offset + first < 63, endCursor: `os:${63-offset-page.length}:${page.at(-1)?.id}` },
      } };
    });
    gateway.rest.mockImplementation(async (path: string) => {
      const cursor = new URL(path, "http://localhost").searchParams.get("after");
      const time = Number(cursor?.split(":")[0]) || Infinity;
      return events.filter(e => Date.parse(e.createdAt) < time).reverse().slice(0, Number(new URL(path, "http://localhost").searchParams.get("limit")));
    });
    render(await HomePage({ searchParams: Promise.resolve(Object.fromEntries(gateway.searchParams)) }));
    const retry = screen.queryByRole("link", { name: /retry/i });
    if (retry) {
      expect(retry).toHaveAttribute("href", url);
      expect(screen.queryByText(/no events|no matches/i)).not.toBeInTheDocument();
      expect(screen.queryByRole("link", { name: /next page/i })).toBeNull();
    } else {
      for (const card of screen.queryAllByRole("link", { name: /Show \d+/ })) {
        seen.push(card.getAttribute("href")!);
      }
      const next = screen.queryByRole("link", { name: /next page/i });
      if (!next) break;
      url = next.getAttribute("href")!;
      expect(url).toContain("q=Show&maxPrice=50&after=");
    }
    cleanup();
  }
  const paths = events.map(e => "/tickets/" + e.id);
  expect(seen).toEqual(start === "ranked" ? paths : paths.reverse());
});

it("offers a retry when an older resolver returns a Mongo page for a ranked cursor", async () => {
  gateway.query.mockResolvedValueOnce({ ticketsConnection: {
    edges: [{ node: events[0] }], pageInfo: { endCursor: "123:a", hasNextPage: false },
  } });
  const params = { q: "Show", after: catalogLinkCursor("os:1:a", { q: "Show" }) };
  render(await HomePage({ searchParams: Promise.resolve(params) }));
  expect(screen.getByRole("link", { name: /retry/i })).toHaveAttribute("href", "/?" + new URLSearchParams(params));
  expect(gateway.rest).not.toHaveBeenCalled();
});

it("does not silently restart on a malformed cursor", async () => {
  render(await HomePage({ searchParams: Promise.resolve({ q: "Show", after: catalogLinkCursor("os:NaN:a", { q: "Show" }) }) }));
  expect(screen.getByRole("alert")).toHaveTextContent(/link does not match/i);
  expect(screen.queryByRole("link", { name: /next page/i })).toBeNull();
  expect(gateway.query).not.toHaveBeenCalled();
  expect(gateway.rest).not.toHaveBeenCalled();
});

type Source = "ranked" | "mongo" | "rest";
function catalog(count: number) {
  return Array.from({ length: count }, (_, i) => ({
    ...events[0], id: "row-" + i, title: "Show " + i,
    createdAt: new Date(1700000000000 - i).toISOString(),
    event: { startsAt: new Date(Date.now() + 86400000).toISOString() },
    seatingPlanId: "",
  }));
}

function model(source: Source, rows: ReturnType<typeof catalog>) {
  const cursor = (i: number, sort?: string) => {
    const provider = source === "ranked" ? "o" : "m";
    if (sort === "DATE") return `d1:${provider}:${1700000000000 + i}:row-${i}`;
    if (sort === "PRICE") return `p1:${provider}:${rows[i].price}:row-${i}`;
    return source === "ranked" ? `os:${rows.length - i}:row-${i}` : `${1700000000000 - i}:row-${i}`;
  };
  const offset = (after?: string | null) => after ? Number(after.split("row-")[1]) + 1 : 0;
  const calls = { reads: 0, plans: 0 };
  vi.stubGlobal("fetch", vi.fn(async (url: string) => {
    calls.plans++;
    if (url.includes("broken")) throw new Error("unreadable");
    return Response.json({ status: "active", assignmentMode: "auto", pricingMode: "section", sections: [{ type: "ga", price: "60.00" }] });
  }));
  gateway.query.mockImplementation(async (_, { first, after, id, filter }) => {
    if (id) {
      calls.plans++;
      return { seatingPlan: { status: "ACTIVE", sections: [
        { availableSeats: id.startsWith("sold") ? 0 : 1, price: "60.00" },
      ] } };
    }
    calls.reads++;
    if (source === "rest") throw new Error("unavailable");
    const start = offset(after);
    const edges = rows.slice(start, start + first).map((row, i) => ({
      cursor: cursor(start + i, filter.sort),
      node: { ...row, seatingPlan: row.seatingPlanId ? { id: row.seatingPlanId } : null },
    }));
    return { ticketsConnection: { edges, pageInfo: {
      endCursor: edges.at(-1)?.cursor ?? null,
      hasNextPage: source === "ranked" ? edges.length === first : start + first < rows.length,
    } } };
  });
  gateway.rest.mockImplementation(async (path: string) => {
    calls.reads++;
    const params = new URL(path, "http://localhost").searchParams;
    const start = offset(params.get("after"));
    return rows.slice(start, start + Number(params.get("limit"))).map((row, i) => ({ ...row, cursor: cursor(start + i, params.get("sort")?.toUpperCase()) }));
  });
  return calls;
}

afterEach(() => { vi.unstubAllGlobals(); });

async function walk(source: Source, rows: ReturnType<typeof catalog>, params = "") {
  const calls = model(source, rows);
  let url = "/?" + (source === "ranked" ? "q=Show&" : "") + params;
  const ids: string[] = [];
  let promised = false;
  let uncertain = 0;
  for (let n = 0; n < 12; n++) {
    calls.reads = calls.plans = 0;
    gateway.searchParams = new URL(url, "http://localhost").searchParams;
    const { container } = render(await HomePage({ searchParams: Promise.resolve(Object.fromEntries(gateway.searchParams)) }));
    const cards = [...container.querySelectorAll('a[href^="/tickets/row-"]')];
    expect(calls.reads).toBeLessThanOrEqual(6);
    expect(calls.plans).toBeLessThanOrEqual(64);
    if (promised) expect(cards.length).toBeGreaterThan(0);
    if (cards.length) expect(container.textContent).not.toMatch(/no events available|no more events|no matches/i);
    expect(container.querySelector('[role="alert"]')).toBeNull();
    ids.push(...cards.map(card => card.getAttribute("href")!.slice(9)));
    const link = [...container.querySelectorAll("a")].find(a => /^(Next page|Keep looking)$/.test(a.textContent!));
    cleanup();
    if (!link) return { ids, uncertain };
    promised = link.textContent === "Next page";
    if (!promised) uncertain++;
    url = link.getAttribute("href")!;
  }
  throw new Error("Catalog did not end");
}

for (const source of ["ranked", "mongo", "rest"] as const) {
  it.each([0, 1, 19, 20, 21, 40, 41])(`${source} reaches %i events without empty Next pages`, async count => {
    const rows = catalog(count);
    for (const params of ["", "price=0-25"]) {
      expect(await walk(source, rows, params)).toEqual({ ids: rows.map(r => r.id), uncertain: 0 });
    }
  });

  it.each([5, 30, 150])(`${source} checks %i hidden trailing plans`, async count => {
    const rows = catalog(20 + count);
    rows.slice(20).forEach((row, i) => { row.seatingPlanId = ["sold", "expensive", "broken"][i % 3] + i; });
    const result = await walk(source, rows, "price=0-25");
    expect(result.ids).toEqual(rows.slice(0, 20).map(r => r.id));
    expect(result.uncertain > 0).toBe(count > 32);
  });

  it(`${source} crosses gaps in dates, selected bands and plan availability`, async () => {
    const rows = catalog(60);
    rows.forEach((row, i) => { if (i !== 0 && i !== 45) row.event.startsAt = "2020-01-01"; });
    expect((await walk(source, rows, "date=week")).ids).toEqual(["row-0", "row-45"]);
    const bands = catalog(42);
    bands.forEach((row, i) => { row.price = row.priceDecimal = i === 0 ? "25.00" : i === 41 ? "100.00" : "60.00"; });
    expect((await walk(source, bands, "price=0-25,100%2B")).ids).toEqual(["row-0", "row-41"]);
    const plans = catalog(100);
    plans.slice(5, 95).forEach(row => { row.seatingPlanId = "sold" + row.id; });
    const result = await walk(source, plans);
    expect(result.uncertain).toBeGreaterThan(0);
    expect(result.ids).toEqual([...plans.slice(0, 5), ...plans.slice(95)].map(r => r.id));
  });
}

async function openCatalog(url: string) {
  cleanup();
  gateway.searchParams = new URL(url, "http://localhost").searchParams;
  return render(await HomePage({ searchParams: Promise.resolve(Object.fromEntries(gateway.searchParams)) }));
}

it("keeps the page on layout changes and bookmarks but rejects a changed search, filter or cursor", async () => {
  model("mongo", catalog(21));
  const start = "/?q=Show&price=0-25&date=week";
  await openCatalog(start);
  const next = screen.getByRole("link", { name: "Next page" }).getAttribute("href")!;
  await openCatalog(next);
  const list = screen.getByRole("link", { name: "List view" }).getAttribute("href")!;
  await openCatalog(list);
  const grid = screen.getByRole("link", { name: "Grid view" }).getAttribute("href")!;
  for (const url of [grid, list, next]) {
    const { container } = await openCatalog(url);
    expect(container.querySelectorAll('a[href^="/tickets/row-"]')).toHaveLength(1);
    expect(container.querySelector('a[href="/tickets/row-20"]')).not.toBeNull();
    expect(container.querySelector('a[href*="sort="]')?.getAttribute("href")).not.toContain("after=");
  }
  gateway.query.mockClear();
  for (const changed of [
    next.replace("Show", "Another"), next.replace("0-25", "25-50"), next.replace("week", "month"),
    next.replace("row-19", "nonexistent"), next + "&sort=price", start + "&after=1700000000000:fake",
  ]) {
    await openCatalog(changed);
    expect(screen.getByRole("alert")).toHaveTextContent(/link does not match this search/i);
    const params = new URL(changed, "http://localhost").searchParams;
    params.delete("after");
    expect(screen.getByRole("link", { name: "Start over" })).toHaveAttribute("href", "/?" + params);
    expect(screen.queryByRole("link", { name: "Next page" })).toBeNull();
  }
  expect(gateway.query).not.toHaveBeenCalled();
  expect(gateway.rest).not.toHaveBeenCalled();
});

it("offers a way back when the confirmed event sells out between clicks", async () => {
  const rows = catalog(21);
  model("mongo", rows);
  await openCatalog("/");
  const next = screen.getByRole("link", { name: "Next page" }).getAttribute("href")!;
  rows[20].seatingPlanId = "sold";
  await openCatalog(next);
  expect(screen.getByText("No more events")).toBeInTheDocument();
  expect(screen.getByRole("link", { name: "Start over" })).toHaveAttribute("href", "/");
});

it("resumes after five date-filtered batches without losing the first unseen row", async () => {
  const rows = catalog(422);
  rows.slice(0, 421).forEach(row => { row.event.startsAt = "2020-01-01"; });
  expect(await walk("rest", rows, "date=week")).toEqual({ ids: ["row-421"], uncertain: 1 });
});

it.each([false, true])("handles a failed second read with visible cards: %s", async visible => {
  const params = { q: "Show", date: "week" };
  const url = "/?" + new URLSearchParams(params);
  gateway.query.mockResolvedValueOnce({ ticketsConnection: {
    edges: visible ? [{ node: catalog(1)[0], cursor: "os:3:a" }] : [],
    pageInfo: { hasNextPage: true, endCursor: "os:3:a" },
  } }).mockRejectedValueOnce(new Error("outage"));
  await openCatalog(url);
  expect(gateway.rest).not.toHaveBeenCalled();
  expect(screen.queryByRole("link", { name: "Next page" })).toBeNull();
  if (visible) {
    expect(screen.getByRole("link", { name: /Show 0/ })).toBeInTheDocument();
    const after = catalogLinkCursor("os:3:a", params);
    expect(screen.getByRole("link", { name: "Keep looking" })).toHaveAttribute("href", "/?" + new URLSearchParams({ ...params, after }));
  } else {
    expect(screen.getByRole("link", { name: "Retry" })).toHaveAttribute("href", url);
  }
});

it.each(["ranked", "rest", "mongo"] as const)("keeps %s order through all pages with an explicit sort", async source => {
  const rows = catalog(41);
  // The model returns rows in backend order, independently of insertion time.
  rows.forEach((row, i) => {
    row.price = row.priceDecimal = (i + 0.25).toFixed(2);
    row.event.startsAt = new Date(1800000000000 + i * 86400000).toISOString();
  });
  for (const sort of ["price", "date"]) {
    const result = await walk(source, rows, "sort=" + sort);
    expect(result.ids).toEqual(rows.map(row => row.id));
    expect(gateway.query.mock.calls.at(-1)?.[1].filter.sort).toBe(sort.toUpperCase());
  }
});

it("rejects legacy REST rows when the requested order is unavailable", async () => {
  gateway.query.mockRejectedValue(new Error("router unavailable"));
  gateway.rest.mockResolvedValue(catalog(1));
  await openCatalog("/?sort=price");
  expect(screen.getByRole("alert")).toHaveTextContent(/could not put these events in order/i);
  expect(screen.getByRole("link", { name: "Retry" })).toHaveAttribute("href", "/?sort=price");
  expect(screen.queryByText("Show 0")).toBeNull();
});

it("never switches indexed order to REST on a failed continuation", async () => {
  const params = { q: "Show", sort: "price" };
  const url = "/?" + new URLSearchParams({ ...params, after: catalogLinkCursor("p1:o:12.50:row-3", params) });
  gateway.query.mockRejectedValue(new Error("index unavailable"));
  await openCatalog(url);
  expect(gateway.rest).not.toHaveBeenCalled();
  expect(screen.getByRole("link", { name: "Retry" })).toHaveAttribute("href", url);
});

it("shows a retry instead of a partial price order on a venue refusal", async () => {
  const { ApiError } = await import("@/lib/api-error");
  gateway.query.mockRejectedValue(new ApiError(400, "venue unavailable", { graphQLErrors: [{ message: "timeout" }] }));
  await openCatalog("/?sort=price");
  expect(gateway.rest).not.toHaveBeenCalled();
  expect(screen.getByRole("link", { name: "Retry" })).toBeInTheDocument();
});
