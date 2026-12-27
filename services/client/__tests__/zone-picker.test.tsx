import { fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { print } from "graphql";
import { ZonePicker, zoneRefusal } from "@/components/zone-picker";
import { ZoneBalancesDocument } from "@/lib/graphql/generated";
import type { SeatingPlan } from "@/lib/types";

const refresh = vi.fn();
const order = vi.fn();
const balances = { status: "ACTIVE", sections: [
  { id: "a", name: "Floor", availableSeats: 6 },
  { id: "b", name: "Club", availableSeats: 0 },
  { id: "c", name: "Balcony", availableSeats: 3 },
] };
vi.mock("urql", () => ({ useQuery: () => [{ data: { seatingPlan: balances } }, refresh] }));
vi.mock("next/navigation", () => ({ useRouter: () => ({ refresh: vi.fn() }) }));
vi.mock("@/app/actions/orders", () => ({
  createAutoAssignSeatedOrder: (...args: unknown[]) => order(...args),
}));
const plan = { id: "p", maxSeatsPerOrder: 5, sections: [
  { id: "a", type: "ga", price: "20" }, { id: "b", type: "ga", price: "35" }, { id: "c", type: "seated" },
] } as SeatingPlan;
const picker = <ZonePicker plan={plan} ticketId="t" limit={2} basePrice="40" priceTiers={[]} />;
afterEach(() => { vi.useRealTimers(); balances.status = "ACTIVE"; });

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

it.each([
  ["Purchase limit exceeded for this ticket", /buyer limit/],
  ["Not enough seats are available in this section", /Too few places/],
  ["Seating plan is not active", /paused/],
  ["Other buyers are taking these seats", /try again/],
])("explains %s", (message, expected) => expect(zoneRefusal(message)).toMatch(expected));
