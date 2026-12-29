import { expect, test } from "@playwright/test";
import { createTicketViaApi, eventDate, signup, uniqueEmail } from "./_helpers/flows";

test("the second page continues date and price order for the same search", async ({ page }) => {
  test.setTimeout(90_000);
  await signup(page, uniqueEmail("catalog-order"));
  const tag = "Crosspage" + Date.now();
  const ids: string[] = [];
  for (let i = 0; i < 21; i++) {
    ids.push(await createTicketViaApi(page, {
      title: `${tag} Show ${i}`,
      startsAt: eventDate(i + 30),
      price: (51.25 - i).toFixed(2),
    }));
  }
  const cards = page.locator('a[href^="/tickets/"]').filter({ hasText: tag });
  for (const sort of ["date", "price"]) {
    const expected = (sort === "date" ? ids : [...ids].reverse()).map(id => "/tickets/" + id);
    await expect(async () => {
      await page.goto(`/?q=${tag}&sort=${sort}`);
      await expect(page.getByRole("link", { name: "Next page" })).toBeVisible({ timeout: 1500 });
      expect(await cards.evaluateAll(links => links.map(a => a.getAttribute("href")))).toEqual(expected.slice(0, 20));
    }).toPass({ timeout: 20_000 });
    await page.getByRole("link", { name: "Next page" }).click();
    await expect(cards).toHaveCount(1);
    await expect(cards).toHaveAttribute("href", expected[20]);
    await expect(page.getByRole("link", { name: "Next page" })).toHaveCount(0);
  }
});

test("the catalog keeps a running multi-day event and hides one that ended", async ({ page }) => {
  await signup(page, uniqueEmail("catalog-end"));
  const tag = "Duration" + Date.now();
  const input = { price: "32.50", startsAt: eventDate(-2) };
  const ended = await createTicketViaApi(page, { ...input, title: tag + " Ended", endsAt: eventDate(-1) });
  await createTicketViaApi(page, { ...input, title: tag + " Running", endsAt: eventDate(1) });
  for (const sort of ["", "&sort=date", "&sort=price"]) {
    await expect(async () => {
      await page.goto(`/?q=${tag}${sort}`);
      await expect(page.getByRole("heading", { name: tag + " Running" })).toBeVisible({ timeout: 1500 });
      await expect(page.getByText(tag + " Ended")).toHaveCount(0);
    }).toPass({ timeout: 15_000 });
  }
  await page.goto("/tickets/" + ended);
  await expect(page.getByRole("heading", { level: 1 })).toContainText(tag + " Ended");
});
