/**
 * A buyer cannot refund an order once one of its passes has been used to enter.
 * Runs against the full stack: payment-service really asks attendance-service.
 */

import { test, expect, type Page } from "@playwright/test";
import {
  PASSWORD,
  createOrganizerAccount,
  eventDate,
  installStripeMock,
  signout,
  signup,
  uniqueEmail,
} from "./_helpers/flows";

const REASON = "A pass from this order has been used to enter, so it cannot be refunded.";

async function signin(page: Page, email: string) {
  await page.goto("/auth/signin");
  await page.getByLabel("Email").fill(email);
  await page.getByLabel("Password").fill(PASSWORD);
  await page.getByRole("button", { name: /sign in/i }).click();
  await page.waitForURL("/", { timeout: 15_000 });
}

/** React-controlled inputs ignore plain DOM value writes. */
async function fillControlled(page: Page, selector: string, value: string) {
  await page.locator(selector).evaluate((el: HTMLInputElement, val: string) => {
    Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!.call(el, val);
    el.dispatchEvent(new Event("input", { bubbles: true }));
  }, value);
}

/** Buys and pays for `quantity` tickets, and waits until their passes exist. */
async function buy(page: Page, ticketId: string, quantity: number) {
  await page.goto(`/tickets/${ticketId}`, { waitUntil: "commit" });
  await page.getByRole("button", { name: /purchase ticket/i }).waitFor({ state: "visible", timeout: 30_000 });
  await page.getByRole("spinbutton", { name: "Quantity" }).fill(String(quantity));
  await page.getByRole("button", { name: /purchase ticket/i }).click();
  await page.waitForURL(/\/orders\/.+/, { waitUntil: "commit", timeout: 30_000 });
  const orderId = page.url().split("/orders/")[1]!.split("?")[0]!;
  const paid = page.waitForResponse(
    (r) => /\/orders\/[^/]+/.test(r.url()) && r.request().method() === "POST" && Boolean(r.request().headers()["next-action"]),
    { timeout: 60_000 }
  );
  await page.getByRole("button", { name: /pay now/i }).click();
  await paid;

  await page.goto(`/tickets/${ticketId}/admission?orderId=${orderId}`);
  await expect(page.getByAltText("Admission QR code")).toBeVisible({ timeout: 90_000 });
  return orderId;
}

test("an order with a used pass can no longer be refunded, while an unused one can", async ({ page }) => {
  test.setTimeout(240_000);
  await installStripeMock(page);

  const organizerEmail = uniqueEmail("refund-org");
  const usedBuyerEmail = uniqueEmail("refund-used");

  await signup(page, organizerEmail);
  await createOrganizerAccount(page, `Refund Org ${Date.now()}`);
  await page.goto("/tickets/new");
  await page.getByRole("button", { name: /general admission/i }).click();
  await page.locator("#title").waitFor({ state: "visible", timeout: 5_000 });
  await fillControlled(page, "#title", `Refund After Entry ${Date.now()}`);
  await fillControlled(page, "#price", "10.00");
  // Well outside the 24 hours in which no order can be refunded.
  await fillControlled(page, "#startsAt", eventDate(30).slice(0, 16));
  await fillControlled(page, "#quota", "5");
  await fillControlled(page, "#maxPerUser", "5");
  await page
    .locator("form", { has: page.locator("#title") })
    .getByRole("button", { name: /create ticket/i })
    .click();
  await page.waitForURL((url) => !url.pathname.endsWith("/new"), { timeout: 15_000 });
  const ticketId = page.url().split("/tickets/")[1]!.split("/")[0]!;
  await signout(page);

  // Two passes, one of which will be used.
  await signup(page, usedBuyerEmail);
  const usedOrderId = await buy(page, ticketId, 2);
  const qrToken = await page.getByAltText("Admission QR code").getAttribute("data-qr-token");
  expect(qrToken).toBeTruthy();
  await page.goto(`/orders/${usedOrderId}`);
  await expect(page.getByRole("link", { name: /request refund/i })).toBeVisible({ timeout: 15_000 });
  await signout(page);

  // Another buyer's unused order is still refunded.
  await signup(page, uniqueEmail("refund-unused"));
  const unusedOrderId = await buy(page, ticketId, 1);
  await page.goto(`/orders/${unusedOrderId}/refund`);
  await page.getByRole("button", { name: /^request refund$/i }).click();
  await expect(page.getByRole("status")).toContainText(/refund request submitted/i, { timeout: 30_000 });
  await signout(page);

  await signin(page, organizerEmail);
  await page.goto(`/scan?eventId=${ticketId}`);
  await page.getByRole("button", { name: /enter token manually/i }).click();
  await page.locator("#scanner-token").fill(qrToken!);
  await page.getByRole("button", { name: /check in attendee/i }).click();
  await expect(page.locator("aside").getByText(/^admitted$/i)).toBeVisible({ timeout: 15_000 });
  await signout(page);

  await signin(page, usedBuyerEmail);
  await page.goto(`/orders/${usedOrderId}`);
  await expect(page.getByText(REASON)).toBeVisible({ timeout: 15_000 });
  await expect(page.getByRole("link", { name: /request refund/i })).toHaveCount(0);
  await page.goto(`/orders/${usedOrderId}/refund`);
  await expect(page.getByText(REASON)).toBeVisible({ timeout: 15_000 });
  await expect(page.getByRole("radio")).toHaveCount(0);

  // The page is not what stops the refund: asking directly is refused too.
  const refusal = await page.evaluate(async (orderId) => {
    const response = await fetch("/graphql", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        query: "mutation Refund($input: RequestRefundInput!) { requestRefund(input: $input) { refundId } }",
        variables: { input: { orderId, reason: "Cannot attend" } },
      }),
    });
    return (await response.json()) as { errors?: { message: string; extensions?: { code?: string } }[] };
  }, usedOrderId);
  expect(refusal.errors?.[0]?.extensions?.code).toBe("REFUND_PASS_USED");
  expect(refusal.errors?.[0]?.message).toBe(REASON);
});
