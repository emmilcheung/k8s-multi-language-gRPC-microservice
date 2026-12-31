/**
 * The order actions with the real session helper. Only the edges are faked: the
 * cookie store, the auth service behind fetch, and the GraphQL transport.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

// Set before the helper is loaded: it reads the value once. Without it a token
// is only refreshed after it has expired, and "about to expire" tests nothing.
vi.hoisted(() => {
  process.env.SESSION_REFRESH_SKEW_SECONDS = "30";
});

const jar = new Map<string, string>();
const redirectMock = vi.fn((url: string) => {
  throw Object.assign(new Error("NEXT_REDIRECT"), { url });
});
const createGraphQLClientMock = vi.fn();
const fetchMock = vi.fn();

vi.mock("next/headers", () => ({
  cookies: async () => ({
    get: (name: string) => (jar.has(name) ? { value: jar.get(name)! } : undefined),
    set: (name: string, value: string) => void jar.set(name, value),
    // As Next does in a Server Action: the cookie stays readable, but empty.
    delete: (name: string) => void jar.set(name, ""),
  }),
  headers: async () => new Headers(),
}));
vi.mock("next/cache", () => ({ revalidatePath: vi.fn() }));
vi.mock("next/navigation", () => ({ redirect: (url: string) => redirectMock(url) }));
vi.mock("@/lib/graphql-client", () => ({
  createGraphQLClient: (cookie?: string) => createGraphQLClientMock(cookie),
  toApiError: (error: Error) => error,
}));

import {
  abandonPurchase,
  createAutoAssignSeatedOrder,
  createManualSeatedOrder,
  createOrder,
} from "@/app/actions/orders";

function jwt(secondsFromNow: number): string {
  const exp = Math.floor(Date.now() / 1000) + secondsFromNow;
  return `h.${Buffer.from(JSON.stringify({ exp })).toString("base64url")}.s`;
}

const actions = [
  ["createOrder", "/tickets/t1", () => createOrder("t1", {}, new FormData())],
  [
    "createManualSeatedOrder",
    "/tickets/t1/seats",
    () => {
      const form = new FormData();
      form.set("seatIds", '["s1"]');
      return createManualSeatedOrder("t1", "p1", {}, form);
    },
  ],
  [
    "createAutoAssignSeatedOrder",
    "/tickets/t1/seats",
    () => {
      const form = new FormData();
      form.set("sectionId", "sec1");
      return createAutoAssignSeatedOrder("t1", "p1", {}, form);
    },
  ],
] as const;

const refreshRejected = () => fetchMock.mockResolvedValue(new Response(null, { status: 401 }));
const refreshBroken = () => fetchMock.mockResolvedValue(new Response(null, { status: 503 }));
const refreshUnreachable = () => fetchMock.mockRejectedValue(new Error("ECONNREFUSED"));

describe.each(actions)("%s session", (_name, returnTo, act) => {
  const signIn = `/auth/signin?next=${encodeURIComponent(returnTo)}`;

  beforeEach(() => {
    vi.clearAllMocks();
    jar.clear();
    vi.stubGlobal("fetch", fetchMock);
    createGraphQLClientMock.mockReturnValue({
      mutation: () => ({
        toPromise: async () => ({
          data: { createOrder: { id: "o1" }, createSeatedOrder: { id: "o1" } },
        }),
      }),
    });
  });

  afterEach(() => vi.unstubAllGlobals());

  async function expectSignIn() {
    await expect(act()).rejects.toThrow("NEXT_REDIRECT");
    expect(redirectMock).toHaveBeenCalledWith(signIn);
    expect(createGraphQLClientMock).not.toHaveBeenCalled();
  }

  async function expectOrderSentWith(token: string) {
    await expect(act()).resolves.toEqual({ orderId: "o1" });
    expect(createGraphQLClientMock).toHaveBeenCalledWith(`token=${token}`);
  }

  it("sends a buyer with an expired token and no refresh cookie to sign in", async () => {
    jar.set("token", jwt(-60));
    await expectSignIn();
  });

  it.each([
    ["rejected", refreshRejected],
    ["failing", refreshBroken],
    ["unreachable", refreshUnreachable],
  ])("sends a buyer with an expired token to sign in when refresh is %s", async (_why, arrange) => {
    jar.set("token", jwt(-60));
    jar.set("refreshToken", "r1");
    arrange();
    await expectSignIn();
    expect(fetchMock).toHaveBeenCalled();
  });

  it.each([
    ["rejected", refreshRejected],
    ["failing", refreshBroken],
    ["unreachable", refreshUnreachable],
  ])("orders with a token about to expire when refresh is %s", async (_why, arrange) => {
    const token = jwt(10);
    jar.set("token", token);
    jar.set("refreshToken", "r1");
    arrange();
    await expectOrderSentWith(token);
    expect(fetchMock).toHaveBeenCalled();
  });

  it("orders with the new token after a successful refresh", async () => {
    const fresh = jwt(900);
    jar.set("token", jwt(-60));
    jar.set("refreshToken", "r1");
    fetchMock.mockResolvedValue(
      new Response(null, { headers: { "set-cookie": `token=${fresh}; Path=/; HttpOnly` } }),
    );
    await expectOrderSentWith(fresh);
  });
});

describe("abandonPurchase", () => {
  const mutation = vi.fn();
  const abandon = (buyer: string) => abandonPurchase("t1", false, "key-of-an-earlier-one", buyer);

  beforeEach(() => {
    const exp = Math.floor(Date.now() / 1000) + 600;
    const claims = Buffer.from(JSON.stringify({ exp, sub: "buyer-1" })).toString("base64url");
    jar.set("token", `h.${claims}.s`);
    createGraphQLClientMock.mockReturnValue({ mutation: () => ({ toPromise: mutation }) });
  });

  it.each([
    ["the order the key made", { data: { abandonPurchase: { orderId: "o1" } } }, { orderId: "o1" }],
    ["that no order can be made", { data: { abandonPurchase: { orderId: null } } }, { abandoned: true }],
    ["nothing when the service gives no answer", { error: new Error("timeout") }, {}],
  ])("tells the page %s", async (_case, reply, told) => {
    mutation.mockResolvedValue(reply);

    expect(await abandon("buyer-1")).toEqual(told);
  });

  it("asks nothing for another account's purchase", async () => {
    mutation.mockClear();

    expect(await abandon("buyer-2")).toEqual({ otherBuyer: true });
    expect(mutation).not.toHaveBeenCalled();
  });
});
