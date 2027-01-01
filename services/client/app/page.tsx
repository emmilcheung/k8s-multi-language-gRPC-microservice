import Link from "next/link";
import { cursorKind } from "@/lib/catalog-filter";
import { catalogCursor, catalogLinkCursor } from "@/lib/catalog-link";
import { fetchTicketPageViaGraphQL, type TicketPage } from "@/app/actions/tickets";
import { EventPoster } from "@/components/system";
import { Input } from "@/components/ui/input";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { Search, MapPin, Calendar } from "lucide-react";
import BrowseFiltersClient from "@/app/_components/browse-filters";
import { formatPrice, toCents } from "@/lib/money";
import { cn } from "@/lib/utils";
import { parseCategories } from "@/lib/categories";
import type { TicketFilter } from "@/lib/graphql/generated";

export function catalogSort(q: string, rawSort: unknown): TicketFilter["sort"] {
  if (rawSort === "price") return "PRICE";
  return !q || rawSort === "date" ? "DATE" : undefined;
}

const CATEGORIES = [
  { name: "Concerts", value: "concert" },
  { name: "Sports", value: "sport" },
  { name: "Comedy", value: "comedy" },
  { name: "Theatre", value: "theatre" },
  { name: "Festivals", value: "festival" },
  { name: "Other", value: "other" },
];

interface HomePageProps {
  searchParams?: Promise<Record<string, string | string[] | undefined>>;
}

function pickString(value: string | string[] | undefined): string | null {
  if (!value) return null;
  return Array.isArray(value) ? value[0] ?? null : value;
}

export default async function HomePage({ searchParams }: HomePageProps = {}) {
  const resolvedParams = (await searchParams) ?? {};
  const after = pickString(resolvedParams.after);
  const q = (pickString(resolvedParams.q) ?? "").trim();
  const categoryParam = pickString(resolvedParams.category);
  const availabilityParam = pickString(resolvedParams.availability);
  const maxPriceChip = pickString(resolvedParams.maxPrice);
  const priceParam = pickString(resolvedParams.price);
  const dateFilter = pickString(resolvedParams.date);
  const sort = catalogSort(q, pickString(resolvedParams.sort));
  const view = pickString(resolvedParams.view) === "list" ? "list" : "grid";

  const buildHref = (updates: Record<string, string | null>) => {
    const next = new URLSearchParams();
    for (const [key, value] of Object.entries(resolvedParams)) {
      const asString = pickString(value);
      if (key !== "after" && asString) next.set(key, asString);
    }
    for (const [key, value] of Object.entries(updates)) {
      if (value && value.length > 0) next.set(key, value);
      else next.delete(key);
    }
    const queryString = next.toString();
    return queryString ? `/?${queryString}` : "/";
  };

  // Build server-side TicketFilter from searchParams
  // Build price bounds from bands (price param) or chip (maxPrice)
  let minPrice: number | undefined;
  let maxPrice: number | undefined;

  const bandRanges: Array<[number, number | null]> = [];
  if (priceParam) {
    const bands = priceParam.split(",");
    for (const band of bands) {
      if (band === "0-25") bandRanges.push([0, 25]);
      else if (band === "25-50") bandRanges.push([25, 50]);
      else if (band === "50-100") bandRanges.push([50, 100]);
      else if (band === "100+") bandRanges.push([100, null]);
    }
    if (bandRanges.length > 0) {
      const minPrices = bandRanges.map(r => r[0]);
      const maxPrices = bandRanges.map(r => r[1]).filter(m => m !== null) as number[];
      minPrice = Math.min(...minPrices);
      if (maxPrices.length === bandRanges.length) {
        maxPrice = Math.max(...maxPrices);
      }
    }
  } else if (maxPriceChip) {
    maxPrice = Number(maxPriceChip);
  }

  const { categories, unknown } = parseCategories(categoryParam);
  // Listing everything would look as if the filter had matched it.
  const noKnownCategory = unknown.length > 0 && categories.length === 0;

  // Determine availableOnly (default to true for catalog view)
  const availableOnly = !availabilityParam || availabilityParam === "on-sale" || availabilityParam === "hide-sold-out";

  // Build the filter object (omit undefined keys)
  const ticketFilter: TicketFilter = {
    upcomingOnly: true,
    ...(q && { search: q }),
    ...(sort && { sort }),
    // One category is sent the way older servers understand it.
    ...(categories.length === 1 && { category: categories[0] }),
    ...(categories.length > 1 && { categories }),
    ...(minPrice !== undefined && { minPrice }),
    ...(maxPrice !== undefined && { maxPrice }),
    ...(availableOnly && { availableOnly }),
  };

  const cursor = after ? catalogCursor(after, resolvedParams) : null;
  const mismatch = Boolean(after && (!cursor || !cursorKind(cursor, sort)));
  const failure: TicketPage = { failed: true, tickets: [], cursor: null, hasMore: false };
  const none: TicketPage = { tickets: [], cursor: null, hasMore: false };
  const firstPage = mismatch ? failure : noKnownCategory ? none : await fetchTicketPageViaGraphQL(cursor, ticketFilter, {
    bands: bandRanges, date: dateFilter,
  }).catch(() => failure);

  const tickets = firstPage.tickets;

  // Fix hero-steals-result bug: only show hero on unfiltered default view
  const hasActiveFilter = Boolean(q || categoryParam || priceParam || maxPriceChip || availabilityParam || dateFilter);
  let heroTicket: typeof firstPage.tickets[0] | undefined;
  let gridTickets: typeof firstPage.tickets;

  if (hasActiveFilter || after) {
    heroTicket = undefined;
    gridTickets = tickets;
  } else {
    heroTicket = tickets[0];
    gridTickets = tickets.slice(1);
  }

  const heroTitle = heroTicket?.event?.title || heroTicket?.title || "Featured Event";
  const heroDate = heroTicket?.event?.startsAt
    ? new Date(heroTicket.event.startsAt).toLocaleDateString("en-US", {
        weekday: "short",
        month: "short",
        day: "numeric",
      })
    : "TBA";
  const heroVenue = heroTicket?.event?.venueName || "Venue TBA";

  return (
    <div className="flex flex-col">
      {/* ── Search header ─────────────────────────────────────────────────── */}
      <section className="border-b border-line bg-page px-8 py-6">
        <form action="/" className="flex items-center gap-3 max-w-2xl">
          {pickString(resolvedParams.sort) && sort && <input type="hidden" name="sort" value={sort.toLowerCase()} />}
          {["category", "availability", "date", "price", "maxPrice", "view"].map((name) => {
            const value = pickString(resolvedParams[name]);
            return value ? <input key={name} type="hidden" name={name} value={value} /> : null;
          })}
          <Input
            key={q}
            name="q"
            type="text"
            placeholder="Search events, artists, venues..."
            defaultValue={q}
            leading={<Search className="size-4 text-mute" />}
            className="flex-1"
          />
          <Button type="submit" variant="outline" size="sm">
            Search
          </Button>
        </form>
      </section>

      {/* ── Quick filter chips ────────────────────────────────────────────── */}
      <section className="border-b border-line bg-card px-8 py-4 flex items-center gap-2 overflow-x-auto">
        <span className="text-sm font-medium text-ink shrink-0">Quick filters:</span>
        <Link href={buildHref({ date: null, maxPrice: null, price: null })} className="shrink-0">
          <Badge tone="neutral" className="shrink-0">All events</Badge>
        </Link>
        <Link href={buildHref({ date: "tonight" })} className="shrink-0">
          <Badge tone="neutral" variant="outline" className="shrink-0">Tonight</Badge>
        </Link>
        <Link href={buildHref({ maxPrice: "50", price: null })} className="shrink-0">
          <Badge tone="neutral" variant="outline" className="shrink-0">Under $50</Badge>
        </Link>
        <Link href={buildHref({ date: "weekend" })} className="shrink-0">
          <Badge tone="neutral" variant="outline" className="shrink-0">This weekend</Badge>
        </Link>
      </section>

      {/* ── Category cards ────────────────────────────────────────────────── */}
      <section className="px-8 py-6 border-b border-line">
        <div className="grid grid-cols-2 sm:grid-cols-3 lg:grid-cols-6 gap-3">
          {CATEGORIES.map((cat) => (
            <Link
              key={cat.name}
              href={buildHref({ category: cat.value })}
              className="flex flex-col gap-2 rounded-md border border-line bg-card p-3 hover:border-mute hover:bg-subtle transition-colors"
            >
              <span className="text-sm font-medium text-ink">{cat.name}</span>
              <span className="text-xs font-mono text-mute">category</span>
            </Link>
          ))}
        </div>
      </section>

      {/* ── Hero event card ───────────────────────────────────────────────── */}
      {heroTicket && (
        <section className="px-8 py-6 border-b border-line">
          <Link
            href={`/tickets/${heroTicket.id}`}
            className="grid grid-cols-1 md:grid-cols-2 gap-0 rounded-lg border border-line overflow-hidden bg-card hover:border-mute transition-colors"
          >
            {/* Left: gradient stripe + text */}
            <div className="bg-gradient-to-br from-accent/80 to-accent p-8 flex flex-col justify-between text-white">
              <div>
                <div className="text-xs font-semibold uppercase tracking-widest opacity-85 mb-6">
                  Featured event
                </div>
                <h2 className="text-2xl font-semibold leading-tight mb-4">{heroTitle}</h2>
              </div>
              <div className="flex flex-col gap-3 text-sm opacity-90">
                <div className="flex items-center gap-2">
                  <Calendar className="size-4" />
                  <span>{heroDate}</span>
                </div>
                <div className="flex items-center gap-2">
                  <MapPin className="size-4" />
                  <span>{heroVenue}</span>
                </div>
              </div>
            </div>

            {/* Right: price + CTA */}
            <div className="p-8 flex flex-col justify-center gap-6">
              {heroTicket.price === null ? (
                <p className="text-sm text-mute">Price unavailable right now</p>
              ) : (
                <div>
                  <div className="text-xs text-mute uppercase tracking-wider mb-2">Starting at</div>
                  <div className="text-3xl font-semibold font-mono tabular-nums text-ink">
                    {formatPrice(heroTicket.price)}
                  </div>
                  <div className="text-xs text-mute mt-2">+ fees shown at checkout</div>
                </div>
              )}
              <span className="inline-flex items-center justify-center rounded-[min(var(--radius-md),12px)] bg-accent px-4 py-2.5 text-sm font-medium text-on-accent">
                {heroTicket.price === null ? "View event" : "Get tickets"}
              </span>
            </div>
          </Link>
        </section>
      )}

      {/* ── Main grid with filters ────────────────────────────────────────– */}
      <section className="px-8 py-6 flex gap-6">
        {/* Filter sidebar */}
        <aside className="hidden lg:flex flex-col w-56 gap-6">
          <BrowseFiltersClient />
        </aside>

        {/* Grid */}
        <div className="flex-1 flex flex-col gap-6">
          {/* Grid header + sort/view toggle */}
          <div className="flex items-center justify-between">
            <div className="flex items-center gap-3">
              <h3 className="text-sm font-semibold text-ink">
                {firstPage.failed ? "Events" : `Events on this page (${tickets.length})`}
              </h3>
            </div>
            <div className="flex items-center gap-2">
              <Link href={buildHref({ sort: sort === "DATE" ? "price" : sort === "PRICE" && q ? null : "date" })}>
                <Button variant="ghost" size="sm">Sort: {sort === "DATE" ? "Date" : sort === "PRICE" ? "Price" : "Relevance"}</Button>
              </Link>
              <div className="flex border border-line rounded-md overflow-hidden">
                <Link
                  href={buildHref({ view: "grid", after })}
                  aria-label="Grid view"
                  className={cn("px-2 py-1.5", view === "grid" ? "bg-ink text-card" : "bg-card text-mute")}
                >
                  <svg className="size-4" fill="currentColor" viewBox="0 0 24 24">
                    <rect x="3" y="3" width="7" height="7" />
                    <rect x="14" y="3" width="7" height="7" />
                    <rect x="3" y="14" width="7" height="7" />
                    <rect x="14" y="14" width="7" height="7" />
                  </svg>
                </Link>
                <Link
                  href={buildHref({ view: "list", after })}
                  aria-label="List view"
                  className={cn("px-2 py-1.5", view === "list" ? "bg-ink text-card" : "bg-card text-mute")}
                >
                  <svg className="size-4" fill="currentColor" viewBox="0 0 24 24">
                    <rect x="3" y="4" width="18" height="2" />
                    <rect x="3" y="11" width="18" height="2" />
                    <rect x="3" y="18" width="18" height="2" />
                  </svg>
                </Link>
              </div>
            </div>
          </div>

          {unknown.length > 0 && (
            <p role="status" className="rounded-md border border-line bg-card px-4 py-3 text-sm text-ink">
              There is no category called {unknown.map((word) => `“${word}”`).join(" or ")}.{" "}
              <Link className="underline" href={buildHref({ category: null })}>Show all categories</Link>
            </p>
          )}

          {firstPage.unchecked && (
            <p role="status" className="rounded-md border border-line bg-card px-4 py-3 text-sm text-ink">
              Some events could not be checked because their prices are unavailable right now.{" "}
              <a className="underline" href={buildHref({ after })}>Retry</a>
            </p>
          )}

          {/* Grid of events */}
          {firstPage.failed ? (
            <div role="alert" className="py-16 text-center">
              <p>{mismatch ? "This link does not match this search." : sort ? "We could not put these events in order. Retry, or narrow your search." : "We couldn’t load this page of events."}</p>
              {!mismatch && <a className="underline" href={buildHref({ after })}>Retry</a>}
              {after && <Link className="ml-4 underline" href={buildHref({ after: null })}>Start over</Link>}
            </div>
          ) : gridTickets.length > 0 ? (
            <div className={cn("gap-4", view === "grid" ? "grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3" : "flex flex-col")}>
              {gridTickets.map((ticket) => {
                const date = ticket.event?.startsAt
                  ? new Date(ticket.event.startsAt).toLocaleDateString("en-US", {
                      month: "short",
                      day: "numeric",
                    })
                  : "TBA";
                return (
                  <EventPoster
                    key={ticket.id}
                    title={ticket.event?.title || ticket.title}
                    venue={ticket.event?.venueName || "Venue TBA"}
                    date={date}
                    priceFromCents={toCents(ticket.price)}
                    href={`/tickets/${ticket.id}`}
                    className={view === "list" ? "sm:max-w-none lg:max-w-none" : undefined}
                  />
                );
              })}
            </div>
          ) : heroTicket || noKnownCategory ? null : (
            <div className="py-16 text-center">
              {!firstPage.unchecked && (
                <p className="text-sm text-mute">
                  {firstPage.unfinished ? "No matches so far" : after ? "No more events" : "No events available"}
                </p>
              )}
              {after && <Link className="underline" href={buildHref({ after: null })}>Start over</Link>}
            </div>
          )}
          {(firstPage.hasMore || firstPage.unfinished) && firstPage.cursor && firstPage.cursor !== cursor && (
            <Link href={buildHref({ after: catalogLinkCursor(firstPage.cursor, resolvedParams) })} className="self-center underline">
              {firstPage.hasMore ? "Next page" : "Keep looking"}
            </Link>
          )}
        </div>
      </section>
    </div>
  );
}
