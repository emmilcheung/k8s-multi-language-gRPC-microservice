/**
 * kong-queue-gate.spec.ts: the waiting room covers every way to reserve.
 *
 * When armed, REST order creation (the path agents use) needs a qq_pass just
 * like the GraphQL purchase mutations, and a genuine pass must be admitted
 * rather than crash the gateway. A pass works only for the account it was
 * redeemed by, so one buyer's pass cannot be handed to another. When disarmed,
 * the gate must be inert.
 * The armed block runs only with E2E_KONG_QUEUE_ARMED=1 against a gateway
 * rendered with QUEUE_GATE_ARMED: "true", with E2E_TICKET_ID set to its
 * QUEUE_TICKET_ID (a general-admission ticket with stock, because admitted
 * orders must succeed) and E2E_PLAN_ID to one of its QUEUE_PLAN_IDS (the plan
 * does not have to exist).
 */
import { test, expect } from "@playwright/test";
import { createHmac } from "node:crypto";
import { KONG_URL, signupViaApi } from "./_helpers/oauth";

const ARMED = process.env.E2E_KONG_QUEUE_ARMED === "1";
const SECRET = process.env.E2E_QUEUE_HMAC_SECRET ?? "dev-secret-change-me-32-chars-minimum";
const EVENT = process.env.E2E_QUEUE_EVENT_ID ?? "E2E";

const TICKET = process.env.E2E_TICKET_ID ?? "00000000-0000-4000-8000-00000000000a";
const PLAN = process.env.E2E_PLAN_ID ?? "00000000-0000-4000-8000-00000000000b";
const OTHER = "00000000-0000-4000-8000-0000000000ff";

const subOf = (jwt: string): string =>
  JSON.parse(Buffer.from(jwt.split(".")[1], "base64url").toString()).sub;

// Shaped like the pass queue-service returns from redeem.
function pass(sub: string, secret = SECRET): string {
  const now = Math.floor(Date.now() / 1000);
  const payload = { Eid: EVENT, Mid: "m", Iat: now, Exp: now + 900, Nonce: "n", Sub: sub };
  const b64 = Buffer.from(JSON.stringify(payload)).toString("base64url");
  return `${b64}.${createHmac("sha256", secret).update(b64).digest("base64url")}`;
}

let session: string;
let sub: string;
test.beforeAll(async () => {
  session = (await signupViaApi()).accessToken;
  sub = subOf(session);
});

const createOrder = (qqPass?: string, ticketId = TICKET) =>
  fetch(`${KONG_URL}/api/orders`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Cookie: `token=${session}` + (qqPass ? `; qq_pass=${qqPass}` : ""),
    },
    body: JSON.stringify({ ticketId, quantity: 1 }),
  });

const graphqlOrder = (body: object, token = session, qqPass?: string) =>
  fetch(`${KONG_URL}/graphql`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Cookie: `token=${token}` + (qqPass ? `; qq_pass=${qqPass}` : ""),
    },
    body: JSON.stringify(body),
  });

// The operation is named like the field on purpose: only the call is gated.
const orderDocument = (ticketId: string) => ({
  query: "mutation createOrder($input: CreateOrderInput!) { createOrder(input: $input) { id } }",
  variables: { input: { ticketId, quantity: 1 } },
});

async function expectOrder(send: () => Promise<Response>) {
  // Order-service may not have heard of a new ticket on the first try.
  await expect(async () => {
    const res = await send();
    expect(res.status).toBe(200);
    const body = await res.json();
    expect(body.errors).toBeUndefined();
    expect(body.data.createOrder.id).toEqual(expect.any(String));
  }).toPass({ timeout: 15000 });
}

// The plan does not need to exist: the gate answers before venue-service does.
const seats = (action: "hold" | "release", qqPass?: string, planId = PLAN) =>
  fetch(`${KONG_URL}/api/seating-plans/${planId}/seats/${action}`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Cookie: `token=${session}` + (qqPass ? `; qq_pass=${qqPass}` : ""),
    },
    body: JSON.stringify({ seatIds: ["00000000-0000-0000-0000-000000000001"] }),
  });

test.describe("disarmed gate", () => {
  test.skip(ARMED, "runs against the default (disarmed) gateway");

  test("REST order creation needs no pass", async () => {
    const res = await createOrder();
    expect(res.status).not.toBe(403);
    expect(res.status).toBeLessThan(500);
  });

  test("REST seat holds need no pass", async () => {
    const res = await seats("hold");
    expect(res.status).not.toBe(403);
    expect(res.status).toBeLessThan(500);
  });
});

test.describe("armed gate", () => {
  test.skip(!ARMED, "set E2E_KONG_QUEUE_ARMED=1 against an armed gateway");

  test("REST order creation without a pass is sent to the waiting room", async () => {
    const res = await createOrder();
    expect(res.status).toBe(403);
    expect(await res.json()).toEqual({ message: "waiting room: pass required" });
  });

  test("a forged pass is refused", async () => {
    const res = await createOrder(pass(sub, "not-the-secret-not-the-secret-000"));
    expect(res.status).toBe(403);
    expect(await res.json()).toEqual({ message: "waiting room: invalid pass" });
  });

  test("a genuine pass is admitted instead of crashing the gateway", async () => {
    const buyer = (await signupViaApi()).accessToken;
    const res = await fetch(`${KONG_URL}/api/orders`, {
      method: "POST",
      headers: { "Content-Type": "application/json", Cookie: `token=${buyer}; qq_pass=${pass(subOf(buyer))}` },
      body: JSON.stringify({ ticketId: TICKET, quantity: 1 }),
    });
    expect(res.status).toBe(201);
  });

  test("a pass redeemed by another account is refused", async () => {
    const res = await createOrder(pass(subOf((await signupViaApi()).accessToken)));
    expect(res.status).toBe(403);
    expect(await res.json()).toEqual({ message: "waiting room: pass belongs to another account" });
  });

  test("a GraphQL purchase without a pass is sent to the waiting room", async () => {
    const res = await graphqlOrder(orderDocument(TICKET));
    expect(res.status).toBe(403);
  });

  test("GraphQL purchase with a genuine pass is admitted", async () => {
    const buyer = (await signupViaApi()).accessToken;
    await expectOrder(() => graphqlOrder(orderDocument(TICKET), buyer, pass(subOf(buyer))));
  });

  // A broader venue route matches the hold path too and has no gate; this
  // fails if the gated route stops winning.
  test("a REST seat hold without a pass is sent to the waiting room", async () => {
    const res = await seats("hold");
    expect(res.status).toBe(403);
    expect(await res.json()).toEqual({ message: "waiting room: pass required" });
  });

  test("a REST seat hold with a genuine pass is admitted", async () => {
    const res = await seats("hold", pass(sub));
    expect(res.status).not.toBe(403);
    expect(res.status).toBeLessThan(500);
  });

  // Seats must be returnable after the pass expires.
  test("releasing seats needs no pass", async () => {
    const res = await seats("release");
    expect(res.status).not.toBe(403);
    expect(res.status).toBeLessThan(500);
  });

  test("buying another event needs no pass, over REST or GraphQL", async () => {
    const created = await fetch(`${KONG_URL}/api/tickets`, {
      method: "POST",
      headers: { "Content-Type": "application/json", Cookie: `token=${session}` },
      body: JSON.stringify({ title: `Not queued ${Date.now()}`, price: "5.00", quota: 10, maxPerUser: 4 }),
    });
    expect(created.status).toBe(201);
    const { id } = (await created.json()) as { id: string };

    const buyer = (await signupViaApi()).accessToken;
    await expectOrder(() => graphqlOrder(orderDocument(id), buyer));
    const second = (await signupViaApi()).accessToken;
    const rest = await fetch(`${KONG_URL}/api/orders`, {
      method: "POST",
      headers: { "Content-Type": "application/json", Cookie: `token=${second}` },
      body: JSON.stringify({ ticketId: id, quantity: 1 }),
    });
    expect(rest.status).toBe(201);

    const hold = await seats("hold", undefined, OTHER);
    expect(hold.status).not.toBe(403);
    expect(hold.status).toBeLessThan(500);
  });

  test("REST order reads stay open while armed", async () => {
    const res = await fetch(`${KONG_URL}/api/orders`, { headers: { Cookie: `token=${session}` } });
    expect(res.status).toBe(200);
  });
});
