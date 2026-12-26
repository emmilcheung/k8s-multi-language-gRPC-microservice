import { randomUUID } from "node:crypto";
import { test, expect, type Page } from "@playwright/test";
async function fillInputAndTriggerChange(
  page: Page,
  selector: string,
  value: string,
) {
  const input = page.locator(selector);
  await input.evaluate((el: HTMLInputElement, val: string) => {
    const nativeSetter = Object.getOwnPropertyDescriptor(
      window.HTMLInputElement.prototype,
      "value",
    )?.set;
    if (nativeSetter) {
      nativeSetter.call(el, val);
    } else {
      el.value = val;
    }
    el.dispatchEvent(new Event("input", { bubbles: true }));
  }, value);
}

// Signs up an organizer and opens the plan of a new manual seated ticket, by the
// link an organizer would follow, so the router has pages to go back to.
async function openDraftPlan(page: Page) {
  await page.goto("/auth/signup");
  await page.getByLabel("Email").fill("draft-" + randomUUID() + "@test.com");
  await page.getByLabel("Password").fill("Password123!");
  await page.getByRole("button", { name: /sign up/i }).click();
  await page.waitForURL("/");
  // 1. Create a venue
  await page.goto("/venues/new");
  await page.getByLabel(/venue name/i).fill("Draft editor venue");
  await page.getByLabel(/total capacity/i).fill("200");
  await page.getByLabel(/timezone/i).fill("America/New_York");
  await page.getByRole("button", { name: /create venue/i }).click();
  await page.waitForURL(/\/venues\/[0-9a-f-]+$/);

  // 2. Add a venue layout section (template)
  await page.getByLabel(/section name/i).fill("Floor A");
  await page.locator("#vs-rows").fill("5");
  await page.locator("#vs-cols").fill("10");
  await page.getByRole("button", { name: /add section/i }).click();
  await page.waitForURL(/\/venues\/[0-9a-f-]+$/);
  await expect(page.getByText("Floor A")).toBeVisible();

  // 3. Create a manual seated ticket
  await page.goto("/tickets/new");
  await page.getByRole("button", { name: /manual assigned seating/i }).click();
  await page.locator("#title").waitFor({ state: "visible", timeout: 5000 });

  const ticketTitle = `Draft seating ${Date.now()}`;
  await fillInputAndTriggerChange(page, "#title", ticketTitle);
  await fillInputAndTriggerChange(page, "#price", "29.99");
  await fillInputAndTriggerChange(page, "#startsAt", "2032-12-01T19:00");

  const venueCombobox = page.getByRole("combobox").first();
  await venueCombobox.waitFor({ state: "visible", timeout: 5000 });
  await venueCombobox.click();
  await page.getByRole("option", { name: "Draft editor venue" }).click();

  await page.getByRole("button", { name: /create ticket/i }).click();
  await page.waitForURL(/\/tickets\/[0-9a-f-]+$/, { timeout: 15000 });
  const ticketId = page.url().split("/").at(-1);
  await expect(
    page.getByRole("heading", { level: 1, name: ticketTitle }),
  ).toBeVisible();

  // 4. Manage plan is now on the organizer edit page (SeatingPlanPreview component).
  await page.goto(`/organizer/events/${ticketId}/edit`);
  // Organizer edit page loads plan + tiers + availability + attendance policy — heavier; allow time.
  await page
    .getByRole("link", { name: /manage plan/i })
    .waitFor({ state: "visible", timeout: 20000 });
  await page.getByRole("link", { name: /manage plan/i }).click();
  await page.waitForURL(/\/tickets\/[0-9a-f-]+\/plans\/[0-9a-f-]+$/, {
    timeout: 20000,
  });
  await expect(
    page.getByRole("link", { name: /back to ticket/i }),
  ).toBeVisible();
  return ticketId;
}
const button = (page: Page, name: string) =>
  page.getByRole("button", { name, exact: true });
async function save(page: Page) {
  await button(page, "Save changes").click();
  await expect(page.getByText("Saved", { exact: true })).toBeVisible({
    timeout: 20000,
  });
}

test.beforeEach(() => test.setTimeout(180_000));

test("draft layout survives reload and missing prices lead to the right zone", async ({
  page,
}) => {
  await openDraftPlan(page);
  await page.getByLabel("Pricing", { exact: true }).selectOption("section");
  await page.getByLabel("Zone name").fill("Front");
  await page.getByLabel("Rows", { exact: true }).fill("4");
  await page.getByLabel("Zone price").fill("42.50");
  await button(page, "Duplicate").click();
  await page.getByLabel("Zone name").fill("Rear");
  await page.getByLabel("Zone price").fill("");
  await button(page, "Add zone").click();
  await save(page);
  page.once("dialog", (d) => d.accept());
  await button(page, "Delete").click();
  const front = button(page, "Arrange Front");
  await front.press("ArrowDown");
  await front.press("Shift+ArrowLeft");
  const geometry = () =>
    front.evaluate((el) => [
      el.style.left,
      el.style.top,
      el.style.width,
      el.style.height,
    ]);
  const bounds = await geometry();
  await save(page);
  await page.reload();
  await expect(front).toBeVisible();
  await expect.poll(geometry).toEqual(bounds);
  await expect(front).toContainText("$42.50");
  await expect(button(page, "Arrange Zone 3")).toHaveCount(0);
  await button(page, "Activate Plan").click();
  await button(page, "2 · Rear").click();
  await expect(page.getByLabel("Zone price")).toBeFocused();
  await page.getByLabel("Zone price").fill("0");
  await save(page);
  await button(page, "Activate Plan").click();
  await expect(button(page, "Deactivate Plan")).toBeVisible({ timeout: 20000 });
});

// Everything below needs the real router: a production build and a browser.
test("Back and Forward ask before discarding, then stay or leave", async ({
  page,
}) => {
  const ticketId = await openDraftPlan(page);
  const plan = page.url();
  const before = new RegExp(`/organizer/events/${ticketId}/edit$`);
  const after = new RegExp(`/tickets/${ticketId}$`);
  const name = page.getByLabel("Zone name");
  let leave = false;
  const asked: string[] = [];
  page.on("dialog", async (d) => {
    asked.push(d.message());
    await (leave ? d.accept() : d.dismiss());
  });
  const travel = (by: number) => page.evaluate((n) => history.go(n), by);
  // Leave a page on both sides of the editor.
  await page.getByRole("link", { name: /back to ticket/i }).click();
  await expect(page).toHaveURL(after);
  await travel(-1);
  await expect(name).toBeVisible();
  expect(asked).toEqual([]);

  await name.fill("Unsaved name");
  for (const [i, by] of [-1, 1, -1, 1].entries()) {
    await travel(by);
    await expect.poll(() => asked.length).toBe(i + 1);
    await expect(page).toHaveURL(plan);
    await expect(name).toHaveValue("Unsaved name");
  }
  expect(new Set(asked)).toEqual(new Set(["Discard unsaved changes?"]));
  // The editor still works, and staying did not disturb either neighbour.
  await name.fill("Another name");
  leave = true;
  await travel(1);
  await expect(page).toHaveURL(after);
  await expect(name).toHaveCount(0);
  await travel(-1);
  await expect(name).toHaveValue("Floor A");
  await name.fill("Third name");
  await travel(-1);
  await expect(page).toHaveURL(before);
  await expect(page.getByRole("link", { name: /manage plan/i })).toBeVisible({
    timeout: 20000,
  });
  expect(asked).toHaveLength(6);
});

// The second press reaches a page outside this document, which the browser asks
// about itself, and cancels the way back from the first.
test("pressing Back twice and staying restores the address too", async ({
  page,
}) => {
  await openDraftPlan(page);
  const plan = page.url();
  const name = page.getByLabel("Zone name");
  let asked = 0;
  page.on("dialog", async (d) => {
    asked++;
    await d.dismiss();
  });
  await name.fill("Unsaved name");
  await page.evaluate(() => {
    history.back();
    history.back();
  });
  await expect.poll(() => asked).toBeGreaterThan(0);
  await expect(page).toHaveURL(plan);
  await expect(name).toHaveValue("Unsaved name");
  // The address and the editor agree again, so saving and reloading works.
  await save(page);
  await page.reload();
  await expect(name).toHaveValue("Unsaved name");
});

test("returning with Back after a save shows the saved plan and can save again", async ({
  page,
}) => {
  await openDraftPlan(page);
  const plan = page.url();
  const name = page.getByLabel("Zone name");
  await name.fill("First save");
  await save(page);
  await page.getByRole("link", { name: /back to ticket/i }).click();
  await expect(page).not.toHaveURL(plan);
  await expect(name).toHaveCount(0);
  await page.goBack();
  await expect(name).toHaveValue("First save");
  await name.fill("Second save");
  await save(page);
  await page.reload();
  await expect(name).toHaveValue("Second save");
});

test("a save can be retried after its reply is lost and more edits were made", async ({
  page,
}) => {
  await openDraftPlan(page);
  const plan = page.url();
  // The first save reaches the server but its reply is lost; the second never
  // leaves the browser.
  const outcomes = ["reply lost", "not sent"];
  await page.route(plan, async (route) => {
    const request = route.request();
    if (request.method() !== "POST" || !request.headers()["next-action"])
      return route.fallback();
    const outcome = outcomes.shift();
    if (!outcome) return route.continue();
    if (outcome === "reply lost") await route.fetch();
    await route.abort();
  });
  const unconfirmed = page.getByText(/could not be confirmed/);
  const name = page.getByLabel("Zone name");
  await button(page, "Add zone").click();
  await name.fill("Balcony");
  await button(page, "Save changes").click();
  await expect(unconfirmed).toBeVisible({ timeout: 20000 });
  await name.fill("Upper balcony");
  await button(page, "Save changes").click();
  await expect(unconfirmed).toBeVisible({ timeout: 20000 });
  await expect.poll(() => outcomes).toEqual([]);
  await expect(button(page, "Save changes")).toBeEnabled();
  await name.fill("Gallery");
  await save(page);
  await page.reload();
  await expect(button(page, "Arrange Gallery")).toBeVisible();
  await expect(page.getByRole("button", { name: /^Arrange / })).toHaveCount(2);
});

test("a retry does not undo the zone order someone else saved", async ({
  page,
  context,
}) => {
  await openDraftPlan(page);
  const plan = page.url();
  let lose = true;
  await page.route(plan, async (route) => {
    const request = route.request();
    if (
      !lose ||
      request.method() !== "POST" ||
      !request.headers()["next-action"]
    )
      return route.fallback();
    lose = false;
    await route.fetch();
    await route.abort();
  });
  const name = page.getByLabel("Zone name");
  for (const zone of ["Balcony", "Gallery"]) {
    await button(page, "Add zone").click();
    await name.fill(zone);
  }
  await button(page, "Save changes").click();
  await expect(page.getByText(/could not be confirmed/)).toBeVisible({
    timeout: 20000,
  });

  // Someone else has the plan open too and moves Gallery before Balcony.
  const other = await context.newPage();
  const order = () =>
    other
      .getByRole("button", { name: /^Arrange / })
      .evaluateAll((zones) => zones.map((z) => z.getAttribute("aria-label")));
  const theirs = ["Arrange Floor A", "Arrange Gallery", "Arrange Balcony"];
  await other.goto(plan);
  await button(other, "Arrange Gallery").click();
  await button(other, "Move earlier").click();
  await save(other);
  expect(await order()).toEqual(theirs);

  await name.fill("Upper gallery");
  await button(page, "Save changes").click();
  await expect(page.getByText(/This plan changed/)).toBeVisible({
    timeout: 20000,
  });
  await expect(name).toHaveValue("Upper gallery");
  await other.reload();
  await expect(button(other, "Arrange Gallery")).toBeVisible();
  expect(await order()).toEqual(theirs);
});

test("a zone dragged past the edge stops there and nothing else moves", async ({
  page,
}) => {
  await openDraftPlan(page);
  const floor = button(page, "Arrange Floor A");
  await button(page, "Add zone").click();
  const other = button(page, "Arrange Zone 2");
  const still = await other.boundingBox();
  const start = (await floor.boundingBox())!;
  const hall = (await floor.locator("..").boundingBox())!;
  const middle = {
    x: start.x + start.width / 2,
    y: start.y + start.height / 2,
  };
  await page.mouse.move(middle.x, middle.y);
  await page.mouse.down();
  await page.mouse.move(middle.x - 300, middle.y - 200, { steps: 40 });
  const stopped = (await floor.boundingBox())!;
  expect(stopped.x).toBeCloseTo(hall.x, 0);
  expect(stopped.y).toBeCloseTo(hall.y, 0);
  expect(await other.boundingBox()).toEqual(still);
  // Coming back, the zone meets the pointer where it was picked up.
  await page.mouse.move(middle.x, middle.y + 10, { steps: 10 });
  const back = (await floor.boundingBox())!;
  expect(Math.abs(back.x - start.x)).toBeLessThan(2);
  expect(Math.abs(back.y - start.y - 10)).toBeLessThan(2);
  await page.mouse.move(middle.x - 300, middle.y - 200, { steps: 10 });
  await page.mouse.up();
  await save(page);
  await page.reload();
  await expect(floor).toBeVisible();
  expect(await floor.evaluate((el) => [el.style.left, el.style.top])).toEqual([
    "0%",
    "0%",
  ]);
});
