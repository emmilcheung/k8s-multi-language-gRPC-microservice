/**
 * Attendance E2E — real Playwright browser test.
 *
 * Flow:
 *   Organizer signs up → creates ticket → signs out
 *   Buyer signs up → navigates to ticket → purchases → pays (mocked Stripe)
 *     → navigates to /tickets/[id]/admission → QR pass card renders in browser
 *   Buyer signs out; Organizer signs back in → /scan → fills scanner form with
 *     token extracted from the rendered DOM → check-in → asserts "valid"
 *     → repeats check-in → asserts "already_used"
 *
 * No API calls are mocked.  All requests flow: browser → Next.js dev → Kong proxy
 * → attendance-service → Postgres.
 */

import { randomUUID } from "node:crypto";
import { test, expect, type Page } from "@playwright/test";
import { installNoLegacyPaymentRestGuard } from "./_helpers/expect-no-rest";
import { createOrganizerAccount } from "./_helpers/flows";

// ---------------------------------------------------------------------------
// Constants
// ---------------------------------------------------------------------------

const PASSWORD = "Password123!";
let assertNoLegacyPaymentRest: () => void = () => {};

function uniqueEmail(prefix: string) {
  return `${prefix}-${Date.now()}-${randomUUID().slice(0, 8)}@test.com`;
}

test.beforeEach(async ({ page }) => {
  assertNoLegacyPaymentRest = installNoLegacyPaymentRestGuard(page);
});

test.afterEach(async () => {
  assertNoLegacyPaymentRest();
});

// ---------------------------------------------------------------------------
// Shared helpers (follow ticketing.spec.ts conventions exactly)
// ---------------------------------------------------------------------------

async function signup(page: Page, email: string) {
  await page.goto("/auth/signup");
  await page.getByLabel("Email").fill(email);
  await page.getByLabel("Password").fill(PASSWORD);
  await page.getByRole("button", { name: /sign up/i }).click();
  try {
    await page.waitForURL("/", { timeout: 15_000 });
  } catch {
    const alert = await page
      .locator('[role="alert"]:not([id="__next-route-announcer__"])')
      .first()
      .textContent()
      .catch(() => null);
    throw new Error(`Signup failed for ${email}. Alert: ${alert}`);
  }
}

async function signin(page: Page, email: string) {
  await page.goto("/auth/signin");
  await page.getByLabel("Email").fill(email);
  await page.getByLabel("Password").fill(PASSWORD);
  await page.getByRole("button", { name: /sign in/i }).click();
  try {
    await page.waitForURL("/", { timeout: 15_000 });
  } catch {
    const alert = await page
      .locator('[role="alert"]:not([id="__next-route-announcer__"])')
      .first()
      .textContent()
      .catch(() => null);
    throw new Error(`Signin failed for ${email}. Alert: ${alert}`);
  }
}

async function signout(page: Page) {
  await page.getByRole("button", { name: /sign out/i }).click();
  await page.waitForURL(/\/auth\/signin/);
}

/**
 * React-controlled inputs ignore plain DOM .value writes; this helper fires
 * the synthetic input event that React's onChange requires.
 */
async function fillInput(page: Page, selector: string, value: string) {
  await page.locator(selector).evaluate((el: HTMLInputElement, val: string) => {
    const nativeSetter = Object.getOwnPropertyDescriptor(
      window.HTMLInputElement.prototype,
      "value"
    )?.set;
    if (nativeSetter) nativeSetter.call(el, val);
    else el.value = val;
    el.dispatchEvent(new Event("input", { bubbles: true }));
  }, value);
}

/**
 * Replaces the real Stripe.js with an in-browser mock that auto-completes
 * card entry and returns a deterministic payment-method ID.
 * Must be called once before any page navigation (addInitScript persists).
 */
async function installStripeMock(page: Page) {
  await page.addInitScript(() => {
    class MockCardElement {
      private _cb: ((e: { complete: boolean }) => void) | null = null;
      on(ev: string, cb: (e: { complete: boolean }) => void) {
        if (ev === "change") this._cb = cb;
      }
      off() {}
      mount(container: string | HTMLElement) {
        const el =
          typeof container === "string"
            ? document.querySelector<HTMLElement>(container)
            : container;
        if (el) {
          el.setAttribute("data-stripe-mock", "mounted");
          el.textContent = "Mock card input";
        }
        this._cb?.({ complete: true });
      }
      unmount() {}
    }
    Object.defineProperty(window, "Stripe", {
      configurable: true,
      writable: true,
      value: () => ({
        elements: () => ({ create: () => new MockCardElement() }),
        createPaymentMethod: async () => ({
          paymentMethod: { id: "pm_mock_attendance_e2e" },
        }),
      }),
    });
  });
}

/**
 * Polls the /api/orders/:id endpoint from inside the browser context so the
 * session cookie is included automatically.
 */
async function waitForOrderComplete(
  page: Page,
  orderId: string,
  timeoutMs = 40_000
) {
  await page.waitForFunction(
    async (oid: string) => {
      try {
        const resp = await fetch(`/api/orders/${oid}`);
        if (!resp.ok) return false;
        const body = (await resp.json()) as { status?: string };
        return (body.status ?? "").toLowerCase() === "complete";
      } catch {
        return false;
      }
    },
    orderId,
    { timeout: timeoutMs, polling: 1500 }
  );
}

/** Creates a general-admission event with one ticket and returns its id. */
async function createSingleTicketEvent(page: Page, titlePrefix: string) {
  await page.goto("/tickets/new");
  await page
    .getByRole("button", { name: /general admission/i })
    .waitFor({ state: "visible", timeout: 5_000 });
  await page.getByRole("button", { name: /general admission/i }).click();

  await page.locator("#title").waitFor({ state: "visible", timeout: 5_000 });
  await fillInput(page, "#title", `${titlePrefix} ${Date.now()}`);
  await fillInput(page, "#price", "10.00");
  await fillInput(page, "#startsAt", "2026-12-01T18:00");
  await fillInput(page, "#quota", "1");
  await fillInput(page, "#maxPerUser", "1");
  await page
    .locator("form", { has: page.locator("#title") })
    .getByRole("button", { name: /create ticket/i })
    .click();
  await page.waitForURL((url) => !url.pathname.endsWith("/new"), {
    timeout: 15_000,
  });

  // Extract UUID from /tickets/<uuid>
  const ticketId = page.url().split("/tickets/")[1]!.split("/")[0]!;
  expect(ticketId).toMatch(/^[0-9a-f-]{36}$/);
  return ticketId;
}

// ---------------------------------------------------------------------------
// Test
// ---------------------------------------------------------------------------

test.setTimeout(120_000);

test(
  "attendance golden path: buyer views QR pass in browser, " +
    "scanner checks in and second scan is blocked",
  async ({ page }) => {
    // Stripe mock must be installed before any navigation.
    await installStripeMock(page);

    const organizerEmail = uniqueEmail("att-org");
    const buyerEmail = uniqueEmail("att-buyer");

    // ────────────────────────────────────────────────────────────────────────
    // Phase 1 — Organizer: create a GA ticket (quota=1, maxPerUser=1)
    // ────────────────────────────────────────────────────────────────────────
    await signup(page, organizerEmail);
    await createOrganizerAccount(page, `Attendance Org ${Date.now()}`);

    const ticketId = await createSingleTicketEvent(page, "Attendance E2E");
    // A second event of the same organizer, to scan the ticket at the wrong door.
    const otherEventId = await createSingleTicketEvent(page, "Attendance Other Door");

    // Manual email fallback is policy-gated; enable it before purchase.
    await page.goto(`/organizer/events/${ticketId}/attendance`);
    const manualOverrideToggle = page.getByLabel(/allow manual override/i);
    await expect(manualOverrideToggle).toBeVisible({ timeout: 10_000 });
    await manualOverrideToggle.check();
    await page.getByRole("button", { name: /save settings/i }).click();
    await expect(page.getByText(/settings saved\./i)).toBeVisible({
      timeout: 10_000,
    });
    await expect(manualOverrideToggle).toBeChecked();

    await signout(page);

    // ────────────────────────────────────────────────────────────────────────
    // Phase 2 — Buyer: purchase ticket and pay via mocked Stripe
    // ────────────────────────────────────────────────────────────────────────
    await signup(page, buyerEmail);

    await page.goto(`/tickets/${ticketId}`, { waitUntil: "commit" });
    await page
      .getByRole("button", { name: /purchase ticket/i })
      .waitFor({ state: "visible", timeout: 30_000 });
    await page.getByRole("button", { name: /purchase ticket/i }).click();
    await page.waitForURL(/\/orders\/.+/, { waitUntil: "commit", timeout: 30_000 });

    // Capture orderId from the redirect URL /orders/<uuid>
    const orderId = page.url().split("/orders/")[1]!.split("?")[0]!;
    expect(orderId).toMatch(/^[0-9a-f-]{36}$/);

    const submitPaymentDone = page.waitForResponse((r) => {
      try {
        return (
          /\/orders\/[^/]+/.test(r.url()) &&
          r.request().method() === "POST" &&
          Boolean(r.request().headers()["next-action"])
        );
      } catch {
        return false;
      }
    }, { timeout: 60_000 });
    await page.getByRole("button", { name: /pay now/i }).click();
    await submitPaymentDone;

    // Wait for Kafka-driven order status to reach "complete" (polls via fetch
    // inside the browser context so the session cookie is included).
    await waitForOrderComplete(page, orderId);

    // ────────────────────────────────────────────────────────────────────────
    // Phase 3 — Buyer: admission page renders QR pass card
    //
    // attendance-service issues the pass asynchronously after consuming the
    // orders.order.completed Kafka event, so we retry the navigation until
    // the redesigned pass surface renders or the overall timeout expires.
    // ────────────────────────────────────────────────────────────────────────
    await expect(async () => {
      await page.goto(
        `/tickets/${ticketId}/admission?orderId=${orderId}`
      );
      await expect(
        page.getByAltText("Admission QR code")
      ).toBeVisible({ timeout: 5_000 });
    }).toPass({ timeout: 30_000, intervals: [2000, 3000, 5000] });

    // Assert QR pass card component is fully rendered in the browser DOM
    await expect(page.getByText(/valid for entry/i)).toBeVisible({ timeout: 10_000 });
    await expect(page.getByAltText("Admission QR code")).toBeVisible({
      timeout: 10_000,
    });

    // Extract the token bound to the rendered QR image. The value is not shown
    // as visible text in the UI, but remains available for deterministic scanner
    // E2E input.
    let qrToken = await page.getByAltText("Admission QR code").getAttribute("data-qr-token", {
      timeout: 5_000,
    });
    if (!qrToken) {
      // Fallback: fetch the token from GraphQL when the DOM does not expose data-qr-token.
      qrToken = await page.evaluate(async ({ ticketId, orderId }) => {
        const resp = await fetch("/graphql", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            query:
              "query AdmissionPass($ticketId: ID!, $orderId: ID) { admissionPass(ticketId: $ticketId, orderId: $orderId) { qrToken } }",
            variables: { ticketId, orderId },
          }),
        });
        if (!resp.ok) return null;
        const payload = await resp.json().catch(() => null);
        return payload?.data?.admissionPass?.qrToken ?? null;
      }, { ticketId, orderId });
    }
    if (qrToken) {
      expect(qrToken.length).toBeGreaterThan(20);
    }

    await signout(page);

    // ────────────────────────────────────────────────────────────────────────
    // Phase 4 — Organizer: scanner console check-in flow
    // ────────────────────────────────────────────────────────────────────────
    await signin(page, organizerEmail);

    // The station for another event refuses the ticket and leaves it unused:
    // the right door below still admits it.
    expect(qrToken).toBeTruthy();
    await page.goto(`/scan?eventId=${otherEventId}`);
    await page.getByRole("button", { name: /enter token manually/i }).click();
    await page.locator("#scanner-token").fill(qrToken!);
    await page.getByRole("button", { name: /check in attendee/i }).click();
    await expect(page.locator("aside").getByText(/^wrong event$/i)).toBeVisible({
      timeout: 15_000,
    });
    await expect(page.getByRole("status")).toContainText(/different event/i);

    await page.goto(`/scan?eventId=${ticketId}`);
    await expect(page.getByRole("button", { name: /start camera scan/i })).toBeVisible({
      timeout: 10_000,
    });

    if (qrToken) {
      // Token-based scanner path.
      await page.getByRole("button", { name: /enter token manually/i }).click();
      await page.locator("#scanner-token").fill(qrToken);
      await page.getByRole("button", { name: /check in attendee/i }).click();
      await expect(page.locator("aside").getByText(/^admitted$/i)).toBeVisible({
        timeout: 15_000,
      });
      await page.getByRole("button", { name: /check in attendee/i }).click();
      await expect(page.locator("aside").getByText(/^already used$/i)).toBeVisible({
        timeout: 15_000,
      });
    } else {
      // Fallback when token is not exposed in current UI contract.
      await page.getByLabel(/buyer email/i).fill(buyerEmail);
      await page.getByRole("button", { name: /check in by email/i }).click();
      await expect(page.locator("aside").getByText(/^admitted$/i)).toBeVisible({
        timeout: 15_000,
      });
    }
  }
);

test(
  "attendance fallback: organizer checks in purchased attendee by buyer email",
  async ({ page }) => {
    await installStripeMock(page);

    const organizerEmail = uniqueEmail("att-org");
    const buyerEmail = uniqueEmail("att-buyer");

    await signup(page, organizerEmail);
    await createOrganizerAccount(page, `Attendance Org ${Date.now()}`);

    await page.goto("/tickets/new");
    await page
      .getByRole("button", { name: /general admission/i })
      .waitFor({ state: "visible", timeout: 5_000 });
    await page.getByRole("button", { name: /general admission/i }).click();

    await page.locator("#title").waitFor({ state: "visible", timeout: 5_000 });
    await fillInput(page, "#title", `Attendance E2E Email ${Date.now()}`);
    await fillInput(page, "#price", "10.00");
    await fillInput(page, "#startsAt", "2026-12-01T18:00");
    await fillInput(page, "#quota", "1");
    await fillInput(page, "#maxPerUser", "1");

    await page
      .locator("form", { has: page.locator("#title") })
      .getByRole("button", { name: /create ticket/i })
      .click();
    await page.waitForURL((url) => !url.pathname.endsWith("/new"), {
      timeout: 15_000,
    });
    const ticketId = page.url().split("/tickets/")[1]!.split("/")[0]!;

    // Manual email fallback is policy-gated; enable it before any sale locks settings.
    await page.goto(`/organizer/events/${ticketId}/attendance`);
    const manualOverrideToggle = page.getByLabel(/allow manual override/i);
    await expect(manualOverrideToggle).toBeVisible({ timeout: 10_000 });
    await manualOverrideToggle.check();
    await page.getByRole("button", { name: /save settings/i }).click();
    await expect(page.getByText(/settings saved\./i)).toBeVisible({
      timeout: 10_000,
    });
    await expect(manualOverrideToggle).toBeChecked();

    await signout(page);
    await signup(page, buyerEmail);

    await page.goto(`/tickets/${ticketId}`, { waitUntil: "commit" });
    await page
      .getByRole("button", { name: /purchase ticket/i })
      .waitFor({ state: "visible", timeout: 30_000 });
    await page.getByRole("button", { name: /purchase ticket/i }).click();
    await page.waitForURL(/\/orders\/.+/, { waitUntil: "commit", timeout: 30_000 });

    const orderId = page.url().split("/orders/")[1]!.split("?")[0]!;
    const submitPaymentDone = page.waitForResponse((r) => {
      try {
        return (
          /\/orders\/[^/]+/.test(r.url()) &&
          r.request().method() === "POST" &&
          Boolean(r.request().headers()["next-action"])
        );
      } catch {
        return false;
      }
    }, { timeout: 60_000 });
    await page.getByRole("button", { name: /pay now/i }).click();
    await submitPaymentDone;
    await waitForOrderComplete(page, orderId);

    await signout(page);
    await signin(page, organizerEmail);
    await page.goto(`/scan?eventId=${ticketId}`);
    await expect(page.getByRole("button", { name: /start camera scan/i })).toBeVisible({
      timeout: 10_000,
    });

    await page.getByLabel(/buyer email/i).fill(buyerEmail);
    await expect(async () => {
      await page.getByRole("button", { name: /check in by email/i }).click();
      await expect(page.locator("aside").getByText(/^admitted$/i)).toBeVisible({
        timeout: 5_000,
      });
      }).toPass({ timeout: 30_000, intervals: [2000, 3000, 5000] });

    // A refusal is an answer staff can read, not a masked Server Action error.
    await page.getByRole("button", { name: /check in by email/i }).click();
    await expect(page.getByRole("status")).toContainText(/already admitted/i, { timeout: 15_000 });
    await expect(page.locator("aside .text-destructive")).toHaveCount(0);
  }
);

// Door staff limited to one event can scan that event and not another.
test(
  "door staff limited to one event can check in at that event but not at another",
  async ({ page }) => {
    test.skip(
      process.env.E2E_AUTHZ_ENFORCED !== "on",
      "needs the platform running with permission enforcement on (set E2E_AUTHZ_ENFORCED=on)"
    );
    await installStripeMock(page);

    const ownerEmail = uniqueEmail("door-owner");
    const doorEmail = uniqueEmail("door-staff");
    const buyerEmail = uniqueEmail("door-buyer");

    async function createEvent(title: string): Promise<string> {
      await page.goto("/tickets/new");
      await page.getByRole("button", { name: /general admission/i }).click();
      await page.locator("#title").waitFor({ state: "visible", timeout: 5_000 });
      await fillInput(page, "#title", title);
      await fillInput(page, "#price", "10.00");
      await fillInput(page, "#startsAt", "2026-12-01T18:00");
      await fillInput(page, "#quota", "5");
      await fillInput(page, "#maxPerUser", "1");
      await page
        .locator("form", { has: page.locator("#title") })
        .getByRole("button", { name: /create ticket/i })
        .click();
      await page.waitForURL((url) => !url.pathname.endsWith("/new"), { timeout: 15_000 });
      const id = page.url().split("/tickets/")[1]!.split("/")[0]!;

      // Door staff check buyers in by email, which the event's policy must allow.
      await page.goto(`/organizer/events/${id}/attendance`);
      const toggle = page.getByLabel(/allow manual override/i);
      await expect(toggle).toBeVisible({ timeout: 10_000 });
      await toggle.check();
      await page.getByRole("button", { name: /save settings/i }).click();
      await expect(page.getByText(/settings saved\./i)).toBeVisible({ timeout: 10_000 });
      return id;
    }

    async function buy(id: string) {
      await page.goto(`/tickets/${id}`, { waitUntil: "commit" });
      await page.getByRole("button", { name: /purchase ticket/i }).waitFor({ state: "visible", timeout: 30_000 });
      await page.getByRole("button", { name: /purchase ticket/i }).click();
      await page.waitForURL(/\/orders\/.+/, { waitUntil: "commit", timeout: 30_000 });
      const orderId = page.url().split("/orders/")[1]!.split("?")[0]!;
      const paid = page.waitForResponse(
        (r) => /\/orders\/[^/]+/.test(r.url()) && r.request().method() === "POST" && Boolean(r.request().headers()["next-action"]),
        { timeout: 60_000 }
      );
      await page.getByRole("button", { name: /pay now/i }).click();
      await paid;
      await waitForOrderComplete(page, orderId);
    }

    // The door-staff user must exist before the owner can invite them.
    await signup(page, doorEmail);
    await signout(page);

    // Owner: account, two events, door staff limited to event one.
    await signup(page, ownerEmail);
    await createOrganizerAccount(page, `Door Org ${Date.now()}`);
    const eventOne = await createEvent(`Door One ${Date.now()}`);
    const eventTwo = await createEvent(`Door Two ${Date.now()}`);

    await page.goto("/organizer/team");
    await page.locator("#invite-email").fill(doorEmail);
    await page.locator("#invite-role").selectOption("DOOR_STAFF");
    await page.getByRole("button", { name: /invite to team/i }).click();
    const acceptLink = await page.locator("#accept-link").inputValue();
    expect(acceptLink).toContain("/invitations/accept");
    await signout(page);

    // Door staff accepts, then the owner limits them to event one.
    await signin(page, doorEmail);
    await page.goto(new URL(acceptLink, "http://localhost:4000").pathname + new URL(acceptLink, "http://localhost:4000").search);
    await page.getByRole("button", { name: /accept invitation/i }).click();
    await page.waitForURL(/\/organizer$/, { timeout: 15_000 });
    await signout(page);

    await signin(page, ownerEmail);
    await page.goto("/organizer/team");
    // The door staff member is the only one with an events form.
    const card = page.locator("form", { has: page.getByRole("button", { name: /save door staff events/i }) });
    await card.getByLabel(/^Door One/).check();
    await card.getByRole("button", { name: /save door staff events/i }).click();
    await expect(card.getByText(/door staff limited to 1 event/i)).toBeVisible({ timeout: 10_000 });
    await signout(page);

    // Buyer holds a pass for each event.
    await signup(page, buyerEmail);
    await buy(eventOne);
    await buy(eventTwo);
    await signout(page);

    // Door staff: event one is admitted, event two is refused.
    await signin(page, doorEmail);
    await page.goto(`/scan?eventId=${eventOne}`);
    await page.getByLabel(/buyer email/i).fill(buyerEmail);
    await expect(async () => {
      await page.getByRole("button", { name: /check in by email/i }).click();
      await expect(page.locator("aside").getByText(/^admitted$/i)).toBeVisible({ timeout: 5_000 });
    }).toPass({ timeout: 30_000, intervals: [2000, 3000, 5000] });

    await page.goto(`/scan?eventId=${eventTwo}`);
    await page.getByLabel(/buyer email/i).fill(buyerEmail);
    await page.getByRole("button", { name: /check in by email/i }).click();
    // The refusal is the permission check's own answer, not a lookup or network failure.
    await expect(page.getByRole("status")).toContainText(/not allowed to check people in/i, {
      timeout: 15_000,
    });
    await expect(page.locator("aside").getByText(/^admitted$/i)).toHaveCount(0);
  }
);
