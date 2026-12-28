// __tests__/pages.test.tsx — Unit tests for async Server Component pages.
//
// Strategy: call the async page function directly and render the returned JSX
// with @testing-library/react. All Next.js runtime APIs and data modules are
// mocked so no network or filesystem access occurs.

import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen } from "@testing-library/react";
import type { TicketPage } from "@/app/actions/tickets";
import type { Ticket } from "@/lib/types";

// ── Next.js shims ──────────────────────────────────────────────────────────────

vi.mock("next/link", () => ({
  default: ({
    href,
    children,
    ...rest
  }: {
    href: string;
    children: React.ReactNode;
    [key: string]: unknown;
  }) => (
    <a href={href} {...rest}>
      {children}
    </a>
  ),
}));

vi.mock("next/navigation", () => ({
  notFound: vi.fn(() => { throw new Error("NEXT_NOT_FOUND"); }),
  redirect: vi.fn(),
  useRouter: vi.fn(() => ({ push: vi.fn() })),
  useSearchParams: vi.fn(() => new URLSearchParams()),
}));

// cookies() returns a store-like object; tests override per-case via cookieStoreMock
const cookieStoreMock = { get: vi.fn() };
vi.mock("next/headers", () => ({
  cookies: vi.fn().mockResolvedValue(cookieStoreMock),
}));

// react.cache is a no-op in tests — just call the wrapped function directly
vi.mock("react", async () => {
  const actual = await vi.importActual<typeof import("react")>("react");
  return { ...actual, cache: <T extends (...args: unknown[]) => unknown>(fn: T) => fn };
});

// ── Data module mocks ──────────────────────────────────────────────────────────

const fetchTicketPageViaGraphQLMock = vi.fn<() => Promise<TicketPage>>();
vi.mock("@/app/actions/tickets", () => ({
  fetchTicketPageViaGraphQL: (...args: unknown[]) => fetchTicketPageViaGraphQLMock(...args as Parameters<typeof fetchTicketPageViaGraphQLMock>),
  updateTicket: vi.fn(),
}));

const executeQueryMock = vi.fn();
const executePublicQueryMock = vi.fn();
vi.mock("@/lib/graphql/execute", () => ({
  executeQuery: (...args: unknown[]) => executeQueryMock(...args),
  executePublicQuery: (...args: unknown[]) => executePublicQueryMock(...args),
}));
// The acting-account lookup has its own tests; here it just reports "no account".
vi.mock("@/lib/organizer-access", () => ({
  resolveActingAccountId: vi.fn(async () => null),
}));
vi.mock("@/lib/graphql/execute-public", () => ({
  executePublicQuery: (...args: unknown[]) => executePublicQueryMock(...args),
}));

const getSettingsDataMock = vi.fn();
const updateProfileActionMock = vi.fn();
const updatePreferencesActionMock = vi.fn();
const updateBillingAddressActionMock = vi.fn();
const revokeSessionActionMock = vi.fn();
vi.mock("@/app/actions/settings", () => ({
  getSettingsData: (...args: unknown[]) => getSettingsDataMock(...args),
  updateProfileAction: (...args: unknown[]) => updateProfileActionMock(...args),
  updatePreferencesAction: (...args: unknown[]) => updatePreferencesActionMock(...args),
  updateBillingAddressAction: (...args: unknown[]) => updateBillingAddressActionMock(...args),
  revokeSessionAction: (...args: unknown[]) => revokeSessionActionMock(...args),
}));

const serverApiMock = vi.fn<() => Promise<unknown>>();
const lookupUserMock = vi.fn();
vi.mock("@/lib/api", () => ({
  serverApi: (...args: unknown[]) => serverApiMock(...args as Parameters<typeof serverApiMock>),
  lookupUser: (...args: unknown[]) =>
    lookupUserMock(...args as Parameters<typeof lookupUserMock>),
  ApiError: class ApiError extends Error {
    constructor(public status: number, message: string) { super(message); }
  },
}));

const fetchPriceTiersMock = vi.fn();
const createPriceTierMock = vi.fn();
vi.mock("@/app/actions/venues", () => ({
  fetchPriceTiers: (...args: unknown[]) =>
    fetchPriceTiersMock(...(args as Parameters<typeof fetchPriceTiersMock>)),
  createPriceTier: (...args: unknown[]) =>
    createPriceTierMock(...(args as Parameters<typeof createPriceTierMock>)),
}));

// ── Component mocks (keep tests focused on page logic, not child UI) ───────────

vi.mock("@/components/ticket-grid", () => ({
  TicketGrid: ({ initialTickets }: { initialTickets: Ticket[] }) => (
    <div data-testid="ticket-grid" data-count={initialTickets.length} />
  ),
}));

vi.mock("@/components/ticket-form", () => ({
  TicketForm: () => <div data-testid="ticket-form" />,
}));

const getConnectedAppsMock = vi.fn();
vi.mock("@/app/settings/connected-apps", () => ({
  getConnectedApps: (...args: unknown[]) => getConnectedAppsMock(...args),
  revokeConnectedAppAction: vi.fn(),
}));

vi.mock("@/components/settings-payment-methods", () => ({
  SettingsPaymentMethods: ({ initialPaymentMethods }: { initialPaymentMethods: Array<{ id: string }> }) => (
    <div data-testid="settings-payment-methods" data-count={initialPaymentMethods.length} />
  ),
}));

vi.mock("@/components/purchase-button", () => ({
  PurchaseButton: ({ ticketId }: { ticketId: string }) => (
    <button data-testid="purchase-button" data-ticket-id={ticketId}>
      Purchase
    </button>
  ),
}));

vi.mock("@/components/seating-plan-canvas", () => ({
  SeatingPlanCanvas: ({ planId }: { planId: string }) => (
    <div data-testid="seating-plan-canvas" data-plan-id={planId} />
  ),
}));

vi.mock("@/components/price-tier-form", () => ({
  PriceTierForm: () => <div data-testid="price-tier-form" />,
}));

vi.mock("@/components/activate-plan-button", () => ({
  ActivatePlanButton: ({ planId }: { planId: string }) => (
    <button data-testid="activate-plan-button" data-plan-id={planId}>
      Activate plan
    </button>
  ),
}));

vi.mock("@/components/deactivate-plan-button", () => ({
  DeactivatePlanButton: ({ planId }: { planId: string }) => (
    <button data-testid="deactivate-plan-button" data-plan-id={planId}>
      Deactivate plan
    </button>
  ),
}));

// PurchasePanel is buyer-only (B4): no isOwner, no token prop.
// The panel always renders the purchase CTA (authentication happens inside PurchaseButton).
vi.mock("@/app/tickets/[ticketId]/_components/purchase-panel", () => ({
  PurchasePanel: (props: {
    ticket: { id: string; price: string };
    isSeated: boolean;
    gaMaxQuantity: number;
    purchaseGate?: { label: string };
  }) => {
    const { ticket, purchaseGate, isSeated } = props;

    // Calculate price in dollars
    const priceCents = Math.round(parseFloat(ticket.price) * 100);
    const priceStr = `$${(priceCents / 100).toFixed(2)}`;

    // Render relevant content for testing
    return (
      <div data-testid="purchase-panel">
        <div>{priceStr}</div>
        {purchaseGate ? (
          <button disabled>{purchaseGate.label}</button>
        ) : isSeated ? (
          <a href={`/tickets/${ticket.id}/seats`}>Continue to seat map</a>
        ) : (
          <button data-testid="purchase-button" data-ticket-id={ticket.id}>
            Purchase
          </button>
        )}
      </div>
    );
  },
}));

vi.mock("@/app/tickets/[ticketId]/_components/quick-facts", () => ({
  QuickFacts: () => <div data-testid="quick-facts" />,
}));

vi.mock("@/app/tickets/[ticketId]/_components/event-countdown", () => ({
  EventCountdown: () => <div data-testid="event-countdown" />,
}));

// lucide-react icons — render as bare spans to avoid SVG parse overhead
vi.mock("@/components/scanner-client", () => ({
  ScannerClient: ({ eventId }: { eventId: string }) => (
    <div data-testid="scanner-client" data-event-id={eventId} />
  ),
}));

vi.mock("@/app/_components/browse-filters", () => ({
  default: () => <div data-testid="browse-filters">Filters</div>,
}));

vi.mock("lucide-react", () => ({
  AlertCircle: () => <span />,
  Ticket: () => <span />,
  ArrowRight: () => <span />,
  QrCode: () => <span />,
  Settings2: () => <span />,
  Users: () => <span />,
  LayoutDashboard: () => <span />,
  Layers: () => <span />,
  Grid3X3: () => <span />,
  Building2: () => <span />,
  Tag: () => <span />,
  Zap: () => <span />,
  Shield: () => <span />,
  Clock: () => <span />,
  CheckCircle2: () => <span />,
  XCircle: () => <span />,
  CircleDot: () => <span />,
  ShoppingBag: () => <span />,
  Globe: () => <span />,
  ArrowLeft: () => <span />,
  CreditCard: () => <span />,
  DollarSign: () => <span />,
  User: () => <span />,
  ShieldCheck: () => <span />,
  MapPin: () => <span />,
  MapPinHouse: () => <span />,
  UserRound: () => <span />,
  X: () => <span />,
  Mail: () => <span />,
  Lock: () => <span />,
  Loader2: () => <span />,
  Search: () => <span />,
  Calendar: () => <span />,
  CalendarDays: () => <span />,
  Clock3: () => <span />,
  Bookmark: () => <span />,
  BookmarkCheck: () => <span />,
}));

// ── Helpers ───────────────────────────────────────────────────────────────────

function makeTicket(overrides: Partial<Ticket> = {}): Ticket {
  return {
    id: "ticket-uuid-1",
    title: "Concert Night",
    price: "49.99",
    userId: "owner-uuid",
    orderId: null,
    version: 1,
    ...overrides,
  };
}

// Shape returned by TicketDetailPublicDocument (no savedByMe — public query).
function makeTicketDetailGraphql(ticket: Ticket) {
  return {
    id: ticket.id,
    title: ticket.title,
    price: parseFloat(ticket.price),
    priceDecimal: ticket.price,
    userId: ticket.userId,
    orderId: ticket.orderId ?? null,
    quota: ticket.quota ?? 1,
    reserved: ticket.reserved ?? 0,
    sold: ticket.sold ?? 0,
    available:
      ticket.available ??
      Math.max((ticket.quota ?? 1) - (ticket.reserved ?? 0) - (ticket.sold ?? 0), 0),
    maxPerUser: ticket.maxPerUser ?? 1,
    ticketType:
      ticket.ticketType === "SEATED_MANUAL" || ticket.ticketType === "SEATED_AUTO"
        ? "SEATED"
        : "GENERAL_ADMISSION",
    seatingPlan: ticket.seatingPlanId ? { id: ticket.seatingPlanId } : null,
  };
}

/** Build a base64url-encoded JWT with the given sub claim. */
function makeJwt(sub: string): string {
  const payload = Buffer.from(JSON.stringify({ sub })).toString("base64url");
  return `header.${payload}.signature`;
}

// ── HomePage ──────────────────────────────────────────────────────────────────

describe("AuthPages", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    cookieStoreMock.get.mockReturnValue(undefined);
  });

  it("renders the sign-in page inside the split auth shell", async () => {
    const { default: SigninPage } = await import("@/app/auth/signin/page");
    render(await SigninPage({ searchParams: Promise.resolve({}) }));

    expect(screen.getByText(/the ticketing platform/i)).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 1, name: /welcome back/i })).toBeInTheDocument();
  });

  it("renders the signup page inside the same auth shell", async () => {
    const { default: SignupPage } = await import("@/app/auth/signup/page");
    render(await SignupPage({ searchParams: Promise.resolve({}) }));

    expect(screen.getByText(/the ticketing platform/i)).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 1, name: /create your account/i })).toBeInTheDocument();
  });
});

describe("OrganizerPage", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("shows the selected organizer account's events, including ones a teammate created", async () => {
    executeQueryMock
      .mockResolvedValueOnce({
        myAccounts: [
          {
            role: "EVENT_MANAGER",
            account: { id: "3f1c6d0e-5b7a-4c1e-9a52-0a1b2c3d4e5f", name: "Acme", contactEmail: null, status: "ACTIVE" },
          },
        ],
      })
      .mockResolvedValueOnce({
        eventsByAccount: {
          edges: [
            {
              node: {
                id: "ticket-uuid-1",
                title: "Concert Night",
                priceDecimal: "49.99",
                sold: 3,
                event: {
                  title: "Phoenix",
                  startsAt: "2099-08-09T20:30:00Z",
                  venueName: "The Greek Theatre",
                },
              },
            },
          ],
        },
      })
      .mockResolvedValueOnce({
        ticket: { id: "ticket-uuid-1", title: "Concert Night", userId: "teammate-uuid", sold: 3 },
        attendancePolicy: { eventId: "ticket-uuid-1", requireQrForEntry: true, allowManualOverride: false },
        attendanceSummary: { eventId: "ticket-uuid-1", totalAdmitted: 7, totalDenied: 2, totalCheckedIn: 7 },
        eventCheckins: [],
      });
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("invitee-uuid") });

    const { default: OrganizerPage } = await import("@/app/organizer/page");
    render(await OrganizerPage());

    expect(executeQueryMock.mock.calls[1][1]).toEqual({ accountId: "3f1c6d0e-5b7a-4c1e-9a52-0a1b2c3d4e5f" });
    expect(screen.getByText("$149.97")).toBeInTheDocument();
    expect(screen.getByText("3")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /attendance monitor/i })).toHaveAttribute(
      "href",
      "/organizer/events/ticket-uuid-1/attendance"
    );
    expect(screen.getByRole("link", { name: /open scanner/i })).toHaveAttribute(
      "href",
      "/scan?eventId=ticket-uuid-1"
    );
    expect(screen.getByText(/live activity coming soon/i)).toBeInTheDocument();
  });

  it("offers to create an organizer account to someone who belongs to none", async () => {
    executeQueryMock.mockResolvedValueOnce({ myAccounts: [] });
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("buyer-uuid") });

    const { default: OrganizerPage } = await import("@/app/organizer/page");
    render(await OrganizerPage());

    expect(screen.getByRole("link", { name: /create organizer account/i })).toHaveAttribute(
      "href",
      "/organizer/new-account"
    );
  });
});

describe("SettingsPage", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("buyer-uuid") });
    getConnectedAppsMock.mockResolvedValue({
      apps: [{ clientId: "uuid-1", name: "Claude Code", scopes: ["tickets:read"], lastUsedAt: "2026-10-01T10:00:00Z" }],
    });
    getSettingsDataMock.mockResolvedValue({
      profile: { displayName: "Jamie Stone", locale: "en-US", timezone: "UTC" },
      preferences: { marketingOptIn: true, orderUpdates: true, productUpdates: false },
      billingAddress: {
        line1: "123 Main St",
        line2: undefined,
        city: "San Francisco",
        state: "CA",
        postalCode: "94105",
        country: "US",
      },
      sessions: [
        {
          sessionId: "session-1",
          createdAt: "2026-05-01T10:00:00Z",
          lastRotatedAt: "2026-05-02T10:00:00Z",
          userAgent: "Chrome",
          ipAddress: "127.0.0.1",
          current: true,
        },
      ],
      paymentMethods: [{ id: "pm-1" }],
      orders: [{ id: "order-1", status: "complete", createdAt: "2026-05-10T10:00:00Z" }],
    });
  });

  it("renders the settings sidebar and hides unsupported reminder toggles", async () => {
    const { default: SettingsPage } = await import("@/app/settings/page");
    render(await SettingsPage({ searchParams: Promise.resolve({}) }));

    expect(screen.getAllByText(/^connected apps$/i)).not.toHaveLength(0);
    expect(screen.getAllByText(/^security & sessions$/i)).not.toHaveLength(0);
    expect(screen.getAllByText(/^payment methods$/i)).not.toHaveLength(0);
    expect(screen.queryByText(/hold timer reminders/i)).not.toBeInTheDocument();
    expect(screen.queryByText(/show reminders the day of/i)).not.toBeInTheDocument();
  });
});

describe("SettingsPage connected apps (L-2)", () => {
  it("L-2: lists the user's connected apps by name in the Connected apps section", async () => {
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("buyer-uuid") });
    getSettingsDataMock.mockResolvedValue({
      profile: null, preferences: null, billingAddress: null,
      sessions: [], paymentMethods: [], orders: [],
    });
    getConnectedAppsMock.mockResolvedValue({
      apps: [{ clientId: "uuid-1", name: "Claude Code", scopes: ["tickets:read"], lastUsedAt: "2026-10-01T10:00:00Z" }],
    });

    const { default: SettingsPage } = await import("@/app/settings/page");
    render(await SettingsPage({ searchParams: Promise.resolve({}) }));

    expect(screen.getByText("Claude Code")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Revoke access for Claude Code" })).toBeInTheDocument();
  });
});

describe("HomePage", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("renders the search header", async () => {
    fetchTicketPageViaGraphQLMock.mockResolvedValue({ tickets: [], cursor: null, hasMore: false });

    const { default: HomePage } = await import("@/app/page");
    render(await HomePage());

    expect(screen.getByPlaceholderText(/search events/i)).toBeInTheDocument();
  });

  it("renders category filter buttons when tickets exist", async () => {
    const tickets = [makeTicket(), makeTicket({ id: "ticket-uuid-2" })];
    fetchTicketPageViaGraphQLMock.mockResolvedValue({ tickets, cursor: null, hasMore: false });

    const { default: HomePage } = await import("@/app/page");
    render(await HomePage());

    expect(screen.getByRole("link", { name: /concerts/i })).toHaveAttribute("href", "/?category=concert");
  });

  it("shows event count when tickets exist", async () => {
    const tickets = [makeTicket(), makeTicket({ id: "t2" })];
    fetchTicketPageViaGraphQLMock.mockResolvedValue({ tickets, cursor: null, hasMore: false });

    const { default: HomePage } = await import("@/app/page");
    render(await HomePage());

    // The page count includes the featured event.
    expect(screen.getByText(/Events on this page \(2\)/)).toBeInTheDocument();
  });

  it("passes the search param into the server-side TicketFilter", async () => {
    // Search is filtered server-side now: the page forwards `q` as filter.search
    // to fetchTicketPageViaGraphQL rather than filtering the result client-side.
    const tickets = [
      makeTicket({
        id: "ticket-b",
        title: "Laugh Out Loud",
        event: { title: "Laugh Out Loud", startsAt: "2099-08-12T20:30:00Z", venueName: "Club B" },
      }),
    ];
    fetchTicketPageViaGraphQLMock.mockResolvedValue({ tickets, cursor: null, hasMore: false });

    const { default: HomePage } = await import("@/app/page");
    render(await HomePage({ searchParams: Promise.resolve({ q: "laugh" }) }));

    expect(fetchTicketPageViaGraphQLMock).toHaveBeenCalledWith(
      null,
      expect.objectContaining({ search: "laugh" }), { date: null, bands: [] }
    );
    // With a filter active the hero is suppressed and results render in the grid.
    expect(screen.getByRole("heading", { name: /laugh out loud/i })).toBeInTheDocument();
  });

  it("keeps the price band and search while continuing past hidden matches", async () => {
    fetchTicketPageViaGraphQLMock.mockResolvedValue({ tickets: [], cursor: "os:2:b", hasMore: false, unfinished: true });
    const { default: HomePage } = await import("@/app/page");
    const { catalogLinkCursor } = await import("@/lib/catalog-link");
    const params = { q: "show", price: "50-100" };
    render(await HomePage({ searchParams: Promise.resolve({ ...params, after: catalogLinkCursor("os:3:a", params) }) }));
    expect(fetchTicketPageViaGraphQLMock).toHaveBeenCalledWith("os:3:a",
      expect.objectContaining({ search: "show", minPrice: 50, maxPrice: 100 }), { date: null, bands: [[50, 100]] });
    const next = new URLSearchParams({ ...params, after: catalogLinkCursor("os:2:b", params) });
    expect(screen.getByRole("link", { name: /keep looking/i })).toHaveAttribute("href", "/?" + next);
    expect(screen.getByRole("link", { name: /under .50/i })).toHaveAttribute("href", "/?q=show&maxPrice=50");
  });

  it("matches the selected bands without filling gaps or capping the open band", async () => {
    const tickets = ["20.00", "125.00"].map(price => makeTicket({ id: price, title: price, price, event: undefined }));
    fetchTicketPageViaGraphQLMock.mockResolvedValue({ tickets, cursor: null, hasMore: false });
    const { default: HomePage } = await import("@/app/page");
    render(await HomePage({ searchParams: Promise.resolve({ price: "0-25,100+" }) }));
    expect(fetchTicketPageViaGraphQLMock).toHaveBeenCalledWith(null, { availableOnly: true, minPrice: 0 }, { date: null, bands: [[0, 25], [100, null]] });
    expect(screen.getByText("$20.00")).toBeInTheDocument();
    expect(screen.getByText("$125.00")).toBeInTheDocument();
    expect(screen.queryByText("$60.00")).not.toBeInTheDocument();
  });

  it("displays filter section with date, price, category, availability options", async () => {
    const tickets = [makeTicket()];
    fetchTicketPageViaGraphQLMock.mockResolvedValue({ tickets, cursor: null, hasMore: false });

    const { default: HomePage } = await import("@/app/page");
    render(await HomePage());

    // New design includes filter sidebar (visible on desktop)
    expect(screen.getByTestId("browse-filters")).toBeInTheDocument();
  });

  it("falls back gracefully when fetchTicketPageViaGraphQL rejects", async () => {
    fetchTicketPageViaGraphQLMock.mockRejectedValue(new Error("network error"));

    const { default: HomePage } = await import("@/app/page");
    // A failed load is distinct from a successful empty catalog.
    const jsx = await HomePage();
    render(jsx);

    expect(screen.queryByText(/no events available/i)).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: /retry/i })).toHaveAttribute("href", "/");
  });

  // ── spec §11: relevance order reaches the rendered grid ────────────────────

  it("preserves server relevance order in grid when q is set and no explicit sort (spec §11)", async () => {
    // Tickets are returned by the server in relevance order: C → A → B.
    // Their date order would be A → B → C and price order would be B → A → C,
    // so any client re-sort would produce a different sequence — making this
    // assertion discriminating: it fails if shouldClientSort accidentally
    // re-sorts when it should not.
    const ticketC = makeTicket({
      id: "t-c",
      title: "Relevance-First C",
      price: "99.99", // highest price
      event: { title: "Relevance-First C", startsAt: "2099-12-01T20:00:00Z", venueName: "Venue C" },
    });
    const ticketA = makeTicket({
      id: "t-a",
      title: "Relevance-First A",
      price: "59.99",
      event: { title: "Relevance-First A", startsAt: "2099-10-01T20:00:00Z", venueName: "Venue A" },
    });
    const ticketB = makeTicket({
      id: "t-b",
      title: "Relevance-First B",
      price: "19.99", // lowest price
      event: { title: "Relevance-First B", startsAt: "2099-11-01T20:00:00Z", venueName: "Venue B" },
    });

    fetchTicketPageViaGraphQLMock.mockResolvedValue({
      tickets: [ticketC, ticketA, ticketB],
      cursor: null,
      hasMore: false,
    });

    const { default: HomePage } = await import("@/app/page");
    // q present, no sort param → shouldClientSort returns false → server order preserved
    render(await HomePage({ searchParams: Promise.resolve({ q: "relevance" }) }));

    // Filter out the grid-count h3 ("3 events") — only EventPoster titles remain
    const headings = screen
      .getAllByRole("heading", { level: 3 })
      .map((h) => h.textContent ?? "")
      .filter((t) => !/^Events on this page \(\d+\)$/.test(t));
    // With active filter (q set) there is no hero — all three appear in the grid
    expect(headings).toEqual(["Relevance-First C", "Relevance-First A", "Relevance-First B"]);
  });

  it("reorders grid by date when q is set and sort=date (spec §11)", async () => {
    // Server returns in relevance order: C (Dec) → A (Oct) → B (Nov).
    // With sort=date the client must re-sort to Oct → Nov → Dec (A → B → C).
    const ticketC = makeTicket({
      id: "t-c",
      title: "Sort-Date C",
      price: "49.99",
      event: { title: "Sort-Date C", startsAt: "2099-12-01T20:00:00Z", venueName: "Venue C" },
    });
    const ticketA = makeTicket({
      id: "t-a",
      title: "Sort-Date A",
      price: "49.99",
      event: { title: "Sort-Date A", startsAt: "2099-10-01T20:00:00Z", venueName: "Venue A" },
    });
    const ticketB = makeTicket({
      id: "t-b",
      title: "Sort-Date B",
      price: "49.99",
      event: { title: "Sort-Date B", startsAt: "2099-11-01T20:00:00Z", venueName: "Venue B" },
    });

    fetchTicketPageViaGraphQLMock.mockResolvedValue({
      tickets: [ticketC, ticketA, ticketB],
      cursor: null,
      hasMore: false,
    });

    const { default: HomePage } = await import("@/app/page");
    // q present + explicit sort=date → shouldClientSort returns true → sorted by startsAt
    render(await HomePage({ searchParams: Promise.resolve({ q: "sort", sort: "date" }) }));

    const headings = screen
      .getAllByRole("heading", { level: 3 })
      .map((h) => h.textContent ?? "")
      .filter((t) => !/^Events on this page \(\d+\)$/.test(t));
    expect(headings).toEqual(["Sort-Date A", "Sort-Date B", "Sort-Date C"]);
  });

  it("reorders grid by price when q is set and sort=price (spec §11)", async () => {
    // Server returns in relevance order: expensive → mid → cheap.
    // With sort=price the client must re-sort cheapest first.
    const ticketExp = makeTicket({
      id: "t-exp",
      title: "Sort-Price Expensive",
      price: "99.99",
      event: { title: "Sort-Price Expensive", startsAt: "2099-10-01T20:00:00Z", venueName: "Venue" },
    });
    const ticketMid = makeTicket({
      id: "t-mid",
      title: "Sort-Price Mid",
      price: "49.99",
      event: { title: "Sort-Price Mid", startsAt: "2099-10-02T20:00:00Z", venueName: "Venue" },
    });
    const ticketCheap = makeTicket({
      id: "t-cheap",
      title: "Sort-Price Cheap",
      price: "9.99",
      event: { title: "Sort-Price Cheap", startsAt: "2099-10-03T20:00:00Z", venueName: "Venue" },
    });

    fetchTicketPageViaGraphQLMock.mockResolvedValue({
      tickets: [ticketExp, ticketMid, ticketCheap],
      cursor: null,
      hasMore: false,
    });

    const { default: HomePage } = await import("@/app/page");
    // q present + explicit sort=price → shouldClientSort returns true → sorted by price asc
    render(await HomePage({ searchParams: Promise.resolve({ q: "sort", sort: "price" }) }));

    const headings = screen
      .getAllByRole("heading", { level: 3 })
      .map((h) => h.textContent ?? "")
      .filter((t) => !/^Events on this page \(\d+\)$/.test(t));
    expect(headings).toEqual(["Sort-Price Cheap", "Sort-Price Mid", "Sort-Price Expensive"]);
  });
});

// ── OrdersPage ───────────────────────────────────────────────────────────────

describe("OrdersPage", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    executeQueryMock.mockReset();
    serverApiMock.mockReset();
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("buyer-uuid") });
  });

  describe("VenuePlanDetailPage", () => {
    beforeEach(() => {
      vi.clearAllMocks();
      cookieStoreMock.get.mockReturnValue({ value: makeJwt("owner-uuid") });
      fetchPriceTiersMock.mockResolvedValue([]);
      createPriceTierMock.mockResolvedValue({});
    });

    it("renders the modernized venue plan editor shell for draft plans", async () => {
      serverApiMock
        .mockResolvedValueOnce({
          id: "plan-uuid-1",
          name: "Main Hall Layout",
          status: "draft",
          venueId: "venue-uuid-1",
          ticketId: null,
          maxSeatsPerOrder: 6,
          layoutJson: { nodes: [] },
        })
        .mockResolvedValueOnce({
          sections: [
            {
              id: "section-1",
              name: "Front Rows",
              type: "seated",
              rowCount: 5,
              columnCount: 8,
              priceTierId: null,
            },
          ],
        });

      const { default: VenuePlanDetailPage } = await import("@/app/venues/[venueId]/plans/[planId]/page");
      render(
        await VenuePlanDetailPage({
          params: Promise.resolve({ venueId: "venue-uuid-1", planId: "plan-uuid-1" }),
        })
      );

      expect(screen.getByText("Main Hall Layout")).toBeInTheDocument();
      expect(screen.getByTestId("seating-plan-canvas")).toBeInTheDocument();
      expect(screen.getByTestId("activate-plan-button")).toBeInTheDocument();
    });
  });

  it("renders the authenticated order list from GraphQL", async () => {
    executeQueryMock.mockResolvedValueOnce({
      orders: [
        {
          id: "order-uuid-1",
          userId: "buyer-uuid",
          status: "AWAITING_PAYMENT",
          quantity: 2,
          expiresAt: "2026-12-01T20:00:00Z",
          createdAt: "2026-12-01T19:00:00Z",
          ticket: {
            id: "ticket-uuid-1",
            title: "Concert Night",
            price: "49.99",
          },
        },
      ],
    });
    executeQueryMock.mockResolvedValueOnce({
      ticket: {
        event: {
          title: "Concert Night",
          startsAt: "2026-12-10T20:00:00Z",
          venueName: "Greek Theatre",
          venueAddress: null,
        },
        seatingPlan: null,
      },
    });
    executeQueryMock.mockResolvedValueOnce({
      savedEvents: { edges: [], pageInfo: { hasNextPage: false, endCursor: null } },
    });
    serverApiMock.mockRejectedValue(new Error("OrdersPage should not use REST"));

    const { default: OrdersPage } = await import("@/app/orders/page");
    render(await OrdersPage());

    expect(executeQueryMock).toHaveBeenCalledTimes(3);
    expect(serverApiMock).not.toHaveBeenCalledWith("/api/tickets/ticket-uuid-1");
    expect(screen.getByRole("heading", { level: 1, name: /my orders/i })).toBeInTheDocument();
    expect(screen.getByText(/1 order/i)).toBeInTheDocument();
    expect(screen.getByText("Concert Night")).toBeInTheDocument();
    expect(screen.getByText("$99.98")).toBeInTheDocument();
    expect(screen.getByText(/pay now/i)).toBeInTheDocument();
  });
});

describe("OrderDetailPage", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    executeQueryMock.mockReset();
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("buyer-uuid") });
    cookieStoreMock.toString = vi.fn(() => "token=buyer");
  });

  it("redirects expired created orders to the recovery route", async () => {
    executeQueryMock.mockResolvedValue({
      order: {
        id: "order-uuid-1",
        userId: "buyer-uuid",
        status: "CREATED",
        quantity: 2,
        expiresAt: "2020-01-01T00:00:00Z",
        createdAt: "2019-12-31T23:50:00Z",
        ticket: {
          id: "ticket-uuid-1",
          title: "Concert Night",
          price: "49.99",
        },
      },
      currentUser: {
        id: "buyer-uuid",
        paymentMethods: [],
      },
    });

    const { redirect } = await import("next/navigation");
    const { default: OrderDetailPage } = await import("@/app/orders/[orderId]/page");
    await OrderDetailPage({ params: Promise.resolve({ orderId: "order-uuid-1" }) });

    expect(redirect).toHaveBeenCalledWith("/checkout/recover?orderId=order-uuid-1");
  });

  it("shows transfer and refund links for completed orders", async () => {
    executeQueryMock.mockResolvedValue({
      order: {
        id: "order-uuid-2",
        userId: "buyer-uuid",
        status: "COMPLETE",
        quantity: 1,
        expiresAt: null,
        createdAt: "2026-01-01T00:00:00Z",
        ticket: {
          id: "ticket-uuid-2",
          title: "Concert Night",
          price: "49.99",
        },
      },
      currentUser: {
        id: "buyer-uuid",
        paymentMethods: [],
      },
    });

    const { default: OrderDetailPage } = await import("@/app/orders/[orderId]/page");
    render(await OrderDetailPage({ params: Promise.resolve({ orderId: "order-uuid-2" }) }));

    const transferLink = screen.getByRole("link", { name: /send to friend/i });
    expect(transferLink).toHaveAttribute("href", "/orders/order-uuid-2/transfer");
    const refundLink = screen.getByRole("link", { name: /request refund/i });
    expect(refundLink).toHaveAttribute("href", "/orders/order-uuid-2/refund");
  });
});

describe("TransferRefundPages", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    executeQueryMock.mockReset();
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("buyer-uuid") });
    cookieStoreMock.toString = vi.fn(() => "token=buyer");
  });

  it("renders transfer page for authenticated users", async () => {
    serverApiMock.mockResolvedValueOnce({
      id: "order-uuid-3",
      userId: "buyer-uuid",
      status: "COMPLETE",
      quantity: 1,
      ticket: { id: "ticket-uuid-3", title: "Concert", price: "49.99" },
    });
    executeQueryMock.mockResolvedValueOnce({
      admissionPasses: {
        issuedCount: 1,
        notHeld: false,
        passes: [
          {
            number: 1,
            seatId: null,
            pass: {
              id: "cred-3",
              ticketId: "ticket-uuid-3",
              orderId: "order-uuid-3",
              eventId: "event-uuid-3",
              status: "ISSUED",
              issuedAt: "2026-01-01T00:00:00Z",
              usedAt: null,
              qrToken: "signed-token",
              transferState: "NONE",
            },
          },
        ],
      },
    });

    const { default: TransferPage } = await import("@/app/orders/[orderId]/transfer/page");
    render(await TransferPage({
      params: Promise.resolve({ orderId: "order-uuid-3" }),
      searchParams: Promise.resolve({}),
    }));

    expect(screen.getByRole("heading", { name: /transfer pass/i })).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: /which pass are you sending/i })).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: /they'll receive/i })).toBeInTheDocument();
    expect(screen.getByLabelText(/their email/i)).toBeInTheDocument();
    expect(screen.getByLabelText(/add a note/i)).toBeInTheDocument();
  });

  it("renders refund page for authenticated users", async () => {
    executeQueryMock
      .mockResolvedValueOnce({
        order: {
          id: "order-uuid-4",
          userId: "buyer-uuid",
          status: "COMPLETE",
          quantity: 1,
          expiresAt: null,
          createdAt: "2026-01-01T00:00:00Z",
          ticket: { id: "ticket-uuid-4", title: "Concert", price: "49.99" },
        },
        currentUser: { id: "buyer-uuid", paymentMethods: [] },
      })
      .mockResolvedValueOnce({
        refundEligibility: {
          orderId: "order-uuid-4",
          eligible: true,
          reason: null,
          refundableAmount: 4999,
          cutoffAt: null,
        },
      });

    const { default: RefundPage } = await import("@/app/orders/[orderId]/refund/page");
    render(await RefundPage({ params: Promise.resolve({ orderId: "order-uuid-4" }) }));

    expect(screen.getByRole("heading", { name: /request refund/i })).toBeInTheDocument();
    expect(screen.getByText(/you're eligible for a full refund/i)).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: /reason for refund/i })).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: /refund summary/i })).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: /can't attend — schedule changed/i })).toBeInTheDocument();
  });
});

// ── TicketDetailPage ──────────────────────────────────────────────────────────

describe("TicketDetailPage", () => {
  // B4: page is a public ISR shell — no cookies() usage, executePublicQuery only.
  beforeEach(() => {
    vi.clearAllMocks();
    executePublicQueryMock.mockReset();
    executeQueryMock.mockReset();
    cookieStoreMock.get.mockReturnValue(undefined);
  });

  const params = Promise.resolve({ ticketId: "ticket-uuid-1" });

  it("uses the lowest available zone price instead of the zero ticket placeholder", async () => {
    const ticket = makeTicket({ price: "0", quota: 0, seatingPlanId: "plan" });
    executePublicQueryMock.mockResolvedValueOnce({ ticket: makeTicketDetailGraphql(ticket) })
      .mockResolvedValueOnce({ seatingPlan: { assignmentMode: "AUTO", status: "ACTIVE", sections: [
        { id: "a", type: "GA", name: "Floor", price: "15", availableSeats: 0 },
        { id: "b", type: "SEATED", name: "Balcony", price: "25", availableSeats: 2 },
      ] } });
    const { default: TicketDetailPage } = await import("@/app/tickets/[ticketId]/page");
    render(await TicketDetailPage({ params }));
    expect(screen.getByTestId("purchase-panel")).toHaveTextContent("$25.00");
    expect(screen.getByText("Floor · GA")).toBeVisible();
    expect(screen.getByRole("link", { name: "Choose a zone" })).toHaveAttribute("href", "/tickets/ticket-uuid-1/seats");
  });

  it("shows ticket title and price", async () => {
    const ticket = makeTicket();
    executePublicQueryMock.mockResolvedValue({ ticket: makeTicketDetailGraphql(ticket) });

    const { default: TicketDetailPage } = await import(
      "@/app/tickets/[ticketId]/page"
    );
    render(await TicketDetailPage({ params }));

    expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent(
      "Concert Night"
    );
    // Price appears in both the info panel and the purchase panel
    expect(screen.getAllByText("$49.99").length).toBeGreaterThanOrEqual(1);
  });

  it("renders related events row when browse data is available", async () => {
    const ticket = makeTicket({ id: "ticket-uuid-1" });
    executePublicQueryMock
      .mockResolvedValueOnce({ ticket: makeTicketDetailGraphql(ticket) })
      .mockResolvedValueOnce({
        ticketsConnection: {
          edges: [
            {
              node: {
                id: "ticket-uuid-2",
                title: "Late Night Set",
                price: 35,
                priceDecimal: "35.75",
                available: 20,
                ticketType: "GA",
                seatingPlan: null,
                event: {
                  title: "Late Night Set",
                  startsAt: "2026-06-10T20:00:00Z",
                  venueName: "Moon Hall",
                },
              },
              cursor: "c1",
            },
            { node: { id: "zones", title: "Floor Show", priceDecimal: "0.00", seatingPlan: { id: "floor" } } },
            { node: { id: "broken", title: "Unreadable", priceDecimal: "0.00", seatingPlan: { id: "bad" } } },
          ],
          pageInfo: { hasNextPage: false, endCursor: null },
        },
      })
      .mockResolvedValueOnce({ seatingPlan: { status: "ACTIVE", sections: [
        { availableSeats: 0, price: "5.00" }, { availableSeats: 2, price: "16.25" },
      ] } })
      .mockRejectedValueOnce(new Error("balances unavailable"));


    const { default: TicketDetailPage } = await import(
      "@/app/tickets/[ticketId]/page"
    );
    render(await TicketDetailPage({ params }));

    expect(screen.getByRole("heading", { name: /related events/i })).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /browse all/i })).toHaveAttribute("href", "/");
    expect(screen.getByRole("link", { name: /floor show/i })).toHaveTextContent("$16.25");
    expect(screen.queryByText("Unreadable")).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: /late night set/i })).toHaveTextContent("$35.75");
    expect(screen.getByRole("link", { name: /late night set/i })).toHaveAttribute(
      "href",
      "/tickets/ticket-uuid-2"
    );
  });

  it("calls notFound() when the GraphQL query returns null", async () => {
    executePublicQueryMock.mockResolvedValue({ ticket: null });

    const { notFound } = await import("next/navigation");
    const { default: TicketDetailPage } = await import(
      "@/app/tickets/[ticketId]/page"
    );

    await expect(TicketDetailPage({ params })).rejects.toThrow("NEXT_NOT_FOUND");
    expect(notFound).toHaveBeenCalled();
  }, 10000);

  it("does not add page-level retries when ticket detail GraphQL fails transiently", async () => {
    executePublicQueryMock.mockRejectedValue(new Error("upstream timeout"));

    const { default: TicketDetailPage } = await import(
      "@/app/tickets/[ticketId]/page"
    );

    await expect(TicketDetailPage({ params })).rejects.toThrow("upstream timeout");
    expect(executePublicQueryMock).toHaveBeenCalledTimes(1);
  });

  it("uses ticket detail GraphQL parity fields without REST fallback", async () => {
    executePublicQueryMock.mockResolvedValue({
      ticket: makeTicketDetailGraphql(
        makeTicket({ userId: "owner-uuid", orderId: "order-1", reserved: 1, sold: 0 })
      ),
    });
    serverApiMock.mockRejectedValue(new Error("REST fallback should not be used"));

    const { default: TicketDetailPage } = await import(
      "@/app/tickets/[ticketId]/page"
    );
    render(await TicketDetailPage({ params }));

    // Owner editing has moved to /organizer — no inline form and no "Manage" link on this page.
    expect(serverApiMock).not.toHaveBeenCalled();
    expect(screen.queryByTestId("ticket-form")).not.toBeInTheDocument();
    expect(screen.queryByRole("link", { name: /manage this event/i })).not.toBeInTheDocument();
    // Purchase panel always rendered (buyer-only shell)
    expect(screen.getByTestId("purchase-panel")).toBeInTheDocument();
  });

  it("does not show inline attendance tools or scanner links on the ticket page", async () => {
    const ticket = makeTicket({ userId: "owner-uuid" });
    executePublicQueryMock.mockResolvedValue({ ticket: makeTicketDetailGraphql(ticket) });

    const { default: TicketDetailPage } = await import(
      "@/app/tickets/[ticketId]/page"
    );
    render(await TicketDetailPage({ params }));

    // Attendance tools and scanner links have moved to the organizer edit route.
    expect(screen.queryByRole("link", { name: /attendance settings/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("link", { name: /open scanner console/i })).not.toBeInTheDocument();
  });

  it("shows PurchaseButton for any viewer on an available ticket", async () => {
    const ticket = makeTicket({ userId: "owner-uuid" });
    executePublicQueryMock.mockResolvedValue({ ticket: makeTicketDetailGraphql(ticket) });

    const { default: TicketDetailPage } = await import(
      "@/app/tickets/[ticketId]/page"
    );
    render(await TicketDetailPage({ params }));

    expect(screen.getByTestId("purchase-button")).toBeInTheDocument();
    expect(
      screen.getByTestId("purchase-button").getAttribute("data-ticket-id")
    ).toBe("ticket-uuid-1");
    expect(screen.queryByRole("link", { name: /view admission pass/i })).not.toBeInTheDocument();
  });

  it("shows Sold Out gate when quota is exhausted", async () => {
    // quota=5, reserved=0, sold=5 → gaRemaining=0 → sold_out
    const ticket = makeTicket({ userId: "owner-uuid", quota: 5, reserved: 0, sold: 5, available: 0 });
    executePublicQueryMock.mockResolvedValue({ ticket: makeTicketDetailGraphql(ticket) });

    const { default: TicketDetailPage } = await import(
      "@/app/tickets/[ticketId]/page"
    );
    render(await TicketDetailPage({ params }));

    expect(screen.getByRole("button", { name: /sold out/i })).toBeDisabled();
  });

  it("never shows a scanner console link on the ticket page (moved to organizer area)", async () => {
    const ticket = makeTicket({ userId: "owner-uuid" });
    executePublicQueryMock.mockResolvedValue({ ticket: makeTicketDetailGraphql(ticket) });

    const { default: TicketDetailPage } = await import(
      "@/app/tickets/[ticketId]/page"
    );
    render(await TicketDetailPage({ params }));

    // Scanner console link has moved to /organizer/events/[id]/edit.
    expect(screen.queryByRole("link", { name: /open scanner console/i })).not.toBeInTheDocument();
  });

  it("never shows a scanner console link regardless of attendance policy", async () => {
    const ticket = makeTicket({ userId: "owner-uuid" });
    executePublicQueryMock.mockResolvedValue({ ticket: makeTicketDetailGraphql(ticket) });

    const { default: TicketDetailPage } = await import(
      "@/app/tickets/[ticketId]/page"
    );
    render(await TicketDetailPage({ params }));

    expect(screen.queryByRole("link", { name: /open scanner console/i })).not.toBeInTheDocument();
  });
});

describe("OrganizerAttendancePage", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    lookupUserMock.mockReset();
    lookupUserMock.mockResolvedValue({ user: { id: "buyer-uuid", email: "buyer@example.com" } });
  });

  it("redirects the legacy ticket attendance route to the organizer route", async () => {
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("owner-uuid") });

    const navigation = await import("next/navigation");
    vi.mocked(navigation.redirect).mockImplementationOnce(() => {
      throw new Error("NEXT_REDIRECT");
    });

    const { default: LegacyAttendancePage } = await import(
      "@/app/tickets/[ticketId]/attendance/page"
    );

    await expect(
      LegacyAttendancePage({ params: Promise.resolve({ ticketId: "ticket-uuid-1" }) })
    ).rejects.toThrow("NEXT_REDIRECT");
    expect(navigation.redirect).toHaveBeenCalledWith("/organizer/events/ticket-uuid-1/attendance");
  });

  it("renders the organizer attendance page with event context and scanner link", async () => {
    executeQueryMock
      .mockResolvedValueOnce({
        ticket: { id: "ticket-uuid-1", title: "Concert Night", userId: "owner-uuid", sold: 0 },
        attendancePolicy: { eventId: "ticket-uuid-1", requireQrForEntry: true, allowManualOverride: false },
        attendanceSummary: { eventId: "ticket-uuid-1", totalAdmitted: 7, totalDenied: 2, totalCheckedIn: 7 },
        eventCheckins: [],
      })
      .mockResolvedValueOnce({
        ticket: {
          id: "ticket-uuid-1",
          title: "Concert Night",
          userId: "owner-uuid",
          sold: 0,
          event: {
            title: "Phoenix",
            startsAt: "2026-08-09T20:30:00Z",
            venueName: "The Greek Theatre",
          },
        },
      });
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("owner-uuid") });

    const { default: OrganizerAttendancePage } = await import(
      "@/app/organizer/events/[id]/attendance/page"
    );
    render(await OrganizerAttendancePage({ params: Promise.resolve({ id: "ticket-uuid-1" }) }));

    expect(screen.getByRole("heading", { level: 1, name: /phoenix/i })).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /open scanner/i })).toHaveAttribute("href", "/scan?eventId=ticket-uuid-1");
    expect(screen.getByText(/7 admitted/i)).toBeInTheDocument();
    expect(screen.getByText(/2 denied/i)).toBeInTheDocument();
  });

  it("calls notFound when a logged-in non-owner opens attendance settings", async () => {
    executeQueryMock
      .mockResolvedValueOnce({
        ticket: { id: "ticket-uuid-1", title: "Concert Night", userId: "owner-uuid", sold: 0 },
        attendancePolicy: { eventId: "ticket-uuid-1", requireQrForEntry: true, allowManualOverride: false },
        attendanceSummary: { eventId: "ticket-uuid-1", totalAdmitted: 0, totalDenied: 0, totalCheckedIn: 0 },
        eventCheckins: [],
      })
      .mockResolvedValueOnce({
        ticket: {
          id: "ticket-uuid-1",
          title: "Concert Night",
          userId: "owner-uuid",
          sold: 0,
          event: { title: "Phoenix", startsAt: "2026-08-09T20:30:00Z", venueName: "The Greek Theatre" },
        },
      });
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("buyer-uuid") });

    const { default: OrganizerAttendancePage } = await import(
      "@/app/organizer/events/[id]/attendance/page"
    );

    await expect(
      OrganizerAttendancePage({ params: Promise.resolve({ id: "ticket-uuid-1" }) })
    ).rejects.toThrow("NEXT_NOT_FOUND");
  });

  it("locks attendance requirement controls after tickets are sold", async () => {
    executeQueryMock
      .mockResolvedValueOnce({
        ticket: { id: "ticket-uuid-1", title: "Concert Night", userId: "owner-uuid", sold: 1 },
        attendancePolicy: { eventId: "ticket-uuid-1", requireQrForEntry: true, allowManualOverride: false },
        attendanceSummary: { eventId: "ticket-uuid-1", totalAdmitted: 0, totalDenied: 0, totalCheckedIn: 0 },
        eventCheckins: [],
      })
      .mockResolvedValueOnce({
        ticket: {
          id: "ticket-uuid-1",
          title: "Concert Night",
          userId: "owner-uuid",
          sold: 1,
          event: { title: "Phoenix", startsAt: "2026-08-09T20:30:00Z", venueName: "The Greek Theatre" },
        },
      });
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("owner-uuid") });

    const { default: OrganizerAttendancePage } = await import(
      "@/app/organizer/events/[id]/attendance/page"
    );
    render(await OrganizerAttendancePage({ params: Promise.resolve({ id: "ticket-uuid-1" }) }));

    expect(screen.getByLabelText(/require qr for entry/i)).toBeDisabled();
    expect(screen.getByRole("button", { name: /save settings/i })).toBeDisabled();
  });
});

describe("AdmissionPage", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("buyer-uuid") });
  });

  it("renders the redesigned pass layout with event context and grouped passes", async () => {
    serverApiMock.mockResolvedValueOnce({
      id: "order-1",
      userId: "buyer-uuid",
      status: "COMPLETE",
      expiresAt: null,
      quantity: 2,
      version: 1,
      createdAt: "2026-07-26T00:00:00Z",
      updatedAt: "2026-07-26T00:00:00Z",
      orderType: "SEATED",
      planId: "plan-1",
      ticket: {
        id: "ticket-uuid-1",
        title: "Phoenix",
        price: "48.00",
      },
      seats: [
        {
          seatId: "seat-1",
          sectionId: "section-1",
          seatLabel: "A-12",
          price: "48.00",
        },
        {
          seatId: "seat-2",
          sectionId: "section-1",
          seatLabel: "A-13",
          price: "48.00",
        },
      ],
    });

    executeQueryMock
      .mockResolvedValueOnce({
        admissionPasses: {
          issuedCount: 2,
          notHeld: false,
          passes: [
          {
            number: 1,
            seatId: "seat-1",
            pass: {
              id: "cred-1",
              ticketId: "ticket-uuid-1",
              orderId: "order-1",
              eventId: "event-uuid-1",
              status: "USED",
              issuedAt: "2026-07-26T00:00:00Z",
              usedAt: "2026-08-09T20:42:00Z",
              qrToken: "signed-token-1",
              transferState: "NONE",
            },
          },
          {
            number: 2,
            seatId: "seat-2",
            pass: {
              id: "cred-2",
              ticketId: "ticket-uuid-1",
              orderId: "order-1",
              eventId: "event-uuid-1",
              status: "ISSUED",
              issuedAt: "2026-07-26T00:00:00Z",
              usedAt: null,
              qrToken: "signed-token-2",
              transferState: "NONE",
            },
          },
          ],
        },
      })
      .mockResolvedValueOnce({
        ticket: {
          id: "ticket-uuid-1",
          title: "Phoenix",
          price: "4800",
          userId: "owner-uuid",
          orderId: "order-1",
          quota: 3000,
          reserved: 0,
          sold: 1200,
          available: 1800,
          maxPerUser: 6,
          ticketType: "SEATED_MANUAL",
          seatingPlan: { id: "plan-1" },
          event: {
            title: "Phoenix",
            description: "Alpha Zulu Tour",
            startsAt: "2026-08-09T20:30:00Z",
            endsAt: "2026-08-09T23:00:00Z",
            imageUrl: null,
            venueName: "The Greek Theatre",
            venueAddress: "Berkeley, CA",
          },
        },
      });

    const { default: AdmissionPage } = await import(
      "@/app/tickets/[ticketId]/admission/page"
    );

    render(await AdmissionPage({
      params: Promise.resolve({ ticketId: "ticket-uuid-1" }),
      searchParams: Promise.resolve({ orderId: "order-1" }),
    }));

    expect(screen.getByRole("heading", { level: 1, name: "Phoenix" })).toBeInTheDocument();
    expect(screen.getAllByText(/the greek theatre/i).length).toBeGreaterThan(0);
    expect(screen.getByText(/you hold 2 passes/i)).toBeInTheDocument();
    expect(screen.getByText("Pass 01 · Seat A-12")).toBeInTheDocument();
    expect(screen.getByText("Pass 02 · Seat A-13")).toBeInTheDocument();
    // The used pass stays listed and the unused one is opened.
    expect(screen.getByRole("link", { name: "Show Pass 02" })).toHaveAttribute("aria-current", "true");
    expect(screen.getByRole("img", { name: /admission qr code/i })).toHaveAttribute("data-qr-token", "signed-token-2");
    // Only the unused pass can be sent, and the link names it.
    expect(screen.getAllByRole("link", { name: /transfer/i })).toHaveLength(1);
    expect(screen.getByRole("link", { name: "Transfer Pass 02" })).toHaveAttribute(
      "href",
      "/orders/order-1/transfer?pass=cred-2"
    );
    expect(screen.queryByText(/qr token payload/i)).not.toBeInTheDocument();
    expect(screen.queryByText(/signed-token/i)).not.toBeInTheDocument();
  });
});

// ── ScanPage ─────────────────────────────────────────────────────────────────

import { TicketDetailDocument, AttendancePolicyDocument } from "@/lib/graphql/generated";

describe("ScanPage", () => {
  const searchParams = Promise.resolve({ eventId: "event-uuid-1" });

  beforeEach(() => {
    vi.clearAllMocks();
    executeQueryMock.mockReset();
  });

  it("renders scanner console when organizer owns the event and policy requires QR", async () => {
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("owner-uuid") });
    executeQueryMock
      .mockResolvedValueOnce({ ticket: { id: "event-uuid-1", userId: "owner-uuid" } })
      .mockResolvedValueOnce({ attendancePolicy: { requireQrForEntry: true } });

    const { default: ScanPage } = await import("@/app/scan/page");
    render(await ScanPage({ searchParams }));

    expect(screen.getByTestId("scanner-client")).toHaveAttribute("data-event-id", "event-uuid-1");

    expect(executeQueryMock).toHaveBeenCalledTimes(2);
    expect(executeQueryMock).toHaveBeenNthCalledWith(
      1,
      TicketDetailDocument,
      { id: "event-uuid-1" },
      expect.objectContaining({}),
    );
    expect(executeQueryMock).toHaveBeenNthCalledWith(
      2,
      AttendancePolicyDocument,
      { eventId: "event-uuid-1" },
      expect.objectContaining({}),
    );
  });

  it("calls notFound when the organizer ownership check fails (different userId)", async () => {
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("buyer-uuid") });
    executeQueryMock
      .mockResolvedValueOnce({ ticket: { id: "event-uuid-1", userId: "owner-uuid" } })
      .mockResolvedValueOnce({ attendancePolicy: { requireQrForEntry: true } });

    const { default: ScanPage } = await import("@/app/scan/page");
    await expect(ScanPage({ searchParams })).rejects.toThrow("NEXT_NOT_FOUND");
  });

  it("calls notFound when QR policy is disabled", async () => {
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("owner-uuid") });
    executeQueryMock
      .mockResolvedValueOnce({ ticket: { id: "event-uuid-1", userId: "owner-uuid" } })
      .mockResolvedValueOnce({ attendancePolicy: { requireQrForEntry: false } });

    const { default: ScanPage } = await import("@/app/scan/page");
    await expect(ScanPage({ searchParams })).rejects.toThrow("NEXT_NOT_FOUND");
  });

  it("calls notFound when no event is found", async () => {
    cookieStoreMock.get.mockReturnValue({ value: makeJwt("owner-uuid") });
    executeQueryMock
      .mockResolvedValueOnce({ ticket: null })
      .mockResolvedValueOnce({ attendancePolicy: null });

    const { default: ScanPage } = await import("@/app/scan/page");
    await expect(ScanPage({ searchParams })).rejects.toThrow("NEXT_NOT_FOUND");
  });
});
