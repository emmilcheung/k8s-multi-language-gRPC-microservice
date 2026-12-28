import { expect, test } from "@playwright/test";
import { createOrganizerAccount, createTicket, eventDate, signup, uniqueEmail } from "./_helpers/flows";

test("a newly listed event keeps its cents on the filtered catalog card", async ({ page }) => {
  await signup(page, uniqueEmail("catalog-price"));
  await createOrganizerAccount(page, `Shows ${Date.now()}`);
  const title = `Show${Date.now()}`;
  const ticket = await createTicket(page, title, "24.75", eventDate(10).slice(0, 16));
  await expect(async () => {
    await page.goto(`/?q=${title}&price=0-25`);
    const card = page.locator(`a[href="${new URL(ticket).pathname}"]`).filter({ hasText: title });
    await expect(card).toContainText("$24.75", { timeout: 1500 });
  }).toPass({ timeout: 15_000 });
});
