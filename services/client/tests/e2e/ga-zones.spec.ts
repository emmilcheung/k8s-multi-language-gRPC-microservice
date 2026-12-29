import { expect, test } from "@playwright/test";
import { createOrganizerAccount, fillInputAndTriggerChange, installStripeMock, payAndWaitForComplete, signout, signup, uniqueEmail } from "./_helpers/flows";
import { installNoLegacyPaymentRestGuard } from "./_helpers/expect-no-rest";

test("three separately priced GA zones sell exactly out and share one buyer limit", async ({ page }) => {
  test.setTimeout(300_000);
  const checkPayment = installNoLegacyPaymentRestGuard(page);
  await installStripeMock(page);
  const zones = [
    { name: "Front", capacity: 1, price: 32 },
    { name: "Garden", capacity: 2, price: 24 },
    { name: "Terrace", capacity: 3, price: 18 },
  ];
  await signup(page, uniqueEmail("zones-seller"));
  await createOrganizerAccount(page, `Shows ${Date.now()}`);
  const venue = `Hall ${Date.now()}`;
  await page.goto("/venues/new");
  await page.getByLabel(/venue name/i).fill(venue);
  await page.getByLabel(/total capacity/i).fill("6");
  await page.getByLabel(/timezone/i).fill("America/New_York");
  await page.getByRole("button", { name: /create venue/i }).click();
  await page.waitForURL(/\/venues\/[0-9a-f-]+$/);
  for (const zone of zones) {
    await page.getByLabel(/section name/i).fill(zone.name);
    await page.getByRole("button", { name: "GA", exact: true }).click();
    await page.locator("#vs-cap").fill(String(zone.capacity));
    await page.getByRole("button", { name: /add section/i }).click();
    await expect(page.getByText(zone.name, { exact: true })).toBeVisible();
  }

  await page.goto("/tickets/new");
  await page.getByRole("button", { name: /general admission/i }).click();
  await page.getByLabel("GA zones", { exact: true }).check();
  await fillInputAndTriggerChange(page, "#title", `Summer show ${Date.now()}`);
  await fillInputAndTriggerChange(page, "#startsAt", "2099-06-12T19:00");
  await page.getByRole("combobox").first().click();
  await page.getByRole("option", { name: venue }).click();
  await page.getByRole("button", { name: /section pricing/i }).click();
  await page.getByLabel("GA places per buyer").fill("5");
  await page.getByRole("button", { name: /create ticket/i }).click();
  await page.waitForURL(/\/tickets\/[0-9a-f-]+$/);
  const ticket = page.url().split("/").at(-1)!;
  await page.goto(`/organizer/events/${ticket}/edit`);
  await page.getByRole("link", { name: /manage plan/i }).click({ timeout: 20_000 });
  for (const zone of zones) {
    await page.getByRole("button", { name: "Arrange " + zone.name, exact: true }).click();
    await expect(page.getByLabel("Capacity", { exact: true })).toHaveValue(String(zone.capacity));
    await page.getByLabel("Zone price").fill(zone.price.toFixed(2));
  }
  await page.getByRole("button", { name: "Save changes" }).click();
  await expect(page.getByText("Saved", { exact: true })).toBeVisible({ timeout: 20_000 });
  await page.getByRole("button", { name: "Activate Plan", exact: true }).click();
  await expect(page.getByRole("button", { name: /deactivate plan/i })).toBeVisible({ timeout: 20_000 });
  await signout(page);

  await signup(page, uniqueEmail("zones-buyer"));
  const path = `/tickets/${ticket}/seats`;
  const choose = async (zone: typeof zones[number]) => {
    await page.goto(path);
    const button = page.getByRole("button", { name: new RegExp(zone.name + " • GA") });
    await expect(button).toContainText(`$${zone.price}.00`);
    await expect(button).toContainText(zone.capacity + " left");
    await button.click();
    await page.getByLabel("Quantity").fill(String(zone.capacity));
    await page.getByRole("button", { name: "Continue to order" }).click();
  };
  for (const zone of zones) {
    await choose(zone);
    if (zone === zones[2]) {
      await expect(page.getByText(/would exceed it/i)).toBeVisible({ timeout: 20_000 });
      await signout(page);
      await signup(page, uniqueEmail("zones-next"));
      await choose(zone);
    }
    await page.waitForURL(/\/orders\/[0-9a-f-]+/, { timeout: 30_000 });
    for (let i = 1; i <= zone.capacity; i++) {
      const item = page.getByText(`Pass ${i} of ${zone.capacity}`, { exact: true }).locator("..");
      await expect(item).toContainText(zone.name);
      await expect(item).toContainText(`$${zone.price}.00`);
    }
    await expect(page.getByText(/GA\d+|Row GA/)).toHaveCount(0);
    await payAndWaitForComplete(page);
  }
  await page.goto(path);
  for (const zone of zones) {
    const button = page.getByRole("button", { name: new RegExp(zone.name + " • GA") });
    await expect(button).toContainText("Sold out");
    await expect(button).toBeDisabled();
  }
  await expect(page.getByRole("button", { name: "Continue to order" })).toBeDisabled();
  checkPayment();
});
