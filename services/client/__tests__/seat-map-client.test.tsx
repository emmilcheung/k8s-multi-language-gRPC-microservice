import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { spoil, spoiled } from "./spoil";
import SeatsPage from "@/app/tickets/[ticketId]/seats/page";
import { HoldSeatsDocument } from "@/lib/graphql/generated";

const hold = vi.fn();
const manual = vi.fn();
const auto = vi.fn();
const release = vi.fn();
const sections = [
  { id: "floor", name: "Floor", type: "seated", rowCount: 12, columnCount: 2, price: null },
  { id: "box", name: "Box", type: "seated", rowCount: 3, columnCount: 1, price: null },
];
const plan = { id: "plan", name: "Hall", status: "active", sections, maxSeatsPerOrder: 4, assignmentMode: "manual" };
const seat = (label: string, id = label) => ({ id, label, status: "AVAILABLE" });
// The order returned by older venue servers. Seat IDs are opaque to the map.
const floor = Array.from({ length: 12 }, (_, i) => String(i + 1)).sort()
  .flatMap((row) => [1, 2].map((col) => seat(`R${row}S${col}`, `id-${row}-${col}`)));
const data = { seatingPlan: { sections: [
  { id: "floor", seats: floor },
  { id: "box", seats: [seat("Z1"), seat("AA-1"), seat("A1")] },
] } };

vi.mock("next/headers", () => ({ cookies: async () => ({ get: () => ({ value: "buyer" }) }) }));
vi.mock("@/lib/graphql/execute", () => ({
  executeQuery: async () => ({ ticket: { id: "ticket", title: "Show", priceDecimal: basePrice.value, seatingPlan: { id: "plan" } } }),
}));
const basePrice = vi.hoisted(() => ({ value: "20" }));
const tiers = vi.hoisted(() => ({ value: [] as { id: string; price: string }[] }));
const readPlan = vi.hoisted(() => vi.fn());
const reply = vi.hoisted(() => ({ value: null as unknown }));
/** The answer `data: null`. */
const NO_DATA = vi.hoisted(() => Symbol("null data"));
// What the server answers to the next request for availability.
const upcoming = vi.hoisted(() => ({ value: undefined as unknown }));
vi.mock("@/lib/api", async () => ({ ...(await vi.importActual<object>("@/lib/api")), serverApi: readPlan }));
vi.mock("@/app/actions/venues", () => ({ fetchPriceTiers: async () => tiers.value }));
vi.mock("@/app/_lib/urql-client", () => ({ UrqlProvider: ({ children }: React.PropsWithChildren) => children }));
vi.mock("urql", async () => {
  const { useState } = await vi.importActual<typeof import("react")>("react");
  return {
    useQuery: () => {
      const [, redraw] = useState(0);
      const [context, setContext] = useState({});
      const refetch = (sent: object) => {
        if (upcoming.value === undefined) return;
        setContext(sent);
        reply.value = upcoming.value;
        upcoming.value = undefined;
        redraw(n => n + 1);
      };
      const answer = reply.value === null ? data : reply.value === NO_DATA ? null : reply.value;
      return [{ data: answer, operation: { context } }, refetch];
    },
    useMutation: (doc: unknown) => [{}, doc === HoldSeatsDocument ? hold : release],
  };
});
vi.mock("@/app/actions/orders", () => ({
  purchaseBuyer: async () => "buyer-1",
  createManualSeatedOrder: (...args: unknown[]) => manual(...args),
  createAutoAssignSeatedOrder: (...args: unknown[]) => auto(...args),
}));

async function openMap() {
  render(await SeatsPage({ params: Promise.resolve({ ticketId: "ticket" }) }));
}
const buttons = () => within(screen.getByRole("grid")).getAllByRole("button");
beforeEach(() => {
  vi.clearAllMocks();
  plan.assignmentMode = "manual";
  readPlan.mockImplementation(async () => plan);
  basePrice.value = "20";
  tiers.value = [];
  reply.value = null;
  upcoming.value = undefined;
  hold.mockImplementation(async ({ seatIds }) => ({ data: { holdSeats: { held: seatIds } } }));
  manual.mockResolvedValue({});
  auto.mockResolvedValue({});
});
afterEach(cleanup);

it("holds and submits the second row of a twelve-row map by its stored seat ID", async () => {
  await openMap();
  const seats = buttons();
  fireEvent.click(seats[2]);
  await waitFor(() => expect(hold).toHaveBeenCalledWith({ planId: "plan", seatIds: ["id-2-1"] }));
  for (let row = 1; row <= 12; row++) {
    expect(seats[2 * row - 2]).toHaveAccessibleName(new RegExp(`Seat R${row}S1,`));
  }
  expect(screen.getByRole("listitem")).toHaveTextContent("Floor · Seat R2S1");
  fireEvent.click(screen.getByRole("button", { name: "Reserve 1 Seat" }));
  await waitFor(() => expect(manual).toHaveBeenCalledOnce());
  expect(manual.mock.calls[0][3].get("seatIds")).toBe('["id-2-1"]');
});

it("keeps names across sections and preserves lexical letter rows beyond Z", async () => {
  await openMap();
  fireEvent.click(buttons()[18]);
  fireEvent.click(screen.getByRole("button", { name: /Box/ }));
  expect(screen.getByRole("listitem")).toHaveTextContent("Floor · Seat R10S1");
  expect(buttons().map((button) => button.getAttribute("aria-label"))).toEqual([
    "Seat A1, available", "Seat AA-1, available", "Seat Z1, available",
  ]);
  fireEvent.click(buttons()[1]);
  await waitFor(() => expect(hold).toHaveBeenLastCalledWith({ planId: "plan", seatIds: ["AA-1"] }));
  expect(screen.getAllByRole("listitem")[1]).toHaveTextContent("Box · Seat AA-1");
});

it("offers the same numbered map in automatic mode and submits only section and quantity", async () => {
  plan.assignmentMode = "auto";
  await openMap();
  expect(buttons()[2]).toHaveAccessibleName("Seat R2S1, available");
  fireEvent.click(buttons()[2]);
  expect(hold).not.toHaveBeenCalled();
  fireEvent.change(screen.getByLabelText("Number of seats"), { target: { value: "2" } });
  fireEvent.click(screen.getByRole("button", { name: "Find Best Seats" }));
  await waitFor(() => expect(auto).toHaveBeenCalledOnce());
  expect(Object.fromEntries(auto.mock.calls[0][3])).toEqual({
    sectionId: "floor", quantity: "2", buyer: "buyer-1", idempotencyKey: expect.any(String),
  });
});

it.each([true, false])("groups blank seats in numeric rows (mixed labels: %s)", async (mixed) => {
  const section = data.seatingPlan.sections[0];
  const original = section.seats;
  section.seats = [[10, 1], [2, 2], [2, 1]].map(([row, columnNumber]) => ({
    ...seat(mixed && columnNumber === 1 ? `R${row}S1` : "", `${row}-${columnNumber}`),
    rowLabel: `R${row}`, columnNumber,
  }));
  try {
    await openMap();
    const [first, second, last] = buttons();
    expect(first).toHaveAccessibleName(mixed ? "Seat R2S1, available" : "Seat R2·1, available");
    expect(second).toHaveAccessibleName("Seat R2·2, available");
    expect(second.parentElement).toBe(first.parentElement);
    expect(last).toHaveAccessibleName(mixed ? "Seat R10S1, available" : "Seat R10·1, available");
  } finally {
    section.seats = original;
  }
});

it("names blank seats by stored coordinates and submits the corresponding ID", async () => {
  const original = data.seatingPlan.sections[0].seats;
  data.seatingPlan.sections[0].seats = [12, 2].map((columnNumber) => ({
    ...seat(columnNumber === 2 ? "" : "  ", `legacy-${columnNumber}`),
    rowLabel: "AA", columnNumber,
  }));
  try {
    await openMap();
    const seats = buttons();
    for (const [index, label] of ["AA·2", "AA·12"].entries()) {
      expect(seats[index]).toHaveTextContent(label);
      expect(seats[index]).toHaveAccessibleName(`Seat ${label}, available`);
      expect(seats[index]).toHaveAttribute("title", label);
    }
    fireEvent.click(seats[1]);
    await waitFor(() => expect(hold).toHaveBeenCalledWith({ planId: "plan", seatIds: ["legacy-12"] }));
    expect(screen.getByRole("listitem")).toHaveTextContent("Floor · Seat AA·12");
    expect(screen.getByRole("button", { name: "Remove Floor · Seat AA·12" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Reserve 1 Seat" }));
    await waitFor(() => expect(manual).toHaveBeenCalled());
    expect(manual.mock.calls[0][3].get("seatIds")).toBe('["legacy-12"]');
  } finally {
    data.seatingPlan.sections[0].seats = original;
  }
});

it("groups custom and blank labels by stored row before letter rows", async () => {
  const section = data.seatingPlan.sections[0];
  const original = section.seats;
  const physicalSeat = (label: string, rowLabel: string, columnNumber: number) => ({
    ...seat(label, rowLabel + "-" + columnNumber), rowLabel, columnNumber,
  });
  section.seats = [
    physicalSeat("A-1", "A", 1),
    physicalSeat("R10S1", "R10", 1),
    physicalSeat("", "R2", 2),
    physicalSeat("Box-1", "R2", 1),
  ];
  try {
    await openMap();
    const [box, blank, tenth, letter] = buttons();
    expect(box).toHaveAccessibleName("Seat Box-1, available");
    expect(box).toHaveTextContent(/^1$/);
    expect(blank).toHaveAccessibleName("Seat R2·2, available");
    expect(blank.parentElement).toBe(box.parentElement);
    expect(tenth).toHaveAccessibleName("Seat R10S1, available");
    expect(letter).toHaveAccessibleName("Seat A-1, available");
  } finally {
    section.seats = original;
  }
});

type Priced = { price?: string; priceTierId?: string };
it.each<[string, Priced, Priced, string, string]>([
  // Event price, prices of Floor and Box, then the total of two Floor seats and of those with a Box seat.
  ["1.005", {}, { price: "24.755" }, "$2.02", "$26.78"],
  ["0", { price: "10.075" }, { priceTierId: "vip" }, "$20.16", "$45.15"],
  ["-5.00", { price: "10.00" }, {}, "$20.00", "—"],
  ["20", { price: "-5.00" }, {}, "—", "—"],
  ["20", { priceTierId: "gone" }, {}, "—", "—"],
])("adds up seats at the amount an order records (event price %s)", async (price, floorPrice, boxPrice, floorTotal, total) => {
  basePrice.value = price;
  tiers.value = [{ id: "vip", price: "24.985" }];
  readPlan.mockResolvedValue({ ...plan, sections: [{ ...sections[0], ...floorPrice }, { ...sections[1], ...boxPrice }] });
  await openMap();
  fireEvent.click(buttons()[0]);
  fireEvent.click(buttons()[1]);
  const sum = () => [...document.querySelectorAll(".font-mono")].map(node => node.textContent);
  await waitFor(() => expect(sum()).toContain(floorTotal));
  fireEvent.click(screen.getByRole("button", { name: /Box/ }));
  fireEvent.click(buttons()[0]);
  await waitFor(() => expect(sum()).toContain(total));
  expect(document.body).not.toHaveTextContent(/\$-|NaN/);
});

it.each([[null], [{}], [[]], ["<html>"]])("does not call sales paused on an answer that is no plan: %j", async (answer) => {
  readPlan.mockResolvedValue(answer);
  await openMap();
  expect(screen.getByText("Seating plan unavailable")).toBeInTheDocument();
  expect(document.body).not.toHaveTextContent(/not active|paused/);
});

const priced = { ...plan, sections: sections.map(section => ({ ...section, price: "30.00", priceTierId: "vip" })) };
it.each(["manual", "auto", "zones"].flatMap(mode => spoiled({
  "status": 1, "name": 1, "assignmentMode": 1, "maxSeatsPerOrder": "4", "sections": "floor",
  "sections.0.id": 1, "sections.0.name": 1, "sections.0.type": 1, "sections.0.price": 30, "sections.0.priceTierId": 1,
}).filter(([path, sent]) => !(path === "sections.0.price" && sent === "null") && !(path === "sections.0.priceTierId" && sent === "missing"))
  .map(row => [mode, ...row] as const)))("opens no sale (%s) on a plan that has %s %s", async (mode, path, _, value) => {
  const sold = mode === "zones" ? { ...priced, assignmentMode: "auto", sections: priced.sections.map(s => ({ ...s, type: "ga" })) }
    : { ...priced, assignmentMode: mode };
  readPlan.mockResolvedValue(spoil(sold, path, value));
  await openMap();
  expect(screen.getByText("Seating plan unavailable")).toBeInTheDocument();
  expect(screen.queryByRole("button")).toBeNull();
  expect(document.body).not.toHaveTextContent("$");
});

it.each(["manual", "auto"].flatMap(mode => spoiled({
  "seatingPlan": "plan", "seatingPlan.sections": "floor", "seatingPlan.sections.0.id": 1, "seatingPlan.sections.0.seats": "all",
  "seatingPlan.sections.0.seats.0.id": 1, "seatingPlan.sections.0.seats.0.label": 1, "seatingPlan.sections.0.seats.0.status": "FREE",
}).map(row => [mode, ...row] as const)))("shows no seats (%s) when their state has %s %s", async (mode, path, _, value) => {
  plan.assignmentMode = mode;
  reply.value = spoil(data, path, value);
  await openMap();
  expect(screen.getByText(/could not load seat availability/i)).toBeInTheDocument();
  expect(screen.queryByRole("grid")).toBeNull();
  if (mode === "manual") {
    for (const button of screen.getAllByRole("button", { name: /reserve/i })) expect(button).toBeDisabled();
  }
});

it.each([["-5.00", {}], ["20", { price: "free" }], ["20", { price: "10000000000.00" }], ["20", { priceTierId: "gone" }]])(
  "reserves no seats at a price that cannot be shown (event price %s, section %j)", async (price, own) => {
    basePrice.value = price;
    for (const mode of ["manual", "auto"]) {
      readPlan.mockResolvedValue({ ...plan, assignmentMode: mode, sections: [{ ...sections[0], ...own }] });
      await openMap();
      if (mode === "manual") {
        fireEvent.click(buttons()[0]);
        await waitFor(() => expect(hold).toHaveBeenCalled());
      }
      await waitFor(() => expect(screen.getAllByText(/price can’t be shown right now/i)).not.toHaveLength(0));
      const submits = screen.getAllByRole("button", { name: mode === "manual" ? /^reserve/i : /find (best )?seats/i });
      expect(submits).toHaveLength(2);
      for (const button of submits) expect(button).toBeDisabled();
      cleanup();
    }
  });

it.each(["manual", "auto"])("shows why an order was refused when its total is too high (%s)", async (mode) => {
  const error = "The total is too high for one order. An order can be at most $999,999.99, fees included. Choose fewer tickets.";
  plan.assignmentMode = mode;
  manual.mockResolvedValue({ error });
  auto.mockResolvedValue({ error });
  await openMap();
  if (mode === "manual") {
    fireEvent.click(buttons()[2]);
    await waitFor(() => expect(hold).toHaveBeenCalled());
  }
  fireEvent.click(screen.getByRole("button", { name: mode === "manual" ? "Reserve 1 Seat" : "Find Best Seats" }));
  await waitFor(() => expect(screen.getAllByText(error)).not.toHaveLength(0));
});

const answerWith = (...statuses: [id: string, status: string][]) => {
  const answer = structuredClone(data);
  for (const [id, status] of statuses) answer.seatingPlan.sections[0].seats.find(s => s.id === id)!.status = status;
  return answer;
};
const FIRST = "id-1-1";
const SECOND = "id-1-2";

/** Holds the first two seats and has the order for them refused. */
async function refusedOrder(answer: unknown, error = "[GraphQL] The total is too high for one order. Choose fewer tickets.") {
  hold.mockImplementation(async ({ seatIds }) => ({ data: { holdSeats: {
    held: seatIds, expiresAt: new Date(Date.now() + 600_000).toISOString(),
  } } }));
  manual.mockImplementation(async () => {
    upcoming.value = answer;
    return { error };
  });
  await openMap();
  fireEvent.click(buttons()[0]);
  await waitFor(() => expect(hold).toHaveBeenCalledTimes(1));
  fireEvent.click(buttons()[1]);
  await waitFor(() => expect(hold).toHaveBeenCalledTimes(2));
  await screen.findByText("Holding seats");
  fireEvent.click(screen.getByRole("button", { name: "Reserve 2 Seats" }));
  await waitFor(() => expect(screen.getAllByText(error)).not.toHaveLength(0));
}
const ribbon = () => screen.queryByText("Holding seats")?.parentElement;

it("ends the countdown once a refused order has freed the seats, and lets the buyer choose again", async () => {
  await refusedOrder(answerWith());
  await waitFor(() => expect(ribbon()).toBeUndefined());
  expect(screen.getByText("No seats selected")).toBeInTheDocument();
  expect(screen.getAllByText(/total is too high/)).not.toHaveLength(0);
  expect(release).not.toHaveBeenCalled();
  fireEvent.click(buttons()[0]);
  await waitFor(() => expect(hold).toHaveBeenCalledTimes(3));
  expect(await screen.findByText("Holding seats")).toBeInTheDocument();
  expect(screen.getByText("1 seat selected")).toBeInTheDocument();
});

it.each([
  ["still held", "HELD"],
  // A lost answer: the order may exist.
  ["reserved", "RESERVED"],
])("keeps the countdown and the selection when seats are %s after a refusal", async (_, status) => {
  await refusedOrder(answerWith([FIRST, status], [SECOND, status]));
  await act(async () => {});
  expect(ribbon()).toHaveTextContent(/10:00|09:5\d/);
  expect(screen.getByText("2 seats selected")).toBeInTheDocument();
});

it("keeps the countdown for the seat that is still held when another one was freed", async () => {
  await refusedOrder(answerWith([FIRST, "HELD"]));
  expect(await screen.findByText("1 seat selected")).toBeInTheDocument();
  expect(screen.getByRole("listitem")).toHaveTextContent("Seat R1S1");
  expect(ribbon()).toHaveTextContent(/10:00|09:5\d/);
});

it.each([["no new answer", undefined], ["an unreadable answer", { seatingPlan: null }]])(
  "does not say that nothing is held after %s", async (_, answer) => {
    await refusedOrder(answer);
    expect(ribbon()).toHaveTextContent(/10:00|09:5\d/);
    expect(screen.getByText("2 seats selected")).toBeInTheDocument();
  });

it("ends the countdown when a later answer shows the seats as free", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  try {
    // The request timed out, so the server may still be at work.
    await refusedOrder(answerWith([FIRST, "RESERVED"], [SECOND, "RESERVED"]), "[Network] operation aborted");
    await act(async () => {});
    expect(ribbon()).toBeDefined();
    upcoming.value = answerWith();
    await act(() => vi.advanceTimersByTimeAsync(5000));
    expect(ribbon()).toBeUndefined();
    expect(screen.getByText("No seats selected")).toBeInTheDocument();
  } finally {
    vi.useRealTimers();
  }
});

it("says that availability could not be read when the answer is empty", async () => {
  reply.value = { seatingPlan: null };
  await openMap();
  expect(screen.getByText(/could not load seat availability/i)).toBeInTheDocument();
});

it.each(["manual", "auto"])("offers a retry and no spinner when the whole answer is null (%s)", async (mode) => {
  plan.assignmentMode = mode;
  reply.value = NO_DATA;
  await openMap();
  expect(screen.getByText(/could not load seat availability/i)).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Retry" })).toBeInTheDocument();
  expect(document.querySelector(".animate-spin")).toBeNull();
  expect(document.body).not.toHaveTextContent(/sold out/i);
});

it("shows no total once the last answer lacks a selected seat", async () => {
  await openMap();
  fireEvent.click(buttons()[0]);
  fireEvent.click(buttons()[1]);
  const answer = structuredClone(data);
  answer.seatingPlan.sections[0].seats = answer.seatingPlan.sections[0].seats.filter(s => s.id !== SECOND);
  reply.value = answer;
  fireEvent.click(screen.getByRole("button", { name: /Box/ }));
  expect(screen.getByText("Total").parentElement).toHaveTextContent("—");
  for (const button of screen.getAllByRole("button", { name: /^reserve/i })) expect(button).toBeDisabled();
});
