// app/tickets/[ticketId]/page.tsx — Ticket detail page (public ISR shell).
// Buyer view only. Organizer editing lives at /organizer/events/[id]/edit.
// No server-side cookies() usage — this page renders as ISR (revalidate = 30s).

export const revalidate = 30;

// Opt this dynamic segment into static generation + ISR. Returning [] prerenders
// no specific ticket at build time; with dynamicParams (default true), each
// requested ticket is rendered on demand and then cached/revalidated — so the
// CDN/Kong can serve it with public, s-maxage headers instead of private.
export async function generateStaticParams(): Promise<{ ticketId: string }[]> {
  return [];
}

import { notFound } from "next/navigation";
import Link from "next/link";
import type { z } from "zod";
import { executePublicQuery } from "@/lib/graphql/execute-public";
import {
  TicketDetailPublicDocument,
  ZoneBalancesDocument,
  TicketsBrowseDocument,
} from "@/lib/graphql/generated";
import { eventOffer, linkedPlanId, listingOffer, zoneCents, zoneOverview } from "@/lib/listing-price";
import { formatCents, formatPrice, toCents } from "@/lib/money";
import { withTimeLimit } from "@/lib/time-limit";
import type { EventTicket, Ticket } from "@/lib/types";
import { buttonVariants } from "@/components/ui/button-variants";
import { Badge } from "@/components/ui/badge";
import { Card, CardHeader, CardTitle, CardContent } from "@/components/ui/card";
import { EventPoster } from "@/components/system";
import { cn } from "@/lib/utils";
import { PurchasePanel } from "./_components/purchase-panel";
import { QuickFacts } from "./_components/quick-facts";
import { SaveEventButton } from "./_components/save-event-button";
import { ArrowLeft, MapPin } from "lucide-react";

interface Props {
  params: Promise<{ ticketId: string }>;
}

// Coarse availability bucket — never expose the raw remaining count on the
// static shell (it is seconds-stale by design; the exact count is enforced
// server-side at reservation time).
type Availability = "on_sale" | "few_left" | "sold_out";
const FEW_LEFT_THRESHOLD = 20;

function coarseAvailability(remaining: number | null): Availability {
  if (remaining == null) return "on_sale";
  if (remaining <= 0) return "sold_out";
  if (remaining <= FEW_LEFT_THRESHOLD) return "few_left";
  return "on_sale";
}

async function getTicket(ticketId: string): Promise<Ticket> {
  const data = await executePublicQuery(TicketDetailPublicDocument, { id: ticketId });

  // Only an explicit null says that there is no such event. Everything else that
  // is not an event must not turn a page that exists into "not found".
  if (data.ticket === null) notFound();
  if (!data.ticket) throw new Error("Missing event answer");

  const gql = data.ticket;

  return {
    id: gql.id,
    title: gql.title,
    price: gql.priceDecimal,
    userId: gql.userId,
    orderId: gql.orderId ?? undefined,
    version: 0,
    quota: gql.quota,
    reserved: gql.reserved,
    sold: gql.sold,
    available: gql.available,
    maxPerUser: gql.maxPerUser ?? undefined,
    ticketType: gql.ticketType,
    // Throws when the answer does not say, so that no stored price is shown for a plan.
    seatingPlanId: linkedPlanId(gql) ?? undefined,
    event: gql.event
      ? {
          title: gql.event.title,
          description: gql.event.description ?? undefined,
          startsAt: gql.event.startsAt,
          endsAt: gql.event.endsAt ?? undefined,
          imageUrl: gql.event.imageUrl ?? undefined,
          venueName: gql.event.venueName ?? undefined,
          venueAddress: gql.event.venueAddress ?? undefined,
        }
      : undefined,
  };
}

/** One plan's price and availability, and all related lookups together. */
const LOOKUP_MS = 2_500;
const RELATED_MS = 5_000;
const RELATED_EVENTS = 3;
const RELATED_CANDIDATES = 20;
/** Lookups at the same time. Two rounds cover all candidates also when none answers. */
const RELATED_CONCURRENCY = 10;

/**
 * Null means that there is no such plan. Throws when there is no answer in
 * time. The request itself cannot carry the abort signal: Next.js would stop
 * caching the page.
 */
async function getPlan(id: string, ms = LOOKUP_MS) {
  const { seatingPlan } = await withTimeLimit(ms, () => executePublicQuery(ZoneBalancesDocument, { id }));
  if (seatingPlan === undefined) throw new Error("Missing seating plan answer");
  return seatingPlan;
}

/**
 * Up to three other events that can be bought. The ones that could not be read
 * only fill places left over. The price is null when there is none to show.
 */
async function getRelatedEvents(ticketId: string) {
  const deadline = Date.now() + RELATED_MS;
  const data = await withTimeLimit(RELATED_MS, () =>
    executePublicQuery(TicketsBrowseDocument, { first: RELATED_CANDIDATES + 1 }));
  const candidates = (data.ticketsConnection?.edges ?? [])
    .map(edge => edge.node)
    .filter(node => node.id !== ticketId && (node.seatingPlan !== null || !(node.available <= 0)))
    .slice(0, RELATED_CANDIDATES);

  type Related = Pick<(typeof candidates)[number], "id" | "title" | "event"> & { price: string | null };
  const onSale: Related[] = [];
  const unread: Related[] = [];
  for (let i = 0; i < candidates.length && onSale.length < RELATED_EVENTS; i += RELATED_CONCURRENCY) {
    const rounds = Math.ceil((candidates.length - i) / RELATED_CONCURRENCY);
    const ms = Math.min(LOOKUP_MS, (deadline - Date.now()) / rounds);
    const answers = await Promise.all(candidates.slice(i, i + RELATED_CONCURRENCY).map(
      async ({ id, title, event, available, seatingPlan, priceDecimal }) => {
        const item: Related = { id, title, event, price: null };
        try {
          const planId = linkedPlanId({ seatingPlan });
          if (!planId) return { list: available > 0 ? onSale : unread, item: { ...item, price: priceDecimal } };
          const offer = listingOffer(await getPlan(planId, ms), priceDecimal);
          return offer && { list: onSale, item: { ...item, price: offer.price } };
        } catch {
          return { list: unread, item };
        }
      }));
    for (const answer of answers) answer?.list.push(answer.item);
  }
  return [...onSale, ...unread].slice(0, RELATED_EVENTS);
}

export async function generateMetadata() {
  return { title: "Ticket — Ticketing" };
}

export default async function TicketDetailPage({ params }: Props) {
  const { ticketId } = await params;

  const stored = await getTicket(ticketId);
  // Both at the same time, so that one does not add to the wait for the other.
  const ownPlan = stored.seatingPlanId ? getPlan(stored.seatingPlanId) : null;
  const related = getRelatedEvents(stored.id).catch(() => []);

  let ticket: EventTicket = toCents(stored.price) === null ? { ...stored, price: null } : stored;
  const isSeated = Boolean(stored.seatingPlanId);
  // Events with a plan store zero quota and may have a zero base price. Only
  // the plan knows the actual supply and the prices shown at checkout.
  const basePrice = stored.price;
  let offer: ReturnType<typeof eventOffer> | null = null;
  let zones: z.infer<typeof zoneOverview>["sections"] | null = null;
  // Whether the plan sells by zone. Null until the answer says.
  let zoned: boolean | null = isSeated ? null : false;
  if (ownPlan) {
    try {
      const plan = await ownPlan;
      const read = eventOffer(plan, basePrice);
      const overview = zoneOverview.safeParse(plan);
      // A plan that is not for sale is that, whatever else is wrong with the answer.
      if (!overview.success && !read.paused) throw overview.error;
      offer = read;
      if (overview.success) {
        zoned = overview.data.assignmentMode === "AUTO" && overview.data.sections.some(s => s.type === "GA");
        if (zoned) zones = overview.data.sections;
      }
    } catch {
      // The page then states neither price nor availability.
    }
    // Everything on the ticket is sent to the browser, so what is stored on it goes.
    ticket = {
      ...ticket,
      price: offer?.price ?? null,
      available: offer?.available,
      quota: undefined, reserved: undefined, sold: undefined,
      ...(zones && { ticketType: "GA zones" }),
    };
  }
  const unknown = isSeated && !offer;
  const paused = offer?.paused ?? false;

  // GA max-per-order: honour maxPerUser if set; fall back to quota cap at 10; default 1.
  const gaMaxQuantity = ticket.quota
    ? Math.min(ticket.maxPerUser ?? ticket.quota, Math.min(ticket.quota, 10))
    : 1;

  const relatedEvents = await related;

  // GA availability: compute coarse bucket from quota counters. A plan without
  // GA zones is on sale or sold out; its seats page handles the rest.
  const gaRemaining =
    !isSeated && ticket.quota != null
      ? Math.max(0, ticket.quota - (ticket.reserved ?? 0) - (ticket.sold ?? 0))
      : null;

  const availability = coarseAvailability(
    zones || (isSeated && ticket.available === 0) ? ticket.available ?? null : gaRemaining);

  // GA purchase gate: only block when sold out / unavailable at the coarse level.
  // "isReserved" is not derivable without a cookie, so we skip that gate on the
  // static shell — the PurchaseButton server action will catch double-reservations.
  const purchaseGate =
    !isSeated && availability === "sold_out"
      ? {
          label: "Sold Out",
          badge: "Sold Out",
          badgeClass: "bg-destructive/15 text-destructive border-destructive/20",
          message: "This ticket is sold out.",
        }
      : null;

  // A zone that sells nothing may still have the zero stored for events priced in the plan.
  const zonePrice = (zone: NonNullable<typeof zones>[number]) => {
    const cents = zoneCents(zone.price, basePrice);
    const selling = !paused && zone.availableSeats > 0;
    return formatCents(cents === 0 && !selling ? null : cents) ?? "—";
  };

  const availabilityLabel = paused ? "Sales paused" :
    availability === "sold_out"
      ? "Sold out"
      : availability === "few_left"
        ? "Few left"
        : "On sale";

  return (
    <div className="flex flex-col gap-8 max-w-6xl mx-auto">
      {/* Back button */}
      <Link
        href="/"
        className={cn(
          buttonVariants({ variant: "ghost", size: "sm" }),
          "gap-1.5 text-mute self-start -ml-2 text-xs"
        )}
      >
        <ArrowLeft className="w-3.5 h-3.5" />
        All tickets
      </Link>

      {/* Main grid: left column (content) + right column (purchase panel) */}
      <div className="grid grid-cols-1 lg:grid-cols-3 gap-6">
        {/* Left — 2 columns of main content */}
        <div className="lg:col-span-2 flex flex-col gap-6">
          {/* Rich hero with background image or gradient */}
          <div className="relative overflow-hidden rounded-lg border border-line h-80">
            {/* Background — plain <img> (imageUrl is an arbitrary organizer URL;
                next/image would require every host in images.remotePatterns). */}
            {ticket.event?.imageUrl ? (
              // eslint-disable-next-line @next/next/no-img-element
              <img
                src={ticket.event.imageUrl}
                alt={ticket.event?.title || ticket.title || "Event"}
                className="absolute inset-0 h-full w-full object-cover"
              />
            ) : (
              <div className="absolute inset-0 bg-gradient-to-br from-accent/70 via-accent to-ink" />
            )}

            {/* Scrim overlay for legibility */}
            <div className="absolute inset-0 bg-gradient-to-t from-black/60 to-transparent" />

            {/* Top-left badges */}
            <div className="absolute top-4 left-4 flex gap-2 z-10">
              {!unknown && (
                <Badge
                  tone="neutral"
                  dot
                  className="bg-black/40 text-white border-white/25"
                >
                  {availabilityLabel}
                </Badge>
              )}
              {/* The stored type says seated also for a plan that sells by zone. */}
              {zoned !== null && (
                <Badge
                  tone="neutral"
                  className="bg-black/40 text-white border-white/25"
                >
                  {ticket.ticketType ?? "General Admission"}
                </Badge>
              )}
            </div>

            {/* Bottom-left text overlay */}
            <div className="absolute bottom-0 left-0 right-0 p-6 text-white z-10">
              <div className="text-xs font-semibold uppercase tracking-widest opacity-85 mb-2">
                {ticket.event?.venueName ? "Live event" : "Event"}
              </div>
              <h1 className="text-3xl sm:text-4xl font-semibold tracking-tight leading-tight mb-2">
                {ticket.event?.title || ticket.title || "Event"}
              </h1>
              <div className="flex items-center gap-2 text-sm opacity-95">
                {ticket.event?.venueName && (
                  <>
                    <MapPin className="w-3.5 h-3.5" />
                    <span>{ticket.event.venueName}</span>
                  </>
                )}
                {ticket.event?.startsAt && (
                  <>
                    {ticket.event.venueName && <span>·</span>}
                    <span>
                      {new Date(ticket.event.startsAt).toLocaleDateString("en-US", {
                        month: "short",
                        day: "numeric",
                      })}
                    </span>
                  </>
                )}
              </div>
            </div>
          </div>

          {/* Quick facts strip */}
          <QuickFacts ticket={ticket} gaRemaining={null} startingPrice={!!zones || !!offer?.varies} paused={paused} />

          {/* About section */}
          {ticket.event?.description ? (
            <div className="prose prose-sm max-w-none mt-2 text-text leading-relaxed">
              {ticket.event.description}
            </div>
          ) : (
            <p className="text-text leading-relaxed">
              More details coming soon.
            </p>
          )}

          {/* Ticket-content card (for all viewers) */}
          {zones ? (
            <Card>
              <CardHeader>
                <CardTitle>Admission zones</CardTitle>
                <p className="text-sm text-mute">{paused ? "Sales are paused." : "Check live availability when you choose a zone."}</p>
              </CardHeader>
              <CardContent className="grid gap-3">
                {zones.map(zone => (
                  <div key={zone.id} className="flex items-center justify-between gap-3 border-b border-line pb-3">
                    <span className="min-w-0 break-words">{zone.name} · {zone.type === "GA" ? "GA" : "Seated"}</span>
                    <span className="shrink-0 font-mono">{zonePrice(zone)}</span>
                  </div>
                ))}
                <Link href={`/tickets/${ticketId}/seats`} className={buttonVariants()}>Choose a zone</Link>
              </CardContent>
            </Card>
          ) : zoned === null ? (
            <Card>
              <CardHeader>
                <CardTitle className="text-base">Tickets</CardTitle>
                <p className="text-xs text-mute mt-1">The details of this event’s places can’t be shown right now.</p>
              </CardHeader>
              <CardContent>
                <Link
                  href={`/tickets/${ticketId}/seats`}
                  className={cn(buttonVariants({ variant: "default", size: "sm" }), "w-full")}
                >
                  Choose your places
                </Link>
              </CardContent>
            </Card>
          ) : isSeated ? (
            <Card>
              <CardHeader>
                <CardTitle className="text-base">Pick your section</CardTitle>
                <p className="text-xs text-mute mt-1">Tap a section to view available seats and prices.</p>
              </CardHeader>
              <CardContent className="flex flex-col gap-4">
                {/* Placeholder seat map */}
                <div className="bg-subtle border border-line rounded-md h-40 flex items-center justify-center">
                  <span className="text-sm text-mute">Seat map</span>
                </div>
                <Link
                  href={`/tickets/${ticketId}/seats`}
                  className={cn(buttonVariants({ variant: "default", size: "sm" }), "w-full")}
                >
                  View seat map
                </Link>
              </CardContent>
            </Card>
          ) : (
            <Card>
              <CardHeader>
                <CardTitle className="text-base">Ticket type</CardTitle>
              </CardHeader>
              <CardContent>
                {/* Single GA ticket type card */}
                <div
                  className={cn(
                    "p-4 rounded-md border border-l-2 bg-card",
                    "border-line border-l-accent flex flex-col gap-3"
                  )}
                >
                  <div className="flex items-center justify-between">
                    <span className="text-sm font-semibold text-ink">
                      {ticket.ticketType ?? "General Admission"}
                    </span>
                    <span className="text-sm font-semibold font-mono tabular-nums text-ink">
                      {formatPrice(ticket.price) ?? "—"}
                    </span>
                  </div>
                  <div className="flex items-center justify-between">
                    <span
                      className={cn(
                        "text-xs font-mono tabular-nums",
                        availability === "few_left" ? "text-bad" : "text-mute"
                      )}
                    >
                      {availabilityLabel}
                    </span>
                    <Badge tone="accent" className="text-xs">
                      Selected
                    </Badge>
                  </div>
                </div>
              </CardContent>
            </Card>
          )}

          {relatedEvents.length > 0 && (
            <section className="mt-4">
              <div className="mb-3 flex items-center justify-between">
                <h2 className="text-sm font-semibold text-ink">Related events</h2>
                <Link
                  href="/"
                  className={cn(buttonVariants({ variant: "ghost", size: "sm" }), "px-2")}
                >
                  Browse all
                </Link>
              </div>
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-3">
                {relatedEvents.map((item) => {
                  const startsAt = item.event?.startsAt;
                  const date = startsAt
                    ? new Date(startsAt).toLocaleDateString("en-US", {
                        month: "short",
                        day: "numeric",
                      })
                    : "TBA";
                  return (
                    <EventPoster
                      key={item.id}
                      title={item.event?.title || item.title}
                      venue={item.event?.venueName || "Venue TBA"}
                      date={date}
                      priceFromCents={toCents(item.price)}
                      href={`/tickets/${item.id}`}
                    />
                  );
                })}
              </div>
            </section>
          )}
        </div>

        {/* Right column — sticky purchase panel */}
        <div className="flex flex-col gap-3">
          <SaveEventButton eventId={ticketId} />
          <PurchasePanel
            ticket={ticket}
            isSeated={isSeated}
            zoned={zoned}
            paused={paused}
            gaMaxQuantity={gaMaxQuantity}
            purchaseGate={purchaseGate}
          />
        </div>
      </div>
    </div>
  );
}
