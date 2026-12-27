import { test, expect, type BrowserContext, type Page } from "@playwright/test";
import { KONG_URL, signupViaApi } from "./_helpers/oauth";
import { PASSWORD, uniqueEmail } from "./_helpers/flows";

// Requires the full stack + queue group, with the client and Kong both armed
// against a seeded, already-open, high-rate event. E2E_TICKET_ID is the queued
// ticket (general admission with stock), the same id as their QUEUE_TICKET_ID. See the run recipe in
// docs/superpowers/plans/2026-06-16-virtual-waiting-room-connector.md (Task 4).
// Skipped unless E2E_QUEUE_ARMED=1 so it never runs in the normal E2E pass.

const ARMED = process.env.E2E_QUEUE_ARMED === "1";
const TICKET = process.env.E2E_TICKET_ID || "any";

test.describe("virtual waiting room", () => {
  test.skip(!ARMED, "set E2E_QUEUE_ARMED=1 with the gate armed + queue stack up");

  test("an un-admitted visitor is redirected to the waiting room", async ({ page }) => {
    // The seeded event is already open, so the page would claim and leave at
    // once; hold it on the waiting page to check the redirect and the render.
    await page.route("**/api/claim**", (r) => r.abort());
    await page.goto(`/tickets/${TICKET}`);
    await expect(page).toHaveURL(/\/wait\?e=/);
    await expect(page.locator("#countdown")).toBeVisible();
  });

  // The pass is bound to an account when redeemed, so an admitted visitor who
  // is not logged in is sent to sign in. The admission token waits in a cookie,
  // not in the sign-in URL (history, logs, Referer), and signing in brings them
  // back to redeem it instead of back to the queue.
  test("an admitted visitor who is not logged in signs in and comes back with a pass", async ({ page, context }) => {
    const email = uniqueEmail("waiting-room");
    const signup = await fetch(`${KONG_URL}/api/users/signup`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ email, password: PASSWORD }),
    });
    expect(signup.status).toBe(201);

    await page.goto(`/tickets/${TICKET}`);
    await page.waitForURL(/\/auth\/signin\?next=/, { timeout: 15000 });
    expect(page.url()).not.toContain("qpass");
    expect((await context.cookies()).some((c) => c.name === "qq_admit")).toBe(true);

    await page.getByLabel("Email").fill(email);
    await page.getByLabel("Password").fill(PASSWORD);
    await page.getByRole("button", { name: /sign in/i }).click();
    await page.waitForURL((u) => u.pathname === `/tickets/${TICKET}` && !u.searchParams.has("qpass"), { timeout: 15000 });
    const cookies = await context.cookies();
    expect(cookies.some((c) => c.name === "qq_pass")).toBe(true);
    expect(cookies.some((c) => c.name === "qq_admit")).toBe(false);
  });

  test("a logged-in admitted visitor reaches the ticket page with a pass bound to them", async ({ page, context, baseURL }) => {
    const { accessToken } = await signupViaApi();
    await context.addCookies([{ name: "token", value: accessToken, url: baseURL! }]);
    // High-rate open event: the waiting page auto-claims within a couple polls
    // and redirects back with the admission token, which is redeemed for a pass.
    await page.goto(`/tickets/${TICKET}`);
    await page.waitForURL((u) => u.pathname.startsWith("/tickets/") && !u.searchParams.has("qpass"), { timeout: 15000 });
    const pass = (await context.cookies()).find((c) => c.name === "qq_pass");
    expect(pass).toBeDefined();
    const claims = (jwt: string, i: number) => JSON.parse(Buffer.from(jwt.split(".")[i], "base64url").toString());
    expect(claims(pass!.value, 0).Sub).toBe(claims(accessToken, 1).sub);
  });

  test("other events, existing passes and the door scanner stay open", async ({ page, context, baseURL }) => {
    const token = await signIn(context, baseURL!);
    const created = await fetch(`${KONG_URL}/api/tickets`, {
      method: "POST",
      headers: { "Content-Type": "application/json", Cookie: `token=${token}` },
      body: JSON.stringify({ title: `Not queued ${Date.now()}`, price: "5.00", quota: 10, maxPerUser: 4 }),
    });
    expect(created.status).toBe(201);
    const { id } = (await created.json()) as { id: string };
    await holdWaitingPage(page);

    for (const path of ["/scan", "/orders", "/settings", `/tickets/${TICKET}/admission`, `/tickets/${id}`]) {
      await page.goto(path);
      expect(new URL(page.url()).pathname, path).not.toBe("/wait");
    }
    // Buying the other event needs no pass, at the page or at the gateway.
    await purchaseButton(page).click();
    await page.waitForURL(/\/orders\/.+/, { timeout: 15000 });
  });

  test("moving to the queued event inside the app also lands in the waiting room", async ({ page, context, baseURL }) => {
    await signIn(context, baseURL!);
    await holdWaitingPage(page);
    await page.goto("/orders");
    await page.waitForLoadState("networkidle");
    await page.evaluate((path) => {
      (window as unknown as { next: { router: { push(p: string): void } } }).next.router.push(path);
    }, `/tickets/${TICKET}`);
    await expect(page).toHaveURL(/\/wait\?e=/);
  });

  test("an admitted buyer can purchase the queued event", async ({ page, context, baseURL }) => {
    await signIn(context, baseURL!);
    await enterThroughQueue(page);
    await purchaseButton(page).click();
    await page.waitForURL(/\/orders\/.+/, { timeout: 15000 });
  });

  // The page redirect alone is not the protection: a server action can be posted
  // to any open page. Replay the real purchase to /scan, with and without a pass.
  test("the queued event cannot be bought without a pass through an open page", async ({ page, context, baseURL }) => {
    const token = await signIn(context, baseURL!);
    await enterThroughQueue(page);
    const pass = (await context.cookies()).find((c) => c.name === "qq_pass")!;
    await page.route(`**/tickets/${TICKET}`, (route) =>
      route.request().headers()["next-action"]
        ? route.continue({ url: `${baseURL}/scan` })
        : route.continue());
    const press = async () => {
      const done = page.waitForResponse((r) => Boolean(r.request().headers()["next-action"]));
      await purchaseButton(page).click();
      await done;
    };
    const orderCount = async () => {
      const res = await fetch(`${KONG_URL}/api/orders`, { headers: { Cookie: `token=${token}` } });
      const body = await res.json();
      return (Array.isArray(body) ? body : body.data).length as number;
    };

    await context.clearCookies({ name: "qq_pass" });
    await press();
    await expect(purchaseButton(page)).toBeEnabled();
    expect(await orderCount()).toBe(0);

    // The same replay with the pass does buy, so the refusal above was the gate.
    await context.addCookies([pass]);
    await page.reload();
    await press();
    await expect.poll(orderCount).toBe(1);
  });
});

async function signIn(context: BrowserContext, url: string): Promise<string> {
  const { accessToken } = await signupViaApi();
  await context.addCookies([{ name: "token", value: accessToken, url }]);
  return accessToken;
}

// Keeps a redirected visitor on the waiting page instead of letting it claim.
const holdWaitingPage = (page: Page) => page.route("**/api/claim**", (r) => r.abort());

const purchaseButton = (page: Page) => page.getByRole("button", { name: /purchase ticket/i });

async function enterThroughQueue(page: Page) {
  await page.goto(`/tickets/${TICKET}`);
  await page.waitForURL((u) => u.pathname === `/tickets/${TICKET}` && !u.searchParams.has("qpass"), { timeout: 15000 });
}
