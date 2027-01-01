"use server";
// app/actions/tickets.ts — Server Actions for ticket mutations and queries.

import { redirect } from "next/navigation";
import { revalidatePath } from "next/cache";
import { cookies } from "next/headers";
import { base } from "@/lib/server-utils";
import { executeQuery, executeMutation } from "@/lib/graphql/execute";
import { ApiError, serverApi } from "@/lib/api";
import {
  TicketsBrowseDocument,
  ZoneBalancesDocument,
  CreateTicketDocument,
  UpdateTicketDocument,
  UpdateSeatingPlanDocument,
  UpdateAttendancePolicyDocument,
  type TicketFilter,
} from "@/lib/graphql/generated";
import { z } from "zod";
import { cursorKind, matchesDate, type BrowseChecks } from "@/lib/catalog-filter";
import { linkedPlanId, listedPlan, listingOffer } from "@/lib/listing-price";
import { toCents } from "@/lib/money";
import { withTimeLimit } from "@/lib/time-limit";
import type { ListedTicket, Ticket } from "@/lib/types";
import { createSeatingPlanForTicket } from "./venues";

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

// ─── Pagination ───────────────────────────────────────────────────────────────

export interface TicketPage {
  tickets: ListedTicket[];
  /** Opaque continuation in the original backend’s sort order. */
  cursor: string | null;
  failed?: boolean;
  /** At least one more event passed every check. */
  hasMore: boolean;
  /** The read limit was reached first; `cursor` resumes after the last row examined. */
  unfinished?: boolean;
  /** A price filter was on and some events were left out because their price could not be read this time. */
  unchecked?: boolean;
}

const PAGE_SIZE = 20;
const MAX_BATCHES = 5;
const FOLLOW_UP_ROWS = 100;
const PLAN_CONCURRENCY = 8;
const MAX_PLAN_CHECKS = 32;
/** One catalog read, including its retries. */
const READ_MS = 6_000;
/** One event's price and availability. */
const LOOKUP_MS = 2_500;
/** All price and availability lookups of one page together. */
const ALL_LOOKUPS_MS = 5_000;
/** No further catalog read starts after this. */
const PAGE_MS = 10_000;

const failedPage: TicketPage = { tickets: [], cursor: null, hasMore: false, failed: true };

const planState = z.object({ status: z.enum(["active", "draft", "inactive"]) });
const seatCounts = z.object({ counts: z.object({ available: z.number().int().nonnegative() }) });
const noSuchPlan = z.object({ error: z.literal("seating plan not found") });

/**
 * Reads a plan resource. Null means venue-service answered that there is no such
 * plan. Any other 404, such as a gateway without a route, says nothing about it.
 */
async function readPlan(path: string, signal: AbortSignal): Promise<unknown> {
  const res = await fetch(`${base()}/api/seating-plans/${path}`, { cache: "no-store", signal });
  if (res.status === 404 && noSuchPlan.safeParse(await res.json()).success) return null;
  if (!res.ok) throw new Error(`Plan read failed: ${res.status}`);
  const body: unknown = await res.json();
  if (body === null) throw new Error("Plan read returned nothing");
  return body;
}

/**
 * The ticket at its live price, or null when it is clearly not for sale.
 * Throws when there is no answer, or none that can be read.
 */
async function availablePlanTicket(ticket: Ticket, planId: string, signal: AbortSignal): Promise<ListedTicket | null> {
  const body = await readPlan(planId, signal);
  if (body === null || planState.parse(body).status !== "active") return null;

  const plan = listedPlan.parse(body);
  if (plan.pricingMode === "section" || plan.sections.some(s => s.type === "ga" || s.price !== null)) {
    const balances = await executeQuery(ZoneBalancesDocument, { id: planId }, { signal });
    const offer = listingOffer(balances.seatingPlan, ticket.price);
    return offer && { ...ticket, ...offer };
  }

  const seats = await readPlan(`${planId}/availability`, signal);
  if (seats === null) return null;
  const { available } = seatCounts.parse(seats).counts;
  const offer = listingOffer({ status: "ACTIVE", sections: [{ availableSeats: available, price: null }] }, ticket.price);
  return offer && { ...ticket, ...offer };
}

/** The stored price and stock may be wrong for this event, so neither is passed on. */
function withoutPrice({ id, title, ticketType, seatingPlanId, event }: Ticket): ListedTicket {
  return {
    id, title, ticketType, seatingPlanId, price: null,
    event: event && { title: event.title, startsAt: event.startsAt, venueName: event.venueName },
  };
}

/**
 * An event that keeps its place in the list. `unread` marks a price that could
 * not be read this time. Without a price and without the mark, the stored price
 * is unusable and asking again gives the same answer.
 */
type Checked = { ticket: ListedTicket; unread?: boolean };

function notRead(ticket: Ticket): Checked {
  return { ticket: withoutPrice(ticket), unread: true };
}

/** `unlinked` marks a reply that does not say whether the event has a seating plan. */
type Batch = { rows: Array<{ ticket: Ticket; cursor: string; unlinked?: boolean }>; end: string | null; more: boolean };

async function graphqlBatch(first: number, after: string | null, filter: TicketFilter | undefined, signal: AbortSignal): Promise<Batch> {
  const cookieHeader = (await cookies()).toString();
  const data = await executeQuery(TicketsBrowseDocument, { first, after: after || undefined, filter }, { cookie: cookieHeader, signal });
  if (!data.ticketsConnection) throw new Error("Missing catalog page");
  const { endCursor, hasNextPage } = data.ticketsConnection.pageInfo;
  const ordering = after ? cursorKind(after, filter?.sort) : null;
  const nextOrdering = endCursor ? cursorKind(endCursor, filter?.sort) : null;
  if ((hasNextPage && !endCursor) ||
      (endCursor && (!nextOrdering || endCursor === after || (ordering && ordering !== nextOrdering)))) {
    throw new Error("Invalid catalog continuation");
  }
  if (filter?.sort && data.ticketsConnection.edges.some(edge =>
    !edge.cursor || !nextOrdering || cursorKind(edge.cursor, filter.sort) !== nextOrdering)) {
    throw new Error("Missing ordered catalog cursor");
  }
  return {
    end: endCursor ?? null,
    more: hasNextPage,
    rows: data.ticketsConnection.edges.map(({ node, cursor }) => {
      let seatingPlanId: string | null = null;
      let unlinked = false;
      try {
        seatingPlanId = linkedPlanId(node);
      } catch {
        unlinked = true;
      }
      return { cursor, unlinked, ticket: {
        id: node.id, title: node.title, price: node.priceDecimal, available: node.available,
        ticketType: node.ticketType, category: node.category, seatingPlanId,
        event: node.event ? { title: node.event.title, startsAt: node.event.startsAt, venueName: node.event.venueName } : undefined,
      } as unknown as Ticket };
    }),
  };
}

function wantedCategories(filter?: TicketFilter): readonly string[] {
  // Both fields together mean either of them, as in the API.
  return [...new Set([...(filter?.category ? [filter.category] : []), ...(filter?.categories ?? [])])];
}

async function restBatch(first: number, after: string | null, filter?: TicketFilter): Promise<Batch> {
  const params = new URLSearchParams({ limit: String(first) });
  if (!filter || filter.availableOnly) params.set("available", "true");
  const categories = wantedCategories(filter);
  if (categories.length) params.set("category", categories.join(","));
  if (after) params.set("after", after);
  if (filter?.search) params.set("search", filter.search);
  if (filter?.sort) params.set("sort", filter.sort.toLowerCase());
  if (filter?.upcomingOnly) params.set("upcoming", "true");
  const tickets = await serverApi<Array<Ticket & { cursor?: string }>>(`/api/tickets?${params.toString()}`);
  // An older ticket-service ignores `category` and does not say what each event
  // is, so its list cannot be filtered at all.
  if (categories.length && tickets.some(ticket => !ticket.category)) throw new Error("REST list has no categories");
  const rows = tickets.map(ticket => ({
    ticket,
    // This route leaves the id out when there is no plan, so only a wrong type is unclear.
    unlinked: ticket.seatingPlanId != null && typeof ticket.seatingPlanId !== "string",
    cursor: filter?.sort ? ticket.cursor ?? "" :
      ticket.createdAt ? `${Date.parse(ticket.createdAt)}:${ticket.id}` : ticket.id,
  }));
  const end = rows.at(-1)?.cursor ?? null;
  const more = rows.length === first;
  const kind = end && cursorKind(end, filter?.sort);
  if (filter?.sort && rows.some(row => !kind || cursorKind(row.cursor, filter.sort) !== kind)) {
    throw new Error("Missing ordered REST cursor");
  }
  if ((more && !kind) || (end && end === after) || (filter?.sort && after && end && cursorKind(after, filter.sort) !== kind)) {
    throw new Error("Invalid REST continuation");
  }
  return { rows, end, more };
}

export async function fetchTicketPageViaGraphQL(after: string | null, filter?: TicketFilter, checks: BrowseChecks = {}): Promise<TicketPage> {
  const unusable: string[] = [];
  const page = await readTicketPage(after, filter, checks, unusable);
  // Retry cannot bring these back, so the page says nothing; the data needs correcting.
  if (unusable.length) {
    console.warn(`[catalog] events left out of a price filter because a stored price is unusable: ${unusable.join(", ")}`);
  }
  return page;
}

/** Adds to `unusable` the events a price filter leaves out for good. */
async function readTicketPage(after: string | null, filter: TicketFilter | undefined, checks: BrowseChecks, unusable: string[]): Promise<TicketPage> {
  const ordering = after ? cursorKind(after, filter?.sort) : null;
  if (after && (!ordering || (ordering !== "mongo" && !filter?.search))) return failedPage;
  const now = new Date();
  // Compares the amount on the card, so a limit never contradicts what is shown.
  const inCents = (limit: number) => Math.round(limit * 1e6) / 1e4;
  const within = (cents: number, low?: number | null, high?: number | null) =>
    (low == null || cents >= inCents(low)) && (high == null || cents <= inCents(high));
  const priced = (cents: number) => within(cents, filter?.minPrice, filter?.maxPrice)
    && (!checks.bands?.length || checks.bands.some(([low, high]) => within(cents, low, high)));

  const priceFiltered = filter?.minPrice != null || filter?.maxPrice != null || Boolean(checks.bands?.length);

  const tickets: ListedTicket[] = [];
  const started = Date.now();
  let unchecked = false;
  let scanned = after;
  const categories = wantedCategories(filter);
  let remainingPlans = MAX_PLAN_CHECKS;
  let lookupsEnd: number | undefined;
  let source: typeof graphqlBatch = graphqlBatch;
  const read = (first: number) => withTimeLimit(READ_MS, signal => source(first, scanned, filter, signal));

  // Once the shared time is up the remaining events are listed without a price
  // instead of adding to an outage.
  const lookupsOver = () => lookupsEnd !== undefined && Date.now() >= lookupsEnd;
  async function lookup(ticket: Ticket, planId: string): Promise<Checked | null> {
    lookupsEnd ??= Date.now() + ALL_LOOKUPS_MS;
    const left = Math.min(LOOKUP_MS, lookupsEnd - Date.now());
    if (left <= 0) return notRead(ticket);
    return withTimeLimit(left, signal => availablePlanTicket(ticket, planId, signal))
      .then(listed => listed && { ticket: listed })
      .catch(() => notRead(ticket));
  }

  // Never advance past an unchecked row. In particular, a run of hidden plans
  // between cards 20 and 21 need not be checked again on the next page.
  function continuation(confirmed: boolean): TicketPage {
    if (!scanned || scanned === after || !cursorKind(scanned, filter?.sort)) return failedPage;
    return { tickets, cursor: scanned, hasMore: confirmed, unfinished: !confirmed, ...(unchecked && { unchecked }) };
  }

  for (let batchNo = 0; batchNo < MAX_BATCHES; batchNo++) {
    const first = batchNo === 0 ? PAGE_SIZE + 1 : FOLLOW_UP_ROWS;
    let batch: Batch;
    try {
      batch = await read(first);
    } catch (error) {
      // Switch sources only before consuming any rows, and never for ranked cursors.
      if (batchNo > 0) return tickets.length && !filter?.sort ? continuation(false) : failedPage;
      if (ordering === "ranked" || ordering === "indexed") return failedPage;
      // A resolver refusal (including a size limit or unavailable venue) is
      // authoritative. Re-running it with a different filter could lose rows.
      // The same holds for several categories: a server that cannot take them
      // gets the load error, not another list.
      if ((filter?.sort || categories.length > 1) && error instanceof ApiError && error.body?.graphQLErrors?.length) return failedPage;
      source = restBatch;
      try {
        batch = await read(first);
      } catch {
        return failedPage;
      }
    }

    for (let i = 0; i < batch.rows.length;) {
      const chunk = batch.rows.slice(i, i + PLAN_CONCURRENCY);
      const pending: Array<Promise<Checked | null> | Checked | null> = [];
      for (const { ticket, unlinked } of chunk) {
        if (!matchesDate(ticket, checks.date, now) ||
            (categories.length && !categories.includes(ticket.category ?? ""))) {
          pending.push(null);
        } else if (unlinked) {
          pending.push(notRead({ ...ticket, seatingPlanId: undefined }));
        } else if (ticket.seatingPlanId) {
          // Only the live price can decide whether a linked plan matches.
          if (!lookupsOver()) {
            if (!remainingPlans) break;
            remainingPlans--;
          }
          pending.push(lookup(ticket, ticket.seatingPlanId));
        } else {
          pending.push({ ticket: toCents(ticket.price) === null ? { ...ticket, price: null } : ticket });
        }
      }
      const checked = await Promise.all(pending);
      for (const result of checked) {
        const row = batch.rows[i];
        const cents = toCents(result?.ticket.price);
        // Without a price nobody can say that the event matches the filter.
        if (result && cents === null && priceFiltered) {
          // A price that did not arrive as text says nothing about the stored one.
          if (result.unread || typeof row.ticket.price !== "string") unchecked = true;
          else unusable.push(result.ticket.id);
        } else if (result && (cents === null || priced(cents))) {
          if (tickets.length === PAGE_SIZE) return continuation(true);
          tickets.push(result.ticket);
        }
        scanned = row.cursor;
        i++;
      }
      if (checked.length < chunk.length) return continuation(false);
    }
    if (!batch.more) return { tickets, cursor: batch.end, hasMore: false, ...(unchecked && { unchecked }) };
    // Ranked search can skip a whole batch of unavailable hits.
    scanned = batch.end;
    if (scanned && cursorKind(scanned, filter?.sort) === "indexed") source = graphqlBatch;
    if (lookupsOver() || Date.now() - started >= PAGE_MS) break;
  }
  return continuation(false);
}

export interface TicketState {
  error?: string;
  refreshed?: true;
}

// ─── Helpers ──────────────────────────────────────────────────────────────────

/** Parse an optional positive integer from a FormData field. Returns undefined if blank. */
function parseOptionalPositiveInt(raw: string | null): number | undefined {
  if (!raw || raw.trim() === "") return undefined;
  const n = parseInt(raw.trim(), 10);
  if (!Number.isFinite(n) || n < 1) return undefined;
  return n;
}

function parseRequireQrForEntry(raw: string | null): boolean {
  if (!raw) return true;
  return raw.toLowerCase() !== "false";
}

async function linkSeatingPlanToTicket(
  ticketId: string,
  seatingPlanId: string
): Promise<string | null> {
  try {
    await executeMutation(UpdateTicketDocument, { id: ticketId, input: { seatingPlanId } });
    return null;
  } catch (err) {
    if (err instanceof ApiError && err.status === 401) redirect("/auth/signin");
    return err instanceof Error ? err.message : "Failed to attach seating plan to ticket.";
  }
}

async function upsertAttendanceSettings(eventId: string, requireQrForEntry: boolean): Promise<string | null> {
  for (let attempt = 1; attempt <= 8; attempt += 1) {
    try {
      await executeMutation(UpdateAttendancePolicyDocument, {
        eventId,
        input: { requireQrForEntry },
      });
      return null;
    } catch (err) {
      const message = err instanceof Error ? err.message : "Failed to save attendance settings.";
      const isNotFound = String(message).toLowerCase().includes("event not found");
      if (!isNotFound) return message;
      if (attempt === 8) break;
      await new Promise((resolve) => setTimeout(resolve, 500));
    }
  }
  return null;
}

// ─── Mutations ────────────────────────────────────────────────────────────────

/** The ticket mutations take cents as a GraphQL Int, 32 bits: lower than the limit in lib/money. */
const MAX_INPUT_CENTS = 2 ** 31 - 1;
const PRICE_TOO_HIGH = "Price can be at most $21,474,836.47.";

/**
 * Phase 3: ticket-first seating plan creation.
 * When creating a seated ticket, this action:
 * 1. Creates the ticket in ticket-service
 * 2. If seated and venueId is provided, creates a seating plan in venue-service with ticketId
 * 3. Updates the ticket with the new seatingPlanId
 */
export async function createTicket(
  _prev: TicketState,
  formData: FormData
): Promise<TicketState> {
  const title = formData.get("title") as string;
  const priceRaw = (formData.get("price") as string)?.trim();
  const priceNum = parseFloat(priceRaw);
  const ticketType = (formData.get("ticketType") as string | null) ?? "";
  const pricingMode = (formData.get("pricingMode") as string | null) ?? "single";
  const requireQrForEntry = parseRequireQrForEntry(formData.get("requireQrForEntry") as string | null);

  // GA-specific
  const quota = parseOptionalPositiveInt(formData.get("quota") as string | null);
  const maxPerUser = parseOptionalPositiveInt(formData.get("maxPerUser") as string | null);

  // Seated-specific (Phase 3: venueId instead of seatingPlanId)
  const venueId = (formData.get("venueId") as string | null) ?? "";
  const maxSeatsPerOrder = parseOptionalPositiveInt(formData.get("maxSeatsPerOrder") as string | null);

  // Section/seat pricing: price is configured in the plan editor, not on the ticket.
  const deferredPricing = pricingMode === "seat" || pricingMode === "section";

  if (!title?.trim()) return { error: "Title is required." };
  if (!deferredPricing) {
    if (!priceRaw || isNaN(priceNum) || priceNum <= 0) return { error: "Price must be a positive number." };
    if (Math.round(priceNum * 100) > MAX_INPUT_CENTS) return { error: PRICE_TOO_HIGH };
  }

  // Event metadata
  let startsAt = (formData.get("startsAt") as string)?.trim() || null;
  let endsAt = (formData.get("endsAt") as string)?.trim() || null;

  // Convert datetime-local format (YYYY-MM-DDTHH:mm) to RFC3339 ISO 8601 (YYYY-MM-DDTHH:mm:ssZ)
  // Go's time.Time JSON unmarshaler expects RFC3339 format
  if (startsAt && /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(startsAt)) {
    startsAt += ':00Z'; // Add :00Z to make RFC3339 format that Go can parse
  }
  if (endsAt && /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(endsAt)) {
    endsAt += ':00Z';
  }
  const eventTitle = (formData.get("eventTitle") as string)?.trim() || null;
  const eventDescription = (formData.get("eventDescription") as string)?.trim() || null;
  const eventImageUrl = (formData.get("eventImageUrl") as string)?.trim() || null;
  const venueName = (formData.get("venueName") as string)?.trim() || null;
  const venueAddress = (formData.get("venueAddress") as string)?.trim() || null;

  if (!startsAt) return { error: "Event start date/time is required." };

  // Validation for GA
  if (ticketType === "GA") {
    if (maxPerUser !== undefined && quota !== undefined && maxPerUser > quota) {
      return { error: "Max per buyer cannot exceed the total capacity." };
    }
  }

  // Validation for Seated (Phase 3: now requires venueId, not seatingPlanId)
  if (ticketType.startsWith("SEATED")) {
    if (!venueId) return { error: "Venue is required for seated tickets." };
    if (!UUID_RE.test(venueId)) return { error: "Venue ID must be a valid UUID." };
  }

  // Create the base ticket (without seatingPlanId initially)
  // Deferred pricing (section/seat): send "0" placeholder — actual prices come from the plan editor.
  const effectivePrice = deferredPricing ? "0" : priceRaw;
  const reqBody: Record<string, unknown> = { title: title.trim(), price: effectivePrice };

  if (ticketType === "GA") {
    if (quota !== undefined) reqBody.quota = quota;
    if (maxPerUser !== undefined) reqBody.maxPerUser = maxPerUser;
  } else if (ticketType.startsWith("SEATED")) {
    // For seated tickets, quota is 0 (managed by venue-service)
    reqBody.quota = 0;
    // Seated-only forms use one value for both limits. Standing forms omit the order size.
    const buyerLimit = maxPerUser ?? maxSeatsPerOrder;
    if (buyerLimit !== undefined) reqBody.maxPerUser = buyerLimit;
  }

  const gqlTicketType = ticketType.startsWith("SEATED") ? "SEATED" : "GENERAL_ADMISSION";
  const priceInCents = Math.round(parseFloat(effectivePrice) * 100);
  const eventInput = {
    startsAt: startsAt!,
    ...(eventTitle && { title: eventTitle }),
    ...(endsAt && { endsAt }),
    ...(eventDescription && { description: eventDescription }),
    ...(eventImageUrl && { imageUrl: eventImageUrl }),
    ...(venueName && { venueName }),
    ...(venueAddress && { venueAddress }),
  };

  let ticket: { id: string; title: string; priceDecimal: string };
  try {
    const result = await executeMutation(CreateTicketDocument, {
      input: {
        title: title.trim(),
        price: priceInCents,
        quota: (reqBody.quota as number | undefined) ?? 0,
        ...(reqBody.maxPerUser !== undefined && { maxPerUser: reqBody.maxPerUser as number }),
        ticketType: gqlTicketType,
        event: eventInput,
      },
    });
    ticket = result.createTicket;
  } catch (err) {
    const msg = err instanceof Error ? err.message : "Failed to create ticket.";
    return { error: msg };
  }

  // Phase 3: If seating plan, create it with ticketId (no separate attach)
  if (ticketType.startsWith("SEATED") && venueId) {
    const planName = `${title.trim()} Seating Plan`;
    const assignmentMode = ticketType === "SEATED_AUTO" ? "auto" : "manual";
    const plan = await createSeatingPlanForTicket(
      ticket.id,
      venueId,
      planName,
      assignmentMode,
      maxSeatsPerOrder,
      deferredPricing ? pricingMode as "section" | "seat" : undefined,
    );

    if (!plan) {
      return { error: "Failed to create seating plan for this ticket." };
    }

    const updateError = await linkSeatingPlanToTicket(ticket.id, plan.id);

    if (updateError) {
      return { error: updateError };
    }
  }

  const attendanceError = await upsertAttendanceSettings(ticket.id, requireQrForEntry);
  if (attendanceError) {
    return { error: attendanceError };
  }

  revalidatePath("/");
  revalidatePath(`/tickets/${ticket.id}`);
  redirect(`/tickets/${ticket.id}`);
}

export async function updateTicket(
  ticketId: string,
  _prev: TicketState,
  formData: FormData
): Promise<TicketState> {
  const title = formData.get("title") as string;
  const priceRaw = (formData.get("price") as string)?.trim();
  const priceNum = parseFloat(priceRaw);
  const pricingMode = (formData.get("pricingMode") as string | null) ?? "single";
  const deferredPricing = pricingMode === "seat" || pricingMode === "section";
  const seatingPlanId = (formData.get("seatingPlanId") as string | null)?.trim() || "";
  const maxSeatsPerOrder = parseOptionalPositiveInt(formData.get("maxSeatsPerOrder") as string | null);
  const quota = parseOptionalPositiveInt(formData.get("quota") as string | null);
  const maxPerUser = parseOptionalPositiveInt(formData.get("maxPerUser") as string | null);
  let startsAt = (formData.get("startsAt") as string)?.trim() || "";
  let endsAt = (formData.get("endsAt") as string)?.trim() || "";
  const eventTitle = (formData.get("eventTitle") as string)?.trim() || "";
  const eventDescription = (formData.get("eventDescription") as string)?.trim() || "";
  const eventImageUrl = (formData.get("eventImageUrl") as string)?.trim() || "";
  const venueName = (formData.get("venueName") as string)?.trim() || "";
  const venueAddress = (formData.get("venueAddress") as string)?.trim() || "";
  const requireQrForEntry = parseRequireQrForEntry(formData.get("requireQrForEntry") as string | null);

  if (!title?.trim()) return { error: "Title is required." };
  if (!deferredPricing && (!priceRaw || isNaN(priceNum) || priceNum <= 0)) {
    return { error: "Price must be a positive number." };
  }
  if (!deferredPricing && Math.round(priceNum * 100) > MAX_INPUT_CENTS) return { error: PRICE_TOO_HIGH };
  if (maxPerUser !== undefined && quota !== undefined && maxPerUser > quota) {
    return { error: "Max per buyer cannot exceed the total capacity." };
  }
  if (!startsAt) return { error: "Event start date/time is required." };

  if (/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(startsAt)) {
    startsAt += ":00Z";
  }
  if (endsAt && /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(endsAt)) {
    endsAt += ":00Z";
  }

  const updateInput = {
    title: title.trim(),
    ...(deferredPricing ? {} : { price: Math.round(priceNum * 100) }),
    ...(quota !== undefined && { quota }),
    ...(maxPerUser !== undefined && { maxPerUser }),
    event: {
      title: eventTitle || undefined,
      description: eventDescription || undefined,
      startsAt,
      imageUrl: eventImageUrl || undefined,
      venueName: venueName || undefined,
      venueAddress: venueAddress || undefined,
      ...(endsAt ? { endsAt } : {}),
    },
  };

  try {
    await executeMutation(UpdateTicketDocument, { id: ticketId, input: updateInput });
  } catch (err) {
    if (err instanceof ApiError && err.status === 401) redirect("/auth/signin");
    const msg = err instanceof Error ? err.message : "Failed to update ticket.";
    return { error: msg };
  }

  // pricingMode and maxSeatsPerOrder live on the SeatingPlan, not the Ticket — route them to the plan.
  const planInput = {
    ...(formData.get("pricingMode") ? { pricingMode } : {}),
    ...(maxSeatsPerOrder !== undefined && { maxSeatsPerOrder }),
  };
  if (seatingPlanId && Object.keys(planInput).length > 0) {
    try {
      await executeMutation(UpdateSeatingPlanDocument, {
        id: seatingPlanId,
        input: planInput,
      });
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) redirect("/auth/signin");
      const msg = err instanceof Error ? err.message : "Failed to update plan settings.";
      return { error: msg };
    }
  }

  const attendanceError = await upsertAttendanceSettings(ticketId, requireQrForEntry);
  if (attendanceError) {
    return { error: attendanceError };
  }

  revalidatePath(`/tickets/${ticketId}`);
  revalidatePath("/");
  return { refreshed: true };
}

export async function replaceInactivePlan(
  ticketId: string,
  currentPlanId: string,
): Promise<TicketState> {
  if (!ticketId || !currentPlanId) {
    return { error: "Ticket and seating plan are required." };
  }

  let replacement: { id: string };
  try {
    replacement = await serverApi<{ id: string }>(
      `/api/seating-plans/${encodeURIComponent(currentPlanId)}/replacement`,
      { method: "POST", body: JSON.stringify({ ticketId }) },
    );
  } catch (err) {
    if (err instanceof ApiError && err.status === 401) redirect("/auth/signin");
    if (err instanceof ApiError && err.status === 409) {
      return { error: "Only a paused plan without holds or order history can be replaced. Edit the current plan instead." };
    }
    return { error: "Could not confirm the replacement. Check your organizer account and retry." };
  }

  // A retry returns the same plan if the attachment or its reply was lost.
  const updateError = await linkSeatingPlanToTicket(ticketId, replacement.id);
  if (updateError) return { error: "Could not attach the replacement. Use Create Replacement Plan again on the original paused plan to finish linking." };

  revalidatePath(`/tickets/${ticketId}`);
  revalidatePath(`/tickets/${ticketId}/plans/${currentPlanId}`);
  revalidatePath(`/tickets/${ticketId}/plans/${replacement.id}`);
  redirect(`/tickets/${ticketId}/plans/${replacement.id}`);
}
