/**
 * The order page while one of the lookups behind it fails. Only `fetch` is
 * faked, and it answers as the production Router does: a failing subgraph shows
 * up as "Subgraph errors redacted", with no code to tell one failure from another.
 */
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import OrderDetailPage from "@/app/orders/[orderId]/page";

const session = vi.hoisted(() => ({ token: "token" as string | undefined }));
vi.mock("next/headers", () => ({
  cookies: async () => ({
    get: (name: string) => (name === "token" && session.token ? { value: session.token } : undefined),
    toString: () => (session.token ? `token=${session.token}` : ""),
  }),
  headers: async () => new Headers(),
}));
vi.mock("next/navigation", () => ({
  notFound: () => { throw new Error("NEXT_NOT_FOUND"); },
  redirect: (to: string) => { throw new Error(`NEXT_REDIRECT ${to}`); },
  useRouter: () => ({ refresh: vi.fn() }),
}));
vi.mock("@/app/actions/orders", () => ({ cancelOrder: vi.fn(), submitPayment: vi.fn() }));

const ID = "11111111-2222-4333-8444-555555555555";
const ORDER = {
  id: ID, userId: "buyer", status: "CREATED", quantity: 1,
  expiresAt: "2099-01-01T00:00:00Z", createdAt: "2026-01-01T00:00:00Z",
  ticket: { __typename: "Ticket", id: "ticket", title: "Harbour Lights", price: "20.00" },
  seats: [], subtotal: "20.00", serviceFee: null, facilityFee: null, tax: null, total: "20.00",
};
const CARD = {
  __typename: "PaymentMethod", id: "pm", brand: "visa", label: "Visa ending 4242",
  last4: "4242", expMonth: 4, expYear: 2031, isDefault: true,
};

type Reply = (signal?: AbortSignal) => Promise<Response>;
const json = (body: unknown, status = 200): Reply => async () => Response.json(body, { status });
const hang: Reply = signal => new Promise((_, reject) => {
  signal?.addEventListener("abort", () => reject(signal.reason));
});
const timeout: Reply = async () => { throw new DOMException("The operation timed out.", "TimeoutError"); };
const redacted = (...path: string[]) => ({ message: "Subgraph errors redacted", path });

let orderReply: "ok" | Reply;
let cardsReply: "ok" | "none" | "refused" | "anonymous" | Reply;
let restReply: Reply;

const unexpected: Reply = async () => { throw new Error("the page was not expected to ask"); };

/** One GraphQL request, whether or not it asks for the saved cards along with the order. */
async function graphql(body: { operationName?: string; variables?: { withCards?: boolean } }, signal?: AbortSignal) {
  const wantsOrder = body.operationName === "OrderPage";
  const wantsCards = body.operationName === "SavedCards" || (wantsOrder && body.variables?.withCards !== false);
  if (wantsOrder && orderReply !== "ok") return orderReply(signal);

  const data: Record<string, unknown> = wantsOrder ? { order: { __typename: "Order", ...ORDER } } : {};
  const errors = [];
  if (wantsCards) {
    if (typeof cardsReply === "function") return cardsReply(signal);
    data.currentUser = cardsReply === "ok" || cardsReply === "none"
      ? { __typename: "User", id: "buyer", paymentMethods: cardsReply === "ok" ? [CARD] : [] }
      : null;
    if (cardsReply === "refused") errors.push(redacted("currentUser", "paymentMethods"));
  }
  return Response.json({ data, ...(errors.length ? { errors } : {}) });
}

beforeEach(() => {
  session.token = "token";
  orderReply = "ok";
  cardsReply = "ok";
  restReply = unexpected;
  vi.spyOn(console, "error").mockImplementation(() => {});
  vi.stubGlobal("fetch", vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
    const signal = init?.signal ?? undefined;
    if (String(url).endsWith("/graphql")) return graphql(JSON.parse(String(init?.body)), signal);
    expect(String(url)).toMatch(new RegExp(`/api/orders/${ID}$`));
    return restReply(signal);
  }));
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

/** Renders the page, letting its time limits and retry delays pass. */
async function visit(orderId = ID) {
  vi.useFakeTimers();
  const started = Date.now();
  let waited = Infinity;
  const page = OrderDetailPage({ params: Promise.resolve({ orderId }) })
    .then(element => ({ element, error: undefined }), (error: Error) => ({ element: undefined, error }))
    .finally(() => { waited = Date.now() - started; });
  await vi.advanceTimersByTimeAsync(60_000);
  const { element, error } = await page;
  vi.useRealTimers();
  if (error) throw error;
  render(element!);
  return { waited };
}

const NOTICE = /saved cards couldn’t be loaded/i;
const pay = () => screen.queryByRole("button", { name: /pay now/i });

it.each<[string, typeof cardsReply]>([
  ["refuses the lookup", "refused"],
  ["cannot be read at all", json({}, 502)],
  ["never answers", hang],
  ["cannot be tied to the viewer", "anonymous"],
])("shows the order and a new card form when payment %s", async (_, reply) => {
  cardsReply = reply;
  await visit();
  expect(screen.getByText("Harbour Lights")).toBeInTheDocument();
  expect(screen.getByText("Card Details")).toBeInTheDocument();
  expect(pay()).toBeInTheDocument();
  expect(screen.getByText(NOTICE)).toBeInTheDocument();
  expect(screen.queryByText("Use saved card")).not.toBeInTheDocument();
});

it("lists the saved cards without a notice when they load", async () => {
  await visit();
  expect(screen.getByText("Visa ending 4242")).toBeInTheDocument();
  expect(screen.queryByText(NOTICE)).not.toBeInTheDocument();
});

it("shows no notice to a buyer who has no saved card", async () => {
  cardsReply = "none";
  await visit();
  expect(screen.getByText("Card Details")).toBeInTheDocument();
  expect(screen.queryByText(NOTICE)).not.toBeInTheDocument();
});

const failedOrder = json({ data: { order: null }, errors: [redacted("order")] });

it.each([
  ["does not exist", 404],
  ["belongs to someone else", 403],
])("says not found when the order %s", async (_, status) => {
  orderReply = failedOrder;
  restReply = json({ error: { code: "X", message: "X" } }, status);
  await expect(visit()).rejects.toThrow("NEXT_NOT_FOUND");
});

it("says not found when the answer holds no order and no error", async () => {
  orderReply = json({ data: { order: null } });
  await expect(visit()).rejects.toThrow("NEXT_NOT_FOUND");
});

it("says not found for an address that cannot name an order", async () => {
  orderReply = failedOrder;
  await expect(visit("nonsense")).rejects.toThrow("NEXT_NOT_FOUND");
});

it.each<[string, Reply, Reply]>([
  ["order-service fails", failedOrder, json({}, 500)],
  ["both reads time out", timeout, timeout],
  ["neither read answers", failedOrder, hang],
  ["only the GraphQL read fails", failedOrder, json(ORDER)],
])("offers another try, not 'not found', when %s", async (_, viaGraphql, viaRest) => {
  orderReply = viaGraphql;
  restReply = viaRest;
  await visit();
  expect(screen.getByRole("heading", { name: /couldn’t load this order/i })).toBeInTheDocument();
  expect(screen.getByRole("link", { name: /try again/i })).toHaveAttribute("href", `/orders/${ID}`);
  expect(pay()).not.toBeInTheDocument();
});

it("sends a visitor without a sign-in to sign in", async () => {
  session.token = undefined;
  await expect(visit()).rejects.toThrow("NEXT_REDIRECT /auth/signin");
});

it("says not found, as before, when the gateway refuses the sign-in", async () => {
  orderReply = json({ message: "Unauthorized" }, 401);
  await expect(visit()).rejects.toThrow("NEXT_NOT_FOUND");
});

it("does not hold the page more than a second for the saved cards", async () => {
  cardsReply = hang;
  const { waited } = await visit();
  expect(waited).toBeLessThanOrEqual(1_000);
  expect(pay()).toBeInTheDocument();
});
