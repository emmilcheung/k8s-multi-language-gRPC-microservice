/**
 * mobile-purchase.spec.ts: buying on a phone.
 *
 * Every press here is a real tap. Playwright hit-tests the target point, so a
 * button covered by the bottom tab bar fails these tests instead of being
 * clicked through it.
 */
import { test, expect, type Browser, type Locator, type Page } from "@playwright/test";
import {
  PASSWORD,
  fillInputAndTriggerChange,
  signup,
  uniqueEmail,
} from "./_helpers/flows";

const WIDTHS = [390, 360];

async function phone(browser: Browser, width: number): Promise<Page> {
  const context = await browser.newContext({
    viewport: { width, height: 740 },
    hasTouch: true,
    isMobile: true,
  });
  return context.newPage();
}

/** A GA event that offers more than one seat per order, so the quantity field shows. */
async function seedTicket(browser: Browser): Promise<string> {
  const seller = await (await browser.newContext()).newPage();
  await signup(seller, uniqueEmail("mobile-seller"));
  await seller.goto("/tickets/new");
  await seller.getByRole("button", { name: /general admission/i }).click();
  await seller.locator("#title").waitFor();
  await fillInputAndTriggerChange(seller, "#title", `Mobile ${Date.now()}`);
  await fillInputAndTriggerChange(seller, "#price", "25.00");
  await fillInputAndTriggerChange(seller, "#startsAt", "2099-05-11T14:00");
  await fillInputAndTriggerChange(seller, "#quota", "20");
  await fillInputAndTriggerChange(seller, "#maxPerUser", "4");
  await seller
    .locator("form", { has: seller.locator("#title") })
    .getByRole("button", { name: /create ticket/i })
    .click();
  await seller.waitForURL((url) => !url.pathname.endsWith("/new"), { timeout: 15000 });
  const path = new URL(seller.url()).pathname;
  await seller.context().close();
  return path;
}

/** A seated event with one 3x12 section, wider than a phone. */
async function seedSeatedTicket(browser: Browser): Promise<string> {
  const page = await (await browser.newContext()).newPage();
  await signup(page, uniqueEmail("mobile-seated-seller"));

  const venueName = `Mobile Venue ${Date.now()}`;
  await page.goto("/venues/new");
  await page.getByLabel(/venue name/i).fill(venueName);
  await page.getByLabel(/total capacity/i).fill("200");
  await page.getByLabel(/timezone/i).fill("America/New_York");
  await page.getByRole("button", { name: /create venue/i }).click();
  await page.waitForURL(/\/venues\/[0-9a-f-]+$/);
  await page.getByLabel(/section name/i).fill("Floor A");
  await page.locator("#vs-rows").fill("3");
  await page.locator("#vs-cols").fill("12");
  await page.getByRole("button", { name: /add section/i }).click();
  await expect(page.getByText("Floor A")).toBeVisible();

  await page.goto("/tickets/new");
  await page.getByRole("button", { name: /manual assigned seating/i }).click();
  await page.locator("#title").waitFor();
  await fillInputAndTriggerChange(page, "#title", `Mobile Seated ${Date.now()}`);
  await fillInputAndTriggerChange(page, "#price", "55.00");
  await fillInputAndTriggerChange(page, "#startsAt", "2099-05-11T14:00");
  await page.getByRole("combobox").first().click();
  await page.getByRole("option", { name: venueName }).click();
  await page
    .locator("form", { has: page.locator("#title") })
    .getByRole("button", { name: /create ticket/i })
    .click();
  await page.waitForURL((url) => !url.pathname.endsWith("/new"), { timeout: 15000 });
  const path = new URL(page.url()).pathname;
  await page.goto(`/organizer/events/${path.split("/").at(-1)}/edit`);
  await page.getByRole("link", { name: /manage plan/i }).click();
  await page.getByRole("button", { name: /activate plan/i }).click();
  await expect(page.getByRole("button", { name: /deactivate plan/i })).toBeVisible({
    timeout: 18000,
  });
  await page.context().close();
  return path;
}

/** Scrolled to the end, the footer must finish above both fixed bars. */
async function expectNothingBehindBars(page: Page) {
  await page.evaluate(() => window.scrollTo(0, document.body.scrollHeight));
  await expect
    .poll(async () => {
      const bar = await page.getByTestId("mobile-action-bar").boundingBox();
      const footer = await page.locator("footer").boundingBox();
      return footer!.y + footer!.height - bar!.y;
    })
    .toBeLessThanOrEqual(1);
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(
    page.viewportSize()!.width,
  );
}

async function submitAuthForm(page: Page, email: string, button: RegExp) {
  await page.getByLabel("Email").fill(email);
  await page.getByLabel("Password").fill(PASSWORD);
  await page.getByRole("button", { name: button }).tap();
}

const purchase = (page: Page): Locator => page.getByRole("button", { name: /purchase ticket/i });

test.describe("buying on a phone", () => {
  test.describe.configure({ timeout: 120_000 });

  for (const width of WIDTHS) {
    test(`a guest taps Purchase, signs up and buys at ${width}px`, async ({ browser }) => {
      const ticket = await seedTicket(browser);
      const page = await phone(browser, width);
      await page.goto(ticket);

      await expect(page.getByRole("spinbutton", { name: "Quantity" })).toHaveCount(1);
      await expectNothingBehindBars(page);
      await purchase(page).tap();

      await page.waitForURL(/\/auth\/signin\?next=/);
      await page.getByRole("link", { name: "Create account" }).tap();
      await page.waitForURL(/\/auth\/signup\?next=/);
      await submitAuthForm(page, uniqueEmail("mobile-buyer"), /sign up/i);
      await page.waitForURL((url) => url.pathname === ticket);

      await purchase(page).tap();
      await page.waitForURL(/\/orders\/.+/);
      await page.context().close();
    });

    test(`a signed-in buyer taps Reserve on the seat map at ${width}px`, async ({ browser }) => {
      const ticket = await seedSeatedTicket(browser);
      const page = await phone(browser, width);
      const email = uniqueEmail("mobile-seated-buyer");
      await signup(page, email);
      await page.context().clearCookies();

      // As a guest: the seat map asks for a session and returns here.
      await page.goto(ticket);
      await page.getByRole("button", { name: /continue to seat map/i }).tap();
      await page.waitForURL(/\/auth\/signin\?next=/);
      await submitAuthForm(page, email, /sign in/i);
      await page.waitForURL((url) => url.pathname === `${ticket}/seats`);

      await page.getByRole("button", { name: /seat A·1,/i }).tap();
      const reserve = page.getByRole("button", { name: "Reserve", exact: true });
      await expect(reserve).toBeEnabled();
      await expectNothingBehindBars(page);
      await reserve.tap();
      await page.waitForURL(/\/orders\/.+/);
      await page.context().close();
    });
  }
});
