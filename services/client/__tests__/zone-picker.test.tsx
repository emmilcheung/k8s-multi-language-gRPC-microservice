import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { print } from "graphql";
import { ZonePicker, zoneRefusal } from "@/components/zone-picker";
import { ZoneBalancesDocument } from "@/lib/graphql/generated";
import type { SeatingPlan } from "@/lib/types";
import { spoil, spoiled } from "./spoil";

const refresh = vi.fn();
const order = vi.fn();
const reply = vi.hoisted(() => ({ value: null as unknown }));
const balances = { status: "ACTIVE", sections: [
  { id: "a", name: "Floor", type: "GA", price: "20", availableSeats: 6 },
  { id: "b", name: "Club", type: "GA", price: "35", availableSeats: 0 },
  { id: "c", name: "Balcony", type: "SEATED", price: null, availableSeats: 3 },
] };
vi.mock("urql", () => ({ useQuery: () => [{ data: reply.value === null ? { seatingPlan: balances } : reply.value === "null" ? null : reply.value === "waiting" ? undefined : reply.value }, refresh] }));
vi.mock("@/app/actions/orders", () => ({
  purchaseBuyer: async () => "buyer-1",
  createAutoAssignSeatedOrder: (...args: unknown[]) => order(...args),
}));
const plan = { id: "p", maxSeatsPerOrder: 5, sections: [
  { id: "a", type: "ga", price: "20" }, { id: "b", type: "ga", price: "35" }, { id: "c", type: "seated" },
] } as SeatingPlan;
const picker = <ZonePicker plan={plan} ticketId="t" limit={2} basePrice="40" />;
afterEach(() => { vi.useRealTimers(); balances.status = "ACTIVE"; reply.value = null; });

it("polls only counts and prices a mixed event without a seat grid", () => {
  vi.useFakeTimers();
  render(picker);
  expect(print(ZoneBalancesDocument)).not.toMatch(/\bseats\b/);
  expect(print(ZoneBalancesDocument)).toContain("availableSeats");
  expect(screen.getByRole("button", { name: /Club.*35.00.*Sold out/ })).toBeDisabled();
  expect(screen.getByRole("button", { name: /Floor.*20.00.*6 left/ })).toBeEnabled();
  fireEvent.change(screen.getByLabelText("Quantity"), { target: { value: "3" } });
  expect(screen.getByRole("alert")).toHaveTextContent(/buyer limit/);
  expect(screen.getByRole("button", { name: "Continue to order" })).toBeDisabled();
  fireEvent.click(screen.getByRole("button", { name: /Balcony.*40.00/ }));
  expect(screen.getByRole("button", { name: "Find Best Seats" })).toBeEnabled();
  expect(screen.queryByRole("grid")).toBeNull();
  vi.advanceTimersByTime(5000);
  expect(refresh).toHaveBeenCalledWith({ requestPolicy: "network-only" });
});

it("stops selling when paused", () => {
  balances.status = "ARCHIVED";
  render(picker);
  expect(screen.getByRole("status")).toHaveTextContent("Sales are paused");
  expect(screen.queryByLabelText("Quantity")).toBeNull();
});

it("adds up the amount shown for one place, and prints no price that makes no sense", () => {
  const stored = balances.sections;
  const zone = (id: string, price: string | null, availableSeats: number) => ({ id, name: "Zone " + id, type: "GA", price, availableSeats });
  balances.sections = [zone("a", "10.075", 6), zone("b", null, 4), zone("c", null, 0), zone("d", "24.755", 3)];
  try {
    render(<ZonePicker plan={plan} ticketId="t" basePrice="-5.00" />);
    const subtotal = () => screen.getByText("Subtotal").parentElement;
    expect(screen.getByRole("button", { name: /Zone a.*\$10\.08/ })).toBeEnabled();
    fireEvent.change(screen.getByLabelText("Quantity"), { target: { value: "3" } });
    expect(subtotal()).toHaveTextContent("$30.24");
    fireEvent.click(screen.getByRole("button", { name: /Zone d.*\$24\.76/ }));
    expect(subtotal()).toHaveTextContent("$24.76");
    fireEvent.click(screen.getByRole("button", { name: /Zone b.*—/ }));
    expect(subtotal()).toHaveTextContent("Subtotal—");
    expect(screen.getByRole("button", { name: /Zone c.*—.*Sold out/ })).toBeDisabled();
    expect(document.body).not.toHaveTextContent(/-5|NaN/);
  } finally {
    balances.sections = stored;
  }
});

it.each([
  ["Purchase limit exceeded for this ticket", /buyer limit/],
  ["Not enough seats are available in this section", /Too few places/],
  ["Seating plan is not active", /paused/],
  ["The total is too high for one order. An order can be at most $999,999.99, fees included. Choose fewer tickets.", /^The total is too high for one order\. Choose fewer places\.$/],
  ["Other buyers are taking these seats", /try again/],
])("explains %s", (message, expected) => expect(zoneRefusal(message)).toMatch(expected));

it("says that a refused total is too high, not to try again", async () => {
  order.mockResolvedValueOnce({ error: "The total is too high for one order. An order can be at most $999,999.99, fees included. Choose fewer tickets." });
  render(picker);
  fireEvent.click(screen.getByRole("button", { name: "Continue to order" }));
  await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent("The total is too high for one order. Choose fewer places."));
});

it.each(spoiled({
  "seatingPlan": "plan", "seatingPlan.status": 1, "seatingPlan.sections": "zones",
  "seatingPlan.sections.0.id": 1, "seatingPlan.sections.0.name": 1, "seatingPlan.sections.0.type": 1,
  "seatingPlan.sections.0.availableSeats": "6", "seatingPlan.sections.0.price": 20,
}).filter(([path, , value]) => value !== null || !path.endsWith("price")))(
  "offers nothing when the balances have %s %s", (path, _, value) => {
    reply.value = spoil({ seatingPlan: balances }, path, value);
    render(picker);
    expect(screen.getByRole("alert")).toHaveTextContent(/couldn’t be loaded/);
    expect(screen.getAllByRole("button").map(node => node.textContent)).toEqual(["Try again"]);
    expect(document.body).not.toHaveTextContent("$");
  });

it("sells a zone with a price of null at the price of the event", () => {
  reply.value = spoil({ seatingPlan: balances }, "seatingPlan.sections.0.price", null);
  render(picker);
  expect(screen.getByRole("button", { name: /Floor.*40.00.*6 left/ })).toBeEnabled();
  expect(screen.getByRole("button", { name: "Continue to order" })).toBeEnabled();
});

it.each(["", "free", "-5.00", "10000000000.00"])("does not sell a zone whose price is %j", price => {
  reply.value = spoil({ seatingPlan: balances }, "seatingPlan.sections.0.price", price);
  render(picker);
  // Another zone with places is offered first.
  expect(screen.getByRole("button", { name: "Find Best Seats" })).toBeEnabled();
  fireEvent.click(screen.getByRole("button", { name: /Floor.*—/ }));
  expect(screen.getByRole("alert")).toHaveTextContent(/price of this zone can’t be shown/);
  expect(screen.getByRole("button", { name: "Continue to order" })).toBeDisabled();
});

it("keeps saying that it is checking while there is no answer yet", () => {
  reply.value = "waiting";
  render(picker);
  expect(screen.getByRole("status")).toHaveTextContent("Checking availability");
});

it("ends an answer of no data in a message with a way to try again", () => {
  reply.value = "null";
  render(picker);
  expect(screen.queryByText(/checking availability/i)).toBeNull();
  expect(screen.getByRole("alert")).toHaveTextContent("Availability couldn’t be loaded.");
  expect(document.body).not.toHaveTextContent(/sold out/i);
  fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(refresh).toHaveBeenCalledWith({ requestPolicy: "network-only" });
});
