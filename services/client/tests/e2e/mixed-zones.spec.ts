import { expect, test } from "@playwright/test";
import { print } from "graphql";
import { ReplayCompletedPaymentDocument } from "../../lib/graphql/generated";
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
  const passes: { place: string; code: string }[] = [];
  // An auto-assigned order takes one section. Each total includes 10% plus $1.50 per ticket.
  for (const zone of [
    { name: "Floor", tab: /Floor • GA/, row: "GA", prefix: "GA", unit: "$20.00", cents: 4700 },
    { name: "Balcony", tab: /Balcony • SEATED/, row: "1", prefix: "R1S", unit: "$35.00", cents: 8000 },
  ]) {
    const standing = zone.name === "Floor";
    await page.goto(`/tickets/${ticket}/seats`);
    await page.getByRole("button", { name: zone.tab }).click();
    await page.locator("#auto-quantity").fill("2");
    await page.getByRole("button", { name: standing ? "Continue to order" : "Find Best Seats" }).click();
    await page.waitForURL(/\/orders\/[0-9a-f-]+/, { timeout: 30_000 });
    const id = new URL(page.url()).pathname.split("/").at(-1)!;
    for (const seat of [1, 2]) {
      const item = page.getByText(standing ? `Pass ${seat} of 2` : zone.prefix + seat, { exact: true }).locator("..");
      await expect.soft(item).toContainText(standing ? zone.name : `${zone.name} · Row ${zone.row} · Seat ${seat}`);
      await expect.soft(item).toContainText(zone.unit);
    }
    await expect.soft(page.getByText("Complete Payment", { exact: true }).locator("..")).toContainText(
      `$${(zone.cents / 100).toFixed(2)}`
    );
    await payAndWaitForComplete(page);

    // PaymentsService.charge returns the stored payment for a completed order.
    // Omitting both payment sources means this replay cannot initiate or resume a charge.
    await test.step(`Verify ${zone.name} capture`, async () => {
      const kong = process.env.NEXT_PUBLIC_API_URL ?? "http://localhost:8000";
      const response = await page.request.post(`${kong}/graphql`, {
        data: { query: print(ReplayCompletedPaymentDocument), variables: { orderId: id } },
      });
      await expect.soft(response).toBeOK();
      if (!response.ok()) return;
      const { data, errors } = await response.json();
      expect.soft(errors ?? []).toEqual([]);
      expect.soft(data?.createPayment).toEqual({ orderId: id, amount: zone.cents, status: "CAPTURED" });
    });

    await page.goto(`/tickets/${ticket}/admission?orderId=${id}`);
    const rows = page.getByRole("listitem").filter({ has: page.getByRole("link", { name: /^Show Pass/ }) });
    await expect.soft(rows, `${zone.name} passes`).toHaveCount(2, { timeout: 90_000 });
    // The admission list sorts by seat label. Check the labels separately so
    // an incorrect name still lets us exercise the code at the scanner.
    for (const seat of [1, 2]) {
      const place = standing ? `Pass 0${seat} · Floor` : `${zone.name} · Seat ${zone.prefix}${seat}`;
      const entry = rows.nth(seat - 1);
      if (!(await entry.count())) continue;
      await test.step(`Open ${place}`, async () => {
        await expect.soft(entry).toContainText(place);
        const show = entry.getByRole("link", { name: /^Show Pass/ });
        await show.click();
        await expect(show).toHaveAttribute("aria-current", "true");
        if (standing) {
          await expect.soft(page.getByText("GA zone", { exact: true }).locator("..")).toContainText(zone.name);
          await expect.soft(page.getByText(`Pass ${seat} of 2`, { exact: true })).toBeVisible();
          await expect.soft(page.getByText(/^(Row|Seat|GA[0-9]+)$/)).toHaveCount(0);
        } else for (const [field, value] of [["Section", zone.name], ["Row", zone.row], ["Seat", String(seat)]]) {
          await expect.soft(page.getByText(field, { exact: true }).locator("..")).toHaveText(field + value);
        }
        const qr = page.getByAltText("Admission QR code");
        await expect.soft(qr).toBeVisible();
        if (!(await qr.count())) return;
        const code = await qr.getAttribute("data-qr-token");
        expect.soft(Boolean(code), `Missing admission code for ${place}`).toBe(true);
        if (code) passes.push({ place, code });
      });
    }
  }
  expect.soft(new Set(passes.map(({ code }) => code)).size).toBe(4);
  await signout(page);
  await page.getByLabel("Email").fill(seller);
  await page.getByLabel("Password").fill(PASSWORD);
  await page.getByRole("button", { name: /sign in/i }).click();
  await page.waitForURL("/");
  for (const { place, code } of passes) {
    await test.step(`Admit ${place} once and refuse its second scan`, async () => {
      await page.goto(`/scan?eventId=${ticket}`);
      await page.getByRole("button", { name: /enter token manually/i }).click();
      await page.locator("#scanner-token").fill(code);
      for (const result of [/^admitted$/i, /^already used$/i]) {
        await page.getByRole("button", { name: /check in attendee/i }).click();
        await expect.soft(page.locator("aside").getByText(result)).toBeVisible({ timeout: 15_000 });
        if (place.endsWith(" · Floor")) await expect.soft(page.locator("aside").getByText("Floor", { exact: true })).toBeVisible();
      }
    });
  }
  checkPayment();
});
