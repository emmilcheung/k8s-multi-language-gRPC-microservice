import { expect, test } from "@playwright/test";
import {
  createOrganizerAccount,
  fillInputAndTriggerChange,
  installStripeMock,
  signup,
  signout,
  uniqueEmail,
} from "./_helpers/flows";
import { installNoLegacyPaymentRestGuard } from "./_helpers/expect-no-rest";

for (const mode of ["manual", "auto"]) {
  test(`${mode} seats keep their names from a twelve-row map through admission`, async ({ page }, info) => {
    test.setTimeout(240_000);
    const checkPayment = installNoLegacyPaymentRestGuard(page);
    await installStripeMock(page);
    await signup(page, uniqueEmail("row-seller"));
    await createOrganizerAccount(page, `Concerts ${Date.now()}`);
    const venue = `Concert Hall ${Date.now()}`;
    await page.goto("/venues/new");
    await page.getByLabel(/venue name/i).fill(venue);
    await page.getByLabel(/total capacity/i).fill("120");
    await page.getByLabel(/timezone/i).fill("America/New_York");
    await page.getByRole("button", { name: /create venue/i }).click();
    await page.waitForURL(/\/venues\/[0-9a-f-]+$/);
    await page.getByLabel(/section name/i).fill("Balcony");
    await page.locator("#vs-rows").fill("12");
    // One column forces auto-assignment to use the first two distinct rows.
    const columns = mode === "manual" ? 8 : 1;
    await page.locator("#vs-cols").fill(String(columns));
    await page.getByRole("button", { name: /add section/i }).click();
    await expect(page.getByText("Balcony")).toBeVisible();

    await page.goto("/tickets/new");
    const name = mode === "manual" ? /manual assigned seating/i : /auto-assigned seating/i;
    await page.getByRole("button", { name }).click();
    await page.locator("#title").waitFor();
    await fillInputAndTriggerChange(page, "#title", `Summer Concert ${Date.now()}`);
    await fillInputAndTriggerChange(page, "#price", "20.00");
    await fillInputAndTriggerChange(page, "#startsAt", "2099-06-12T19:00");
    await page.getByRole("combobox").first().click();
    await page.getByRole("option", { name: venue }).click();
    await page.getByRole("button", { name: /create ticket/i }).click();
    await page.waitForURL(/\/tickets\/[0-9a-f-]+$/, { timeout: 15_000 });
    const ticket = page.url().split("/").at(-1)!;
    await page.goto(`/organizer/events/${ticket}/edit`);
    await page.getByRole("link", { name: /manage plan/i }).click({ timeout: 20_000 });
    await page.getByRole("button", { name: /activate plan/i }).click();
    await expect(page.getByRole("button", { name: /deactivate plan/i })).toBeVisible({ timeout: 18_000 });
    await signout(page);

    await signup(page, uniqueEmail("row-buyer"));
    await page.goto(`/tickets/${ticket}/seats`);
    const buttons = page.getByRole("grid", { name: /Balcony/ }).getByRole("button");
    await expect(buttons).toHaveCount(12 * columns, { timeout: 30_000 });
    const secondRow = buttons.nth(columns);
    await expect(secondRow).toHaveAccessibleName("Seat R2S1, available");
    if (mode === "manual") {
      await secondRow.click();
      await expect(page.getByText("Balcony · Seat R2S1").first()).toBeVisible();
    } else {
      await page.locator("#auto-quantity").fill("2");
    }
    await info.attach(`${mode}-map`, { body: await page.screenshot({ fullPage: true }), contentType: "image/png" });
    await page.getByRole("button", { name: mode === "manual" ? "Reserve 1 Seat" : "Find Best Seats" }).click();
    await page.waitForURL(/\/orders\/.+/, { timeout: 30_000 });
    const order = page.url().split("/orders/")[1].split("?")[0];
    await expect(page.getByText("R2S1", { exact: true })).toBeVisible();
    await expect(page.getByText("Balcony · Row 2 · Seat 1")).toBeVisible();
    if (mode === "auto") await expect(page.getByText("R1S1", { exact: true })).toBeVisible();

    const paid = page.waitForResponse((response) =>
      response.request().method() === "POST" && Boolean(response.request().headers()["next-action"])
    );
    await page.getByRole("button", { name: /pay now/i }).click();
    await paid;
    await page.goto(`/tickets/${ticket.toUpperCase()}/admission?orderId=${order}`);
    const row = page.getByRole("listitem").filter({ hasText: "Balcony · Seat R2S1" });
    await expect(row).toBeVisible({ timeout: 90_000 });
    await row.getByRole("link", { name: /Show Pass/ }).click();
    await expect(row.getByRole("link", { name: /Show Pass/ })).toHaveAttribute("aria-current", "true");
    await expect(page.getByRole("link", { name: "Back to ticket" })).toHaveAttribute("href", `/tickets/${ticket}`);
    await expect(page.getByText("Row", { exact: true }).locator("..")).toHaveText("Row2");
    await expect(page.getByText("Seat", { exact: true }).locator("..")).toHaveText("Seat1");
    await info.attach(`${mode}-ticket`, {
      body: await page.screenshot({ fullPage: true, mask: [page.getByAltText("Admission QR code")] }),
      contentType: "image/png",
    });
    checkPayment();
  });
}
