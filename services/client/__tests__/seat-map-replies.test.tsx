/**
 * Holds, releases and availability answers can arrive in any order. These run
 * the real urql client, with a server whose replies the test hands out.
 */
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { Client, Provider, cacheExchange, fetchExchange } from "urql";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { SeatMapClient } from "@/components/seat-map-client";
import { fakeIndexedDB } from "./fake-indexeddb";

const manual = vi.hoisted(() => vi.fn());
vi.mock("@/app/actions/orders", () => ({ purchaseBuyer: async () => "buyer-1", createManualSeatedOrder: manual, createAutoAssignSeatedOrder: vi.fn() }));

type Kind = "availability" | "hold" | "release";
type Call = { kind: Kind; seatIds: string[]; reply: (body: object) => void; done: boolean };
let calls: Call[] = [];

const fakeFetch: typeof fetch = (_, init) => new Promise((resolve, reject) => {
  const { query, variables } = JSON.parse(String(init?.body)) as { query: string; variables: { seatIds?: string[] } };
  const call: Call = {
    kind: query.includes("releaseSeats") ? "release" : query.includes("holdSeats") ? "hold" : "availability",
    seatIds: variables.seatIds ?? [],
    done: false,
    reply: body => { call.done = true; resolve(Response.json(body)); },
  };
  init?.signal?.addEventListener("abort", () => { call.done = true; reject(new DOMException("aborted", "AbortError")); });
  calls.push(call);
});

const A = "a";
const B = "b";
const answer = (a: string, b: string) => ({ data: { seatingPlan: {
  __typename: "SeatingPlan", id: "p", status: "ACTIVE", assignmentMode: "MANUAL",
  sections: [{
    __typename: "Section", id: "f", name: "Floor", type: "SEATED", price: "10.00",
    availableSeats: 2, capacity: 2, rows: 1, columns: 2,
    seats: [[A, a], [B, b]].map(([id, status], i) => (
      { __typename: "Seat", id, label: `R1S${i + 1}`, rowLabel: "R1", columnNumber: i + 1, status })),
  }],
} } });
const free = answer("AVAILABLE", "AVAILABLE");
const refusal = { errors: [{ message: "Seat is taken" }] };

/** Lets replies and what follows from them take effect. */
const settle = (ms = 0) => act(() => vi.advanceTimersByTimeAsync(ms));
const waiting = (kind: Kind) => calls.filter(call => call.kind === kind && !call.done);

async function send(kind: Kind, body: object, which: "first" | "last" = "first") {
  const call = waiting(kind).at(which === "first" ? 0 : -1);
  if (!call) throw new Error(`No ${kind} request is waiting`);
  call.reply(body);
  await settle();
}
const held = (which: "first" | "last" = "first", minutes = 10) => {
  const call = waiting("hold").at(which === "first" ? 0 : -1)!;
  return send("hold", { data: { holdSeats: {
    __typename: "HoldResult", held: call.seatIds, expiresAt: new Date(Date.now() + minutes * 60_000).toISOString(),
  } } }, which);
};
const released = () => send("release", { data: { releaseSeats: true } });

const seat = (id: string) => screen.getAllByRole("button").find(button => {
  const name = button.getAttribute("aria-label") ?? button.textContent ?? "";
  return !name.startsWith("Remove") && name.includes(id === A ? "R1S1" : "R1S2");
})!;
async function click(id: string) {
  fireEvent.click(seat(id));
  await settle();
}
const chosen = () => screen.queryAllByRole("listitem").map(item => item.textContent?.includes("R1S1") ? A : B).sort();
const countdown = () => screen.queryByText("Holding seats") !== null;

async function open() {
  const client = new Client({ url: "http://seats.test/graphql", preferGetMethod: false, fetch: fakeFetch, exchanges: [cacheExchange, fetchExchange] });
  render(
    <Provider value={client}>
      <SeatMapClient ticketId="t" planId="p" basePrice="10.00" plan={{
        id: "p", ticketId: "t", name: "P", status: "active", assignmentMode: "manual", maxSeatsPerOrder: 4,
        sections: [{ id: "f", name: "Floor", type: "seated", price: "10.00" }],
      } as never} />
    </Provider>,
  );
  await settle();
  await send("availability", free);
}
/** Has the order for the chosen seats refused. The availability request that follows stays unanswered. */
async function refuse() {
  fireEvent.click(screen.getByRole("button", { name: /^Reserve \d Seats?$/ }));
  await settle();
  expect(waiting("availability")).not.toHaveLength(0);
}
async function holding(...ids: string[]) {
  await open();
  for (const id of ids) {
    await click(id);
    await held();
  }
}
/** The next poll, sent and answered. */
async function poll(body: object) {
  await settle(5000);
  await send("availability", body, "last");
}

beforeEach(() => {
  calls = [];
  vi.useFakeTimers();
  // As every browser has; without it an order waits a moment before it is sent.
  vi.stubGlobal("indexedDB", fakeIndexedDB());
  manual.mockResolvedValue({ error: "Refused" });
});
afterEach(async () => {
  // React holds back all action results while any is pending, also in the next test.
  while (calls.some(call => !call.done)) {
    for (const call of calls) if (!call.done) call.reply({ data: null });
    await settle();
  }
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

it("lets a seat that was given back leave with its countdown", async () => {
  await holding(A);
  await refuse();
  await send("availability", free);
  expect(chosen()).toEqual([]);
  expect(countdown()).toBe(false);
  expect(waiting("release")).toHaveLength(0);
});

it("keeps a seat chosen again when the older answer comes before its hold", async () => {
  await holding(A);
  await refuse();
  await click(A);
  await released();
  await click(A);
  await send("availability", free);
  expect(chosen()).toEqual([A]);
  await held();
  expect(chosen()).toEqual([A]);
  expect(countdown()).toBe(true);
});

it("keeps a seat chosen again when the older answer comes after its hold", async () => {
  await holding(A);
  await refuse();
  await click(A);
  await released();
  await click(A);
  await held();
  await send("availability", free);
  expect(chosen()).toEqual([A]);
  expect(countdown()).toBe(true);
  // A later request has seen this hold, so its answer counts.
  await poll(free);
  expect(chosen()).toEqual([]);
  expect(countdown()).toBe(false);
});

it("leaves a removed seat alone when the answer comes before the release reply", async () => {
  await holding(A);
  await refuse();
  await click(A);
  await send("availability", free);
  await released();
  expect(chosen()).toEqual([]);
  expect(countdown()).toBe(false);
  expect(waiting("release")).toHaveLength(0);
});

it("gives back one seat of two and keeps the one chosen again", async () => {
  await holding(A, B);
  await refuse();
  await click(A);
  await released();
  await click(A);
  await send("availability", free);
  expect(chosen()).toEqual([A]);
  expect(countdown()).toBe(false);
  await held();
  expect(chosen()).toEqual([A]);
  expect(countdown()).toBe(true);
});

it("keeps the countdown of a seat held again while the other one is given back", async () => {
  await holding(A, B);
  await refuse();
  await click(A);
  await released();
  await click(A);
  await held();
  await send("availability", free);
  expect(chosen()).toEqual([A]);
  expect(countdown()).toBe(true);
});

it.each([["free", "AVAILABLE", [A]], ["held", "HELD", [A, B]]] as const)(
  "judges a hold confirmed after the request only by a later answer: %s", async (_, status, left) => {
    await holding(A);
    await refuse();
    await send("availability", answer("HELD", "AVAILABLE"));
    await click(B);
    await settle(5000);
    await held();
    await send("availability", answer("HELD", "AVAILABLE"), "last");
    expect(chosen()).toEqual([A, B]);
    await poll(answer("HELD", status));
    expect(chosen()).toEqual(left);
    expect(countdown()).toBe(true);
  });

it.each([
  ["refusal", refusal],
  ["success", null],
])("ignores the %s of an earlier hold request for a seat chosen again", async (_, body) => {
  await open();
  await click(A);
  await click(A);
  await click(A);
  if (body) await send("hold", body);
  else await held("first", 1);
  expect(chosen()).toEqual([A]);
  expect(countdown()).toBe(false);
  expect(screen.queryByText("Seat is taken")).toBeNull();
  await held();
  await released();
  expect(chosen()).toEqual([A]);
  expect(countdown()).toBe(true);
});

it("ignores an earlier hold reply that comes after the new one", async () => {
  await open();
  await click(A);
  await click(A);
  await click(A);
  await held("last");
  await send("hold", refusal);
  await released();
  expect(chosen()).toEqual([A]);
  expect(countdown()).toBe(true);
});

it("does not mark a removed seat as held when its hold succeeds after the release", async () => {
  await holding(B);
  await click(A);
  await click(A);
  await released();
  await held();
  expect(chosen()).toEqual([B]);
  // A seat taken for held by mistake could not be chosen.
  await click(A);
  expect(chosen()).toEqual([A, B]);
});

it("keeps a new hold when the release of the old one is answered last", async () => {
  await open();
  await click(A);
  await click(A);
  await click(A);
  await held("last");
  await released();
  // The first hold request is answered at last; a refusal shows only then.
  await held();
  await refuse();
  // Still the buyer's: the answer is judged, and this one says so.
  await send("availability", answer("HELD", "AVAILABLE"), "last");
  expect(chosen()).toEqual([A]);
  expect(countdown()).toBe(true);
  await poll(free);
  expect(chosen()).toEqual([]);
  expect(countdown()).toBe(false);
});

it("removes only the newly chosen seat when its hold is refused", async () => {
  await holding(A, B);
  await refuse();
  await click(A);
  await released();
  await click(A);
  await send("hold", refusal);
  await send("availability", answer("AVAILABLE", "HELD"), "last");
  expect(chosen()).toEqual([B]);
  expect(countdown()).toBe(true);
});

it.each([1, 2])("is not undone by replies that come after the countdown of %i seat(s) ends", async count => {
  await open();
  for (const id of [A, B].slice(0, count)) {
    await click(id);
    await held("first", 1);
  }
  await refuse();
  await settle(61_000);
  expect(chosen()).toEqual([]);
  expect(countdown()).toBe(false);
  if (waiting("availability").length) await send("availability", free, "last");
  expect(chosen()).toEqual([]);
  expect(countdown()).toBe(false);
  // Chosen afresh, the seat is a new hold.
  await poll(free);
  await click(A);
  await held();
  expect(chosen()).toEqual([A]);
  expect(countdown()).toBe(true);
});

it.each([
  ["no data", { errors: [{ message: "venue-service is down" }] }],
  ["data beside the error", { ...free, errors: [{ message: "partly failed" }] }],
])("clears nothing on an error reply with %s", async (_, body) => {
  await holding(A, B);
  await refuse();
  await send("availability", body, "last");
  expect(countdown()).toBe(body !== null);
  await poll(answer("HELD", "HELD"));
  expect(chosen()).toEqual([A, B]);
  expect(countdown()).toBe(true);
});
