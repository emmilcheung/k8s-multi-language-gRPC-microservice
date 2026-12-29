import { ApiError } from "@/lib/api-error";
import { beforeEach, describe, expect, it, vi } from "vitest";

const revalidatePathMock = vi.fn();
const redirectMock = vi.fn();
const authHeadersMock = vi.fn();
const cookiesMock = vi.fn();
const executeQueryMock = vi.fn();
const executeMutationMock = vi.fn();
const serverApiMock = vi.fn();

vi.mock("next/cache", () => ({
  revalidatePath: (...args: unknown[]) => revalidatePathMock(...args),
}));

vi.mock("next/navigation", () => ({
  redirect: (...args: unknown[]) => redirectMock(...args),
}));

vi.mock("next/headers", () => ({
  cookies: () => cookiesMock(),
}));

vi.mock("@/lib/server-utils", () => ({
  base: () => "http://localhost:8080",
  authHeaders: () => authHeadersMock(),
}));

vi.mock("@/lib/graphql/execute", () => ({
  executeQuery: (...args: unknown[]) => executeQueryMock(...args),
  executeMutation: (...args: unknown[]) => executeMutationMock(...args),
}));

vi.mock("@/lib/api", async () => {
  const actual = await vi.importActual<typeof import("@/lib/api")>("@/lib/api");
  return {
    ...actual,
    serverApi: (...args: unknown[]) => serverApiMock(...args),
  };
});

import {
  createTicket,
  fetchTicketPageViaGraphQL,
  replaceInactivePlan,
  updateTicket,
} from "@/app/actions/tickets";

function ticketForm(title: string, price: string, startsAt = "2026-12-01T19:00:00Z"): FormData {
  const fd = new FormData();
  fd.set("title", title);
  fd.set("price", price);
  if (startsAt) fd.set("startsAt", startsAt);
  fd.set("requireQrForEntry", "true");
  return fd;
}

function ticketUpdateForm(title: string, price: string): FormData {
  const fd = ticketForm(title, price, "2026-12-01T19:00");
  fd.set("eventTitle", "Updated Event");
  fd.set("eventDescription", "Updated description");
  fd.set("eventImageUrl", "https://example.com/poster.png");
  fd.set("venueName", "Updated Venue");
  fd.set("venueAddress", "123 Main St");
  fd.set("endsAt", "2026-12-01T21:30");
  return fd;
}

function seatedTicketForm(
  title: string,
  price: string,
  venueId: string,
  ticketType = "SEATED_MANUAL",
  startsAt = "2026-12-01T19:00:00Z"
): FormData {
  const fd = ticketForm(title, price, startsAt);
  fd.set("ticketType", ticketType);
  fd.set("venueId", venueId);
  return fd;
}

describe("ticket server actions", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    authHeadersMock.mockResolvedValue({ "Content-Type": "application/json" });
    cookiesMock.mockResolvedValue({ toString: () => "" });
  });

  it("createTicket validates title", async () => {
    const result = await createTicket({}, ticketForm("  ", "10"));
    expect(result).toEqual({ error: "Title is required." });
  });

  it("createTicket validates positive price", async () => {
    const result = await createTicket({}, ticketForm("Show", "0"));
    expect(result).toEqual({ error: "Price must be a positive number." });
  });

  it.each([["21474836.47", 2147483647], ["21474836.48", null], ["10000000000.00", null]])("sends a price of %s only when the API can take it", async (price, cents) => {
    executeMutationMock.mockRejectedValue(new Error("stop here"));
    const form = ticketForm("Concert", price);
    const error = cents === null ? "Price can be at most $21,474,836.47." : "stop here";
    expect(await createTicket({}, form)).toEqual({ error });
    expect(await updateTicket("ticket-1", {}, form)).toEqual({ error });
    expect(executeMutationMock.mock.calls.map(([, variables]) => variables.input.price)).toEqual(cents === null ? [] : [cents, cents]);
  });

  it("createTicket returns error when GraphQL mutation rejects", async () => {
    executeMutationMock.mockRejectedValueOnce(new Error("Validation failed"));

    const result = await createTicket({}, ticketForm("Concert", "12.50"));
    expect(result).toEqual({ error: "Validation failed" });
  });

  it("createTicket redirects to created ticket on success", async () => {
    executeMutationMock
      .mockResolvedValueOnce({ createTicket: { id: "ticket-1", title: "Concert", price: 1250, priceDecimal: "12.50" } })
      .mockResolvedValueOnce({ updateAttendancePolicy: { eventId: "ticket-1", requireQrForEntry: true, allowManualOverride: false } });

    await createTicket({}, ticketForm("Concert", "12.50"));

    expect(revalidatePathMock).toHaveBeenCalledWith("/");
    expect(revalidatePathMock).toHaveBeenCalledWith("/tickets/ticket-1");
    expect(redirectMock).toHaveBeenCalledWith("/tickets/ticket-1");
  });

  it("createTicket retries attendance settings when event projection is not ready", async () => {
    executeMutationMock
      .mockResolvedValueOnce({ createTicket: { id: "ticket-1", title: "Concert", price: 1250, priceDecimal: "12.50" } })
      .mockRejectedValueOnce(new Error("not found: event not found"))
      .mockResolvedValueOnce({ updateAttendancePolicy: { eventId: "ticket-1", requireQrForEntry: true, allowManualOverride: false } });

    await createTicket({}, ticketForm("Concert", "12.50"));

    expect(executeMutationMock).toHaveBeenCalledTimes(3);
    expect(redirectMock).toHaveBeenCalledWith("/tickets/ticket-1");
  });

  it("createTicket does not block redirect when attendance event stays unavailable", async () => {
    const notFoundErr = new Error("not found: event not found");
    executeMutationMock
      .mockResolvedValueOnce({ createTicket: { id: "ticket-1", title: "Concert", price: 1250, priceDecimal: "12.50" } })
      .mockRejectedValue(notFoundErr);

    await createTicket({}, ticketForm("Concert", "12.50"));

    expect(executeMutationMock).toHaveBeenCalledTimes(9);
    expect(redirectMock).toHaveBeenCalledWith("/tickets/ticket-1");
  });

  it.each(["SEATED_MANUAL", "SEATED_AUTO"])("preserves the seated buyer limit for %s", async mode => {
    const form = seatedTicketForm("Show", "20", "11111111-1111-1111-1111-111111111111", mode);
    form.set("maxSeatsPerOrder", "4");
    executeMutationMock.mockResolvedValueOnce({ createTicket: { id: "t" } })
      .mockResolvedValueOnce({ createSeatingPlan: { id: "p" } })
      .mockResolvedValueOnce({ updateTicket: { id: "t" } })
      .mockResolvedValueOnce({ updateAttendancePolicy: {} });

    await createTicket({}, form);

    expect(executeMutationMock.mock.calls[0][1].input.maxPerUser).toBe(4);
    expect(executeMutationMock.mock.calls[1][1].input.maxSeatsPerOrder).toBe(4);
  });

  it.each(["first", "later", "REST"])("uses decimal prices and live zone minimums on the %s page", async source => {
    const rows = [
      { id: "expensive", price: "50.01", seatingPlanId: "" },
      { id: "plain", price: "25.75", seatingPlanId: "" },
      { id: "high-seated", price: "80.00", seatingPlanId: "seats" },
      { id: "seated", price: "22.50", seatingPlanId: "seats" },
      { id: "floor", price: "25.00", seatingPlanId: "single" },
      { id: "club", price: "0.00", seatingPlanId: "priced" },
    ];
    if (source === "REST") {
      executeQueryMock.mockRejectedValueOnce(new Error("catalog unavailable"));
      serverApiMock.mockResolvedValueOnce(rows);
    } else {
      executeQueryMock.mockResolvedValueOnce({ ticketsConnection: {
        edges: rows.map(({ id, price, seatingPlanId }) => ({ node: {
          id, price: Math.trunc(Number(price)), priceDecimal: price,
          seatingPlan: seatingPlanId ? { id: seatingPlanId } : null,
        } })),
        pageInfo: { endCursor: "100:cursor", hasNextPage: false },
      } });
    }
    executeQueryMock.mockImplementation(async (_, { id }) => ({ seatingPlan: {
      status: "ACTIVE", sections: id === "single" ? [{ availableSeats: 2, price: null }] : [
        { availableSeats: 0, price: "5.00" }, { availableSeats: 3, price: "24.00" },
        { availableSeats: 1, price: "15.50" },
      ],
    } }));
    vi.stubGlobal("fetch", vi.fn(async (url: string) => Response.json(
      url.endsWith("/availability") ? { counts: { available: 2 } } : {
        status: "active", pricingMode: "single", assignmentMode: "auto",
        sections: [{ type: url.endsWith("/seats") ? "seated" : "ga", price: null }],
      }
    )));
    try {
      const after = source === "first" ? null : "200:previous";
      const result = await fetchTicketPageViaGraphQL(after, { maxPrice: 50 });
      expect(result.tickets.map(t => t.price)).toEqual(["25.75", "22.50", "25.00", "15.50"]);
      expect(executeQueryMock.mock.calls[0][1]).toMatchObject({ after: after ?? undefined, filter: { maxPrice: 50 } });
    } finally {
      vi.unstubAllGlobals();
      executeQueryMock.mockReset();
    }
  });

  it.each(["ga", "seated"])("filters %s zones on their live price on later pages", async type => {
    vi.stubGlobal("fetch", vi.fn(async () => Response.json({
      status: "active", pricingMode: "section", assignmentMode: "auto", sections: [{ type, price: "60.00" }],
    })));
    try {
      for (const filter of [{ minPrice: 50, maxPrice: 100 }, { minPrice: 25, maxPrice: 50 }, { maxPrice: 50 }]) {
        executeQueryMock.mockResolvedValueOnce({ ticketsConnection: {
          edges: [{ node: { id: "show", priceDecimal: type === "ga" ? "0.00" : "125.00", seatingPlan: { id: "plan" } } }],
          pageInfo: { endCursor: "100:next", hasNextPage: false },
        } }).mockResolvedValueOnce({ seatingPlan: { status: "ACTIVE", sections: [
          { price: "20.00", availableSeats: 0 }, { price: "60.00", availableSeats: 1 },
        ] } });
        const page = await fetchTicketPageViaGraphQL("200:previous", filter);
        expect(page.tickets.map(t => t.price)).toEqual(filter.minPrice === 50 ? ["60.00"] : []);
        expect(page.cursor).toBe("100:next");
        expect(page.hasMore).toBe(false);
      }
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("preserves the REST search and millisecond cursor for the next price-filtered page", async () => {
    executeQueryMock.mockRejectedValueOnce(new Error("offline"));
    serverApiMock.mockResolvedValueOnce([{ id: "last", price: "20.00", createdAt: "2026-01-01T00:00:00.123Z" }]);
    const page = await fetchTicketPageViaGraphQL(null, { search: "show", minPrice: 50 });
    expect(serverApiMock).toHaveBeenCalledWith(expect.stringContaining("search=show"));
    expect(page.cursor).toBe("1767225600123:last");
    expect(page.tickets).toEqual([]);
  });

  it.each(["GraphQL", "REST"])("keeps events with unreadable plans, availability or balances, without a price, on the %s path", async source => {
    const failures = ["plan", "availability", "balance"].flatMap(read =>
      ["rejected", "json", "shape"].map(failure => read + "-" + failure));
    const rows = [
      ...Array.from({ length: 11 }, (_, i) => ({ id: "healthy-" + i, seatingPlanId: "", price: "20.00" })),
      ...failures.map(id => ({ id, seatingPlanId: id, price: "20.00", createdAt: new Date(100).toISOString() })),
    ];
    if (source === "REST") {
      executeQueryMock.mockRejectedValueOnce(new Error("browse unavailable"));
      serverApiMock.mockResolvedValueOnce(rows);
    } else {
      executeQueryMock.mockResolvedValueOnce({ ticketsConnection: {
        edges: rows.map(row => ({ node: { id: row.id, priceDecimal: row.price,
          seatingPlan: row.seatingPlanId ? { id: row.seatingPlanId } : null } })),
        pageInfo: { endCursor: "100:cursor", hasNextPage: false },
      } });
    }
    const broken = (id: string, malformed: unknown) => {
      if (id.endsWith("rejected")) throw new Error("network unavailable");
      if (id.endsWith("json")) return new Response("{");
      return Response.json(malformed);
    };
    executeQueryMock.mockImplementation(async (_, { id }) => broken(id, {
      seatingPlan: { status: "ACTIVE", sections: [{ availableSeats: "3", price: "wrong" }] },
    }).json());
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const id = url.split("/seating-plans/")[1].split("/")[0];
      if (id.startsWith("plan")) return broken(id, { status: "active", sections: "invalid" });
      if (url.endsWith("/availability")) return broken(id, { counts: { available: "2" } });
      return Response.json({ status: "active", pricingMode: "single", assignmentMode: "auto",
        sections: [{ type: id.startsWith("balance") ? "ga" : "seated", price: null }] });
    }));
    try {
      const result = await fetchTicketPageViaGraphQL("200:previous");
      expect(result.tickets.map(t => [t.id, t.price])).toEqual(
        rows.map(row => [row.id, row.seatingPlanId ? null : "20.00"]));
      expect(result.cursor).toBe(source === "REST" ? "100:balance-shape" : "100:cursor");
      expect(result.hasMore).toBe(false);
      expect(serverApiMock).toHaveBeenCalledTimes(source === "REST" ? 1 : 0);
    } finally {
      vi.unstubAllGlobals();
      executeQueryMock.mockReset();
    }
  });

  it("leaves only the event whose zone balances failed without a price", async () => {
    executeQueryMock.mockResolvedValueOnce({ ticketsConnection: {
      edges: [
        { node: { id: "broken", price: 0, seatingPlan: { id: "plan" } } },
        { node: { id: "visible", price: 12, seatingPlan: null } },
      ],
      pageInfo: { hasNextPage: false, endCursor: "100:next" },
    } }).mockRejectedValueOnce(new Error("Balances unavailable"));
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue({
      ok: true,
      json: async () => ({ status: "active", pricingMode: "section", assignmentMode: "auto", sections: [{ type: "ga", price: null }] }),
    }));
    try {
      const page = await fetchTicketPageViaGraphQL(null);
      expect(page).toMatchObject({ tickets: [{ id: "broken", price: null }, { id: "visible" }], cursor: "100:next", hasMore: false });
      expect(serverApiMock).not.toHaveBeenCalled();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("keeps the GA cap independent of the automatic plan order size", async () => {
    const form = seatedTicketForm("Gig", "12.50", "11111111-1111-1111-1111-111111111111", "SEATED_AUTO");
    form.set("maxPerUser", "3");
    form.set("maxSeatsPerOrder", "8");
    form.set("pricingMode", "section");
    executeMutationMock.mockResolvedValueOnce({ createTicket: { id: "t" } })
      .mockResolvedValueOnce({ createSeatingPlan: { id: "p" } })
      .mockResolvedValueOnce({ updateTicket: { id: "t" } })
      .mockResolvedValueOnce({ updateAttendancePolicy: {} });
    await createTicket({}, form);
    expect(executeMutationMock.mock.calls[0][1]).toMatchObject({ input: { maxPerUser: 3 } });
    expect(executeMutationMock.mock.calls[1][1]).toMatchObject({ input: { maxSeatsPerOrder: 8, pricingMode: "section" } });
  });

  it("createTicket creates and links a seating plan for seated tickets", async () => {
    executeMutationMock
      .mockResolvedValueOnce({ createTicket: { id: "ticket-1", title: "Concert", price: 1250, priceDecimal: "12.50" } })
      .mockResolvedValueOnce({ createSeatingPlan: { id: "plan-1", status: "DRAFT", assignmentMode: "MANUAL" } })
      .mockResolvedValueOnce({ updateTicket: { id: "ticket-1", title: "Concert", price: 1250, priceDecimal: "12.50" } })
      .mockResolvedValueOnce({ updateAttendancePolicy: { eventId: "ticket-1", requireQrForEntry: true, allowManualOverride: false } });

    await createTicket({}, seatedTicketForm("Concert", "12.50", "11111111-1111-1111-1111-111111111111"));

    expect(executeMutationMock.mock.calls[0]?.[1]).toMatchObject({
      input: {
        title: "Concert",
        price: 1250,
        quota: 0,
        ticketType: "SEATED",
        event: { startsAt: "2026-12-01T19:00:00Z" },
      },
    });
    expect(executeMutationMock.mock.calls[1]?.[1]).toMatchObject({
      input: {
        ticketId: "ticket-1",
        venueId: "11111111-1111-1111-1111-111111111111",
        name: "Concert Seating Plan",
        assignmentMode: "MANUAL",
        maxSeatsPerOrder: 10,
      },
    });
    expect(executeMutationMock.mock.calls[2]?.[1]).toEqual({ id: "ticket-1", input: { seatingPlanId: "plan-1" } });
    expect(executeMutationMock.mock.calls[3]?.[1]).toMatchObject({ eventId: "ticket-1", input: { requireQrForEntry: true } });
    expect(revalidatePathMock).toHaveBeenCalledWith("/");
    expect(revalidatePathMock).toHaveBeenCalledWith("/tickets/ticket-1");
    expect(redirectMock).toHaveBeenCalledWith("/tickets/ticket-1");
  });

  it("createTicket allows empty price for deferred (section/seat) pricing", async () => {
    executeMutationMock
      .mockResolvedValueOnce({ createTicket: { id: "ticket-1", title: "Concert", price: 0, priceDecimal: "0.00" } })
      .mockResolvedValueOnce({ createSeatingPlan: { id: "plan-1", status: "DRAFT", assignmentMode: "MANUAL" } })
      .mockResolvedValueOnce({ updateTicket: { id: "ticket-1", title: "Concert", price: 0, priceDecimal: "0.00" } })
      .mockResolvedValueOnce({ updateAttendancePolicy: { eventId: "ticket-1", requireQrForEntry: true, allowManualOverride: false } });

    const fd = seatedTicketForm("Concert", "", "11111111-1111-1111-1111-111111111111");
    fd.set("pricingMode", "section");

    await createTicket({}, fd);

    expect(executeMutationMock.mock.calls[0]?.[1]).toMatchObject({
      input: { title: "Concert", price: 0, ticketType: "SEATED" },
    });
    expect(redirectMock).toHaveBeenCalledWith("/tickets/ticket-1");
  });

  it("createTicket retries seated plan creation when ticket projection is delayed", async () => {
    executeMutationMock
      .mockResolvedValueOnce({ createTicket: { id: "ticket-1", title: "Concert", price: 1250, priceDecimal: "12.50" } })
      .mockRejectedValueOnce(new Error("ticket not found"))
      .mockResolvedValueOnce({ createSeatingPlan: { id: "plan-1", status: "DRAFT", assignmentMode: "MANUAL" } })
      .mockResolvedValueOnce({ updateTicket: { id: "ticket-1", title: "Concert", price: 1250, priceDecimal: "12.50" } })
      .mockResolvedValueOnce({ updateAttendancePolicy: { eventId: "ticket-1", requireQrForEntry: true, allowManualOverride: false } });

    await createTicket({}, seatedTicketForm("Concert", "12.50", "11111111-1111-1111-1111-111111111111"));

    expect(executeMutationMock).toHaveBeenCalledTimes(5);
    expect(redirectMock).toHaveBeenCalledWith("/tickets/ticket-1");
  });

  it("createTicket creates and links a manual seating plan for seated tickets", async () => {
    executeMutationMock
      .mockResolvedValueOnce({ createTicket: { id: "ticket-1", title: "Concert", price: 1250, priceDecimal: "12.50" } })
      .mockResolvedValueOnce({ createSeatingPlan: { id: "plan-1", status: "DRAFT", assignmentMode: "MANUAL" } })
      .mockResolvedValueOnce({ updateTicket: { id: "ticket-1", title: "Concert", price: 1250, priceDecimal: "12.50" } })
      .mockResolvedValueOnce({ updateAttendancePolicy: { eventId: "ticket-1", requireQrForEntry: true, allowManualOverride: false } });

    await createTicket({}, seatedTicketForm("Concert", "12.50", "11111111-1111-1111-1111-111111111111"));

    expect(executeMutationMock.mock.calls[0]?.[1]).toMatchObject({
      input: { title: "Concert", price: 1250, quota: 0, ticketType: "SEATED" },
    });
    expect(executeMutationMock.mock.calls[1]?.[1]).toMatchObject({
      input: {
        ticketId: "ticket-1",
        venueId: "11111111-1111-1111-1111-111111111111",
        name: "Concert Seating Plan",
        assignmentMode: "MANUAL",
      },
    });
    expect(executeMutationMock.mock.calls[2]?.[1]).toEqual({ id: "ticket-1", input: { seatingPlanId: "plan-1" } });
    expect(revalidatePathMock).toHaveBeenCalledWith("/");
    expect(revalidatePathMock).toHaveBeenCalledWith("/tickets/ticket-1");
    expect(redirectMock).toHaveBeenCalledWith("/tickets/ticket-1");
  });

  it("createTicket creates and links an auto-assigned seating plan for seated tickets", async () => {
    executeMutationMock
      .mockResolvedValueOnce({ createTicket: { id: "ticket-2", title: "Concert", price: 1250, priceDecimal: "12.50" } })
      .mockResolvedValueOnce({ createSeatingPlan: { id: "plan-2", status: "DRAFT", assignmentMode: "AUTO" } })
      .mockResolvedValueOnce({ updateTicket: { id: "ticket-2", title: "Concert", price: 1250, priceDecimal: "12.50" } })
      .mockResolvedValueOnce({ updateAttendancePolicy: { eventId: "ticket-2", requireQrForEntry: true, allowManualOverride: false } });

    await createTicket(
      {},
      seatedTicketForm("Concert", "12.50", "11111111-1111-1111-1111-111111111111", "SEATED_AUTO")
    );

    expect(executeMutationMock.mock.calls[0][1].input).not.toHaveProperty("maxPerUser");
    expect(executeMutationMock.mock.calls[0]?.[1]).toMatchObject({
      input: { title: "Concert", price: 1250, quota: 0, ticketType: "SEATED" },
    });
    expect(executeMutationMock.mock.calls[1]?.[1]).toMatchObject({
      input: {
        ticketId: "ticket-2",
        venueId: "11111111-1111-1111-1111-111111111111",
        name: "Concert Seating Plan",
        assignmentMode: "AUTO",
      },
    });
    expect(executeMutationMock.mock.calls[2]?.[1]).toEqual({ id: "ticket-2", input: { seatingPlanId: "plan-2" } });
  });

  it("fetchTicketPageViaGraphQL excludes seated tickets whose plans are not active", async () => {
    executeQueryMock.mockResolvedValue({
      ticketsConnection: {
        edges: [
          {
            node: {
              id: "ga-1",
              title: "GA Ticket",
              price: 25,
              available: 50,
              ticketType: "GENERAL_ADMISSION",
              seatingPlan: null,
            },
          },
          {
            node: {
              id: "seated-draft",
              title: "Draft Seated",
              price: 55,
              available: 50,
              ticketType: "SEATED",
              seatingPlan: { id: "plan-draft" },
            },
          },
          {
            node: {
              id: "seated-active",
              title: "Active Seated",
              price: 65,
              available: 50,
              ticketType: "SEATED",
              seatingPlan: { id: "plan-active" },
            },
          },
        ],
        pageInfo: {
          hasNextPage: false,
          endCursor: null,
        },
      },
    });

    const fetchMock = vi.fn()
      .mockResolvedValueOnce({
        ok: true,
        json: vi.fn().mockResolvedValue({ status: "draft" }),
      })
      .mockResolvedValueOnce({
        ok: true,
        json: vi.fn().mockResolvedValue({ status: "active", pricingMode: "single", assignmentMode: "manual", sections: [{ type: "seated", price: null }] }),
      })
      .mockResolvedValueOnce({
        ok: true,
        json: vi.fn().mockResolvedValue({ counts: { available: 50 } }),
      });
    vi.stubGlobal("fetch", fetchMock);

    const page = await fetchTicketPageViaGraphQL(null);

    expect(page.tickets.map((ticket: { id: string }) => ticket.id)).toEqual(["ga-1", "seated-active"]);
  });

  it("fetchTicketPageViaGraphQL excludes seated tickets with no available seats", async () => {
    executeQueryMock.mockResolvedValue({
      ticketsConnection: {
        edges: [
          {
            node: {
              id: "seated-sold-out",
              title: "Sold Out Seated",
              price: 65,
              available: 1,
              ticketType: "SEATED",
              seatingPlan: { id: "plan-sold-out" },
            },
          },
        ],
        pageInfo: {
          hasNextPage: false,
          endCursor: null,
        },
      },
    });

    const fetchMock = vi.fn()
      .mockResolvedValueOnce({
        ok: true,
        json: vi.fn().mockResolvedValue({ status: "active", pricingMode: "single", assignmentMode: "manual", sections: [{ type: "seated", price: null }] }),
      })
      .mockResolvedValueOnce({
        ok: true,
        json: vi.fn().mockResolvedValue({ counts: { available: 0 } }),
      });
    vi.stubGlobal("fetch", fetchMock);

    const page = await fetchTicketPageViaGraphQL(null);

    expect(page.tickets).toEqual([]);
  });

  it("fetchTicketPageViaGraphQL falls back to public REST list when GraphQL requires auth", async () => {
    executeQueryMock.mockRejectedValueOnce(new Error("UNAUTHENTICATED"));
    serverApiMock.mockResolvedValueOnce([
      {
        id: "rest-1",
        title: "Public Ticket",
        price: "19.00",
        available: 42,
        ticketType: "GA",
        seatingPlanId: "",
        event: {
          title: "Public Event",
          startsAt: "2026-12-01T19:00:00Z",
          venueName: "Main Hall",
        },
      },
    ]);

    const page = await fetchTicketPageViaGraphQL(null);

    expect(serverApiMock).toHaveBeenCalledWith("/api/tickets?limit=21&available=true");
    expect(page.tickets).toHaveLength(1);
    expect(page.tickets[0]?.id).toBe("rest-1");
    expect(page.hasMore).toBe(false);
    expect(page.cursor).toBe("rest-1");
  });

  it("updateTicket sends event metadata via GraphQL and returns a refresh signal on success", async () => {
    executeMutationMock.mockResolvedValueOnce({
      updateTicket: { id: "ticket-2", title: "Updated", price: 2000, priceDecimal: "20.00" },
    });
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue({ ok: true, json: vi.fn().mockResolvedValue({}) })
    );

    const result = await updateTicket("ticket-2", {}, ticketUpdateForm("Updated", "20"));

    expect(executeMutationMock.mock.calls[0]?.[1]).toMatchObject({
      id: "ticket-2",
      input: {
        title: "Updated",
        price: 2000,
        event: {
          startsAt: "2026-12-01T19:00:00Z",
          endsAt: "2026-12-01T21:30:00Z",
          imageUrl: "https://example.com/poster.png",
          venueName: "Updated Venue",
          venueAddress: "123 Main St",
        },
      },
    });
    expect(revalidatePathMock).toHaveBeenCalledWith("/tickets/ticket-2");
    expect(revalidatePathMock).toHaveBeenCalledWith("/");
    expect(result).toEqual({ refreshed: true });
    expect(redirectMock).not.toHaveBeenCalled();
  });

  it("creates a replacement through the guarded endpoint and relinks the ticket", async () => {
    serverApiMock.mockResolvedValueOnce({ id: "plan-new" });
    executeMutationMock.mockResolvedValueOnce({ updateTicket: { id: "ticket-9" } });

    await replaceInactivePlan("ticket-9", "plan-old");

    expect(serverApiMock).toHaveBeenCalledWith("/api/seating-plans/plan-old/replacement", {
      method: "POST", body: JSON.stringify({ ticketId: "ticket-9" }),
    });
    expect(executeMutationMock.mock.calls[0]?.[1]).toEqual({
      id: "ticket-9", input: { seatingPlanId: "plan-new" },
    });
    expect(revalidatePathMock).toHaveBeenCalledWith("/tickets/ticket-9");
    expect(revalidatePathMock).toHaveBeenCalledWith("/tickets/ticket-9/plans/plan-old");
    expect(revalidatePathMock).toHaveBeenCalledWith("/tickets/ticket-9/plans/plan-new");
    expect(redirectMock).toHaveBeenCalledWith("/tickets/ticket-9/plans/plan-new");
  });

  it("retries a failed link from the original paused plan", async () => {
    serverApiMock.mockResolvedValueOnce({ id: "next" }).mockResolvedValueOnce({ id: "next" });
    executeMutationMock.mockRejectedValueOnce(new Error("timeout"))
      .mockResolvedValueOnce({ updateTicket: { id: "ticket" } });

    const result = await replaceInactivePlan("ticket", "source");
    expect(result?.error).toContain("Create Replacement Plan");
    expect(redirectMock).not.toHaveBeenCalled();
    await replaceInactivePlan("ticket", "source");

    expect(serverApiMock.mock.calls.map(([url]) => url)).toEqual([
      "/api/seating-plans/source/replacement", "/api/seating-plans/source/replacement",
    ]);
    expect(executeMutationMock.mock.calls.map(([, variables]) => variables)).toEqual([
      { id: "ticket", input: { seatingPlanId: "next" } },
      { id: "ticket", input: { seatingPlanId: "next" } },
    ]);
    expect(redirectMock).toHaveBeenCalledWith("/tickets/ticket/plans/next");
  });

  it("keeps the existing ticket link when the plan has a hold or order", async () => {
    serverApiMock.mockRejectedValueOnce(new ApiError(409, "Conflict"));
    const result = await replaceInactivePlan("ticket-9", "plan-old");
    expect(result?.error).toMatch(/holds or order history/);
    expect(executeMutationMock).not.toHaveBeenCalled();
    expect(redirectMock).not.toHaveBeenCalled();
  });
});

it("lists automatic GA events at the lowest available price without a seat-map read", async () => {
  cookiesMock.mockResolvedValue({ toString: () => "" });
  executeQueryMock.mockResolvedValueOnce({ ticketsConnection: {
    edges: [{ node: { id: "gig", price: 0, seatingPlan: { id: "p" } } }],
    pageInfo: { hasNextPage: false },
  } }).mockResolvedValueOnce({ seatingPlan: { status: "ACTIVE", sections: [
    { availableSeats: 0, price: "8" }, { availableSeats: 5, price: "24" }, { availableSeats: 2, price: "13.50" },
  ] } });
  const read = vi.fn().mockResolvedValueOnce({ ok: true, json: async () => ({
    status: "active", pricingMode: "section", assignmentMode: "auto", sections: [{ type: "ga", price: null }],
  }) });
  vi.stubGlobal("fetch", read);
  try {
    const result = await fetchTicketPageViaGraphQL(null);
    expect(result.tickets).toMatchObject([{ id: "gig", price: "13.50", available: 7 }]);
    expect(read).toHaveBeenCalledTimes(1);
  } finally {
    vi.unstubAllGlobals();
  }
});
