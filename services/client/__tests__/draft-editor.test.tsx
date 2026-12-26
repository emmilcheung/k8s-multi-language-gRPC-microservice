import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { it, expect, vi } from "vitest";
import { DraftEditor } from "@/components/draft-editor";
import { saveDraft } from "@/app/actions/draft-plan";
import type { SeatingPlan, Section } from "@/lib/types";
vi.mock("@/app/actions/draft-plan", () => ({ saveDraft: vi.fn() }));
const plan = { id: "p", name: "Hall", pricingMode: "section" } as SeatingPlan;
const a: Section = {
  id: "a",
  name: "Front",
  type: "seated",
  rowCount: 5,
  columnCount: 8,
  price: "0.00",
};
const sections = [a, { ...a, id: "b", name: "Rear", price: null }];
const button = (name: string) => screen.getByRole("button", { name });
const change = (name: string, value: string) =>
  fireEvent.change(screen.getByLabelText(name), { target: { value } });
it("distinguishes free, missing and priced zones and focuses a refused price", async () => {
  vi.mocked(saveDraft).mockImplementationOnce(async (saved, zones) => ({
    saved,
    zones,
    error: "Price needed",
    missing: [{ id: "b", name: "Rear" }],
  }));
  render(<DraftEditor plan={plan} sections={sections} />);
  expect(screen.getByText(/^draft$/i)).toBeVisible();
  expect(button("Arrange Front")).toHaveTextContent("Free");
  expect(button("Arrange Rear")).toHaveTextContent("Needs price");
  fireEvent.click(button("Activate Plan"));
  await screen.findByText("Price needed");
  fireEvent.click(button("Rear"));
  await waitFor(() =>
    expect(screen.getByLabelText("Zone price ($)")).toHaveFocus(),
  );
  change("Zone price ($)", "33");
  expect(button("Arrange Rear")).toHaveTextContent("$33.00");
  expect(button("Activate Plan")).toBeDisabled();
});
it("retains failed edits including a reordered copy and refuses overlap", async () => {
  vi.mocked(saveDraft).mockImplementationOnce(async (saved, zones) => ({
    saved,
    zones,
    error: "Retry",
    missing: [],
  }));
  render(<DraftEditor plan={plan} sections={sections} />);
  const front = button("Arrange Front");
  const width = front.style.width;
  for (let i = 0; i < 3; i++)
    fireEvent.keyDown(front, { key: "ArrowRight", shiftKey: true });
  expect(front.style.width).not.toBe(width);
  const limit = front.style.width;
  fireEvent.keyDown(front, { key: "ArrowRight", shiftKey: true });
  expect(front.style.width).toBe(limit);
  fireEvent.click(button("Duplicate"));
  fireEvent.click(button("Move earlier"));
  change("Zone name", "Side");
  change("Rows", "3");
  expect(button("Arrange Side")).toHaveTextContent("2 · Side24 seats");
  fireEvent.click(button("Save changes"));
  await screen.findByText("Retry");
  expect(screen.getByLabelText("Zone name")).toHaveValue("Side");
  expect(button("Save changes")).toBeEnabled();
});
it("keeps standing capacity on the event price", () => {
  render(
    <DraftEditor plan={{ ...plan, pricingMode: "single" }} sections={[]} />,
  );
  fireEvent.click(button("Add zone"));
  change("Zone type", "ga");
  change("Capacity", "78");
  expect(screen.getByRole("option", { name: "Price per zone" })).toBeDisabled();
  expect(button("Arrange Zone 1")).toHaveTextContent("78 standingEvent price");
});
