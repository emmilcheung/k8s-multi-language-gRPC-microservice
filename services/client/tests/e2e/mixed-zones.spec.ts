import { expect, test } from "@playwright/test";
import { print } from "graphql";
import { OrderPaymentDocument } from "../../lib/graphql/generated";
import { installNoLegacyPaymentRestGuard } from "./_helpers/expect-no-rest";
import {
  createOrganizerAccount,
  fillInputAndTriggerChange,
  installStripeMock,
  PASSWORD,
  payAndWaitForComplete,
  signout,
  signup,
  uniqueEmail,
} from "./_helpers/flows";

test("one buyer can pay for and scan standing and seated passes at the same auto-assigned event", async ({ page }) => {
  test.setTimeout(300_000);
  const checkPayment = installNoLegacyPaymentRestGuard(page);
  await installStripeMock(page);
  const seller = uniqueEmail("mixed-seller");
  await signup(page, seller);
  await createOrganizerAccount(page, `Concerts ${Date.now()}`);
  const venue = `Mixed Hall ${Date.now()}`;
  await page.goto("/venues/new");
  await page.getByLabel(/venue name/i).fill(venue);
  await page.getByLabel(/total capacity/i).fill("4");
  await page.getByLabel(/timezone/i).fill("America/New_York");
  await page.getByRole("button", { name: /create venue/i }).click();
  await page.waitForURL(/\/venues\/[0-9a-f-]+$/);
  await page.getByLabel(/section name/i).fill("Floor");
  await page.getByRole("button", { name: "GA", exact: true }).click();
  await page.locator("#vs-cap").fill("2");
  await page.getByRole("button", { name: /add section/i }).click();
  await expect(page.getByText("Floor", { exact: true })).toBeVisible();

  await page.goto("/tickets/new");
  await page.getByRole("button", { name: /auto-assigned seating/i }).click();
  await fillInputAndTriggerChange(page, "#title", `Mixed concert ${Date.now()}`);
  await fillInputAndTriggerChange(page, "#price", "20.00");
  await fillInputAndTriggerChange(page, "#startsAt", "2099-06-12T19:00");
  await page.getByRole("combobox").first().click();
  await page.getByRole("option", { name: venue }).click();
  await page.getByRole("button", { name: /create ticket/i }).click();
  await page.waitForURL(/\/tickets\/[0-9a-f-]+$/);
  const ticket = page.url().split("/").at(-1)!;
  await page.goto(`/organizer/events/${ticket}/edit`);
  await page.getByRole("link", { name: /manage plan/i }).click({ timeout: 20_000 });

  // Standing currently uses the event price. The live editor allows a new
  // seated zone to have its own price while keeping that standing zone.
  await page.getByRole("button", { name: "Activate Plan", exact: true }).click();
  await expect(page.getByRole("button", { name: /deactivate plan/i })).toBeVisible({ timeout: 20_000 });
  await page.getByRole("button", { name: "Add zone" }).click();
  await page.getByLabel("Zone name").fill("Balcony");
  await page.getByLabel("Rows", { exact: true }).fill("1");
  await page.getByLabel("Seats per row").fill("2");
  await page.getByLabel("Zone price").fill("35.00");
  await page.getByRole("button", { name: "Save changes" }).click();
  await expect(page.getByText("Saved", { exact: true })).toBeVisible({ timeout: 20_000 });
  await signout(page);

  await signup(page, uniqueEmail("mixed-buyer"));
  const codes = new Set<string>();
  // An auto-assigned order takes one section. Each total includes 10% plus $1.50 per ticket.
  for (const zone of [
    { name: "Floor", tab: /Floor • GA/, row: "GA", prefix: "GA", unit: "$20.00", cents: 4700 },
    { name: "Balcony", tab: /Balcony • SEATED/, row: "1", prefix: "R1S", unit: "$35.00", cents: 8000 },
  ]) {
    await page.goto(`/tickets/${ticket}/seats`);
    await page.getByRole("button", { name: zone.tab }).click();
    await page.locator("#auto-quantity").fill("2");
    await page.getByRole("button", { name: "Find Best Seats" }).click();
    await page.waitForURL(/\/orders\/[0-9a-f-]+/, { timeout: 30_000 });
    const id = new URL(page.url()).pathname.split("/").at(-1)!;
    for (const seat of [1, 2]) {
      const item = page.getByText(zone.prefix + seat, { exact: true }).locator("..");
      await expect(item).toContainText(`${zone.name} · Row ${zone.row} · Seat ${seat}`);
      await expect(item).toContainText(zone.unit);
    }
    await expect(page.getByText("Complete Payment", { exact: true }).locator("..")).toContainText(
      `$${(zone.cents / 100).toFixed(2)}`
    );
    await payAndWaitForComplete(page);

    // Verify the payment service's captured amount independently of the order summary.
    const payment = await page.request.post(`${process.env.NEXT_PUBLIC_API_URL ?? "http://localhost:8000"}/graphql`, {
      data: { query: print(OrderPaymentDocument), variables: { id } },
    });
    expect(payment.ok()).toBe(true);
    expect((await payment.json()).data?.order?.payment).toEqual({
      orderId: id, amount: zone.cents, status: "CAPTURED",
    });

    await page.goto(`/tickets/${ticket}/admission?orderId=${id}`);
    for (const seat of [1, 2]) {
      const entry = page.getByRole("listitem").filter({ hasText: `${zone.name} · Seat ${zone.prefix}${seat}` });
      const show = entry.getByRole("link", { name: /Show Pass/ });
      await show.click({ timeout: 90_000 });
      await expect(show).toHaveAttribute("aria-current", "true");
      for (const [field, value] of [["Section", zone.name], ["Row", zone.row], ["Seat", String(seat)]]) {
        await expect(page.getByText(field, { exact: true }).locator("..")).toHaveText(field + value);
      }
      const qr = page.getByAltText("Admission QR code");
      await expect(qr).toBeVisible();
      const code = await qr.getAttribute("data-qr-token");
      if (!code) throw new Error("Missing admission code");
      codes.add(code);
    }
  }
  expect(codes.size).toBe(4);
  checkPayment();
  await signout(page);
  await page.getByLabel("Email").fill(seller);
  await page.getByLabel("Password").fill(PASSWORD);
  await page.getByRole("button", { name: /sign in/i }).click();
  await page.waitForURL("/");
  for (const code of codes) {
    await page.goto(`/scan?eventId=${ticket}`);
    await page.getByRole("button", { name: /enter token manually/i }).click();
    await page.locator("#scanner-token").fill(code);
    for (const result of [/^admitted$/i, /^already used$/i]) {
      await page.getByRole("button", { name: /check in attendee/i }).click();
      await expect(page.locator("aside").getByText(result)).toBeVisible({ timeout: 15_000 });
    }
  }
});
