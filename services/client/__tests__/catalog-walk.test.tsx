import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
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
  id: "event-" + i, title: "Show " + i, price: "24.75", priceDecimal: "24.75",
  createdAt: new Date(1700000000000 + i).toISOString(),
}));

it.each(["ranked", "mongo"])("walks every %s match once across outages and recovery", async start => {
  let url = "/?q=Show&maxPrice=50";
  const seen: string[] = [];
  for (let visit = 0; visit < 9; visit++) {
    gateway.searchParams = new URL(url, "http://localhost").searchParams;
    const after = gateway.searchParams.get("after");
    // Model an older resolver that silently restarts on a foreign cursor.
    gateway.query.mockImplementationOnce(async () => {
      if ((visit % 2 === 1) === (start === "ranked")) throw new Error("unavailable");
      const offset = after?.startsWith("os:") ? 63 - Number(after.split(":")[1]) : 0;
      const page = events.slice(offset, offset + 20);
      return { ticketsConnection: {
        edges: page.map(node => ({ node })),
        pageInfo: { hasNextPage: offset + 20 < 63, endCursor: `os:${63-offset-page.length}:${page.at(-1)?.id}` },
      } };
    });
    gateway.rest.mockImplementation(async (path: string) => {
      const cursor = new URL(path, "http://localhost").searchParams.get("after");
      const time = Number(cursor?.split(":")[0]) || Infinity;
      return events.filter(e => Date.parse(e.createdAt) < time).reverse().slice(0, 20);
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
  render(await HomePage({ searchParams: Promise.resolve({ q: "Show", after: "os:1:a" }) }));
  expect(screen.getByRole("link", { name: /retry/i })).toHaveAttribute("href", "/?q=Show&after=os%3A1%3Aa");
  expect(gateway.rest).not.toHaveBeenCalled();
});

it("does not silently restart on a malformed cursor", async () => {
  render(await HomePage({ searchParams: Promise.resolve({ q: "Show", after: "os:NaN:a" }) }));
  expect(screen.getByRole("alert")).toHaveTextContent(/couldn’t load/i);
  expect(screen.queryByRole("link", { name: /next page/i })).toBeNull();
  expect(gateway.query).not.toHaveBeenCalled();
  expect(gateway.rest).not.toHaveBeenCalled();
});
