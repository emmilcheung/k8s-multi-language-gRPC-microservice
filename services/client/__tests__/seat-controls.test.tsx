import { ReplacePlanButton } from "@/components/replace-plan-button";
import { fireEvent, render, screen } from "@testing-library/react";
import { it, expect, vi } from "vitest";
import { DraftEditor } from "@/components/draft-editor";
import { SeatMapClient } from "@/components/seat-map-client";
import { SeatGrid } from "@/components/system/seat-grid";
import { saveDraft } from "@/app/actions/draft-plan";
import { restore } from "@/lib/draft-plan";
import { serverApi } from "@/lib/api";
import type { SeatingPlan, Section } from "@/lib/types";

vi.mock("@/lib/api", async () => ({
  ...(await import("@/lib/api-error")),
  serverApi: vi.fn(),
}));
vi.mock("@/app/actions/orders", () => ({
  createManualSeatedOrder: vi.fn(),
  createAutoAssignSeatedOrder: vi.fn(),
}));
vi.mock("urql", () => ({
  useQuery: () => [
    { data: { seatingPlan: { sections: [{ id: "a", seats }] } } },
    vi.fn(),
  ],
  useMutation: () => [{}, vi.fn()],
}));
const api = vi.mocked(serverApi);
const plan = {
  id: "p",
  name: "Hall",
  pricingMode: "section",
  status: "active",
} as SeatingPlan;
const section: Section = {
  id: "a",
  name: "Front",
  type: "seated",
  rowCount: 2,
  columnCount: 2,
  price: "0.00",
};
const saved = { plan, sections: [section] };
const seats = ["AVAILABLE", "RESERVED", "BLOCKED", "SOLD"].map((status, i) => ({
  id: "s" + i,
  label: "Box-" + i,
  rowLabel: i < 2 ? "A" : "B",
  columnNumber: (i % 2) + 1,
  status,
}));
it.each(["active", "inactive"] as const)(
  "locks pricing and type on %s plans but prices new zones",
  (status) => {
    render(<DraftEditor {...saved} plan={{ ...plan, status }} />);
    expect(screen.getByLabelText("Pricing")).toBeDisabled();
    expect(screen.getByLabelText("Zone type")).toBeDisabled();
    expect(screen.getByLabelText("Zone price ($)")).toBeDisabled();
    fireEvent.click(screen.getByText("Duplicate"));
    expect(screen.getByLabelText("Zone price ($)")).toBeEnabled();
    expect(screen.getByLabelText("Zone price ($)")).toHaveValue("0.00");
  },
);
it("uses the physical size and reports skipped seats after reducing an active section", async () => {
  api
    .mockReset()
    .mockResolvedValueOnce(plan)
    .mockResolvedValueOnce({ sections: [section] })
    .mockResolvedValueOnce({ ...section, skipped: [seats[3]] })
    .mockResolvedValueOnce(plan);
  const result = await saveDraft(
    saved,
    [{ ...restore(saved)[0], rowCount: 1 }],
    "section",
    false,
  );
  expect(result.error).toBe("");
  expect(result.zones[0].rowCount).toBe(2);
  expect(result.saved.sections).toEqual([section]);
  expect(result.notice).toContain("Box-3");
  expect(JSON.parse(String(api.mock.calls[2][1]?.body))).toEqual({
    rowCount: 1,
  });
});
it("shows protected seats and reports skipped labels when closing a draft zone", async () => {
  api
    .mockReset()
    .mockResolvedValueOnce(seats)
    .mockResolvedValueOnce({ changed: 1, skipped: [seats[1]] })
    .mockResolvedValueOnce(seats);
  render(<DraftEditor {...saved} plan={{ ...plan, status: "draft" }} />);
  fireEvent.click(screen.getByText("Manage seats"));
  expect(await screen.findByLabelText("Box-1 · RESERVED")).toBeDisabled();
  fireEvent.click(screen.getByText("Close zone"));
  expect(await screen.findByText(/Skipped.*Box-1/)).toBeVisible();
  expect(api.mock.calls[1]).toEqual([
    "/api/seating-plans/p/sections/a/seats",
    { method: "PATCH", body: JSON.stringify({ closed: true, all: true }) },
  ]);
});
it("disables blocked seats with their API label", () => {
  render(
    <SeatGrid
      seats={[
        { id: "x", row: "A", number: "1", label: "Box-1", status: "blocked" },
      ]}
    />,
  );
  expect(
    screen.getByRole("button", {
      name: "Seat Box-1, blocked",
      description: "Box-1",
    }),
  ).toBeDisabled();
});
it("preserves legacy nodes and absent nodes when moving another zone", async () => {
  const node = {
    id: "a",
    position: { x: 10, y: 10 },
    data: { rowOffsets: { 1: 5 } },
  };
  const live = {
    plan: { ...plan, layoutJson: { nodes: [node] } },
    sections: [section, { ...section, id: "b" }, { ...section, id: "c" }],
  };
  api
    .mockReset()
    .mockResolvedValueOnce(live.plan)
    .mockResolvedValueOnce({ sections: live.sections })
    .mockResolvedValueOnce(live.plan);
  const zones = restore(live);
  zones[2].box.y += 20;
  expect((await saveDraft(live, zones, "section", false)).error).toBe("");
  expect(
    JSON.parse(String(api.mock.calls[2][1]?.body)).layoutJson.nodes,
  ).toEqual([node, expect.objectContaining({ id: "c" })]);
});
it("closes only rows 2 through 4 of a twelve-row zone", async () => {
  const rows = Array.from({ length: 12 }, (_, i) => ({
    id: `seat-${i + 1}`,
    label: `R${i + 1}S1`,
    rowLabel: `R${i + 1}`,
    columnNumber: 1,
    status: "AVAILABLE",
  }));
  api.mockReset().mockResolvedValueOnce(rows)
    .mockResolvedValueOnce({ changed: 3, skipped: [] })
    .mockResolvedValueOnce(rows);
  render(<DraftEditor {...saved} sections={[{ ...section, rowCount: 12, columnCount: 1 }]} />);
  fireEvent.click(screen.getByText("Manage seats"));
  fireEvent.click(await screen.findByText("Select range"));
  fireEvent.click(screen.getByLabelText("R2S1 · AVAILABLE"));
  fireEvent.click(screen.getByLabelText("R4S1 · AVAILABLE"));
  fireEvent.click(screen.getByText("Close selected"));
  expect(await screen.findByText(/3 seats closed/)).toBeVisible();
  expect(JSON.parse(String(api.mock.calls[1][1]?.body))).toEqual({
    closed: true,
    seatIds: ["seat-2", "seat-3", "seat-4"],
  });
});

it("reopens a range by server seat IDs", async () => {
  api
    .mockReset()
    .mockResolvedValueOnce(seats)
    .mockResolvedValueOnce({ changed: 1, skipped: [] })
    .mockResolvedValueOnce(seats);
  render(<DraftEditor {...saved} />);
  fireEvent.click(screen.getByText("Manage seats"));
  fireEvent.click(await screen.findByText("Select range"));
  fireEvent.click(screen.getByLabelText("Box-0 · AVAILABLE"));
  fireEvent.click(screen.getByLabelText("Box-2 · BLOCKED"));
  fireEvent.click(screen.getByText("Reopen selected"));
  expect(await screen.findByText(/1 seat reopened/)).toBeVisible();
  expect(JSON.parse(String(api.mock.calls[1][1]?.body))).toEqual({
    closed: false,
    seatIds: ["s0", "s2"],
  });
});
it("shows blocked seats separately from sold in the buyer map using API labels", () => {
  render(
    <SeatMapClient
      plan={{ ...plan, sections: [section], maxSeatsPerOrder: 4 }}
      ticketId="t"
      planId="p"
      basePrice="50"
    />,
  );
  expect(
    screen.getByRole("button", {
      name: "Seat Box-2, blocked",
      description: "Box-2",
    }),
  ).toBeDisabled();
  expect(
    screen.getByRole("button", {
      name: "Seat Box-3, sold",
      description: "Box-3",
    }),
  ).toBeDisabled();
  expect(
    screen.getByRole("button", {
      name: "Seat Box-0, available",
      description: "Box-0",
    }),
  ).toBeEnabled();
});
it("prevents saving unpriced additions on an inactive plan", async () => {
  render(<DraftEditor {...saved} plan={{ ...plan, status: "inactive" }} />);
  fireEvent.click(screen.getByText("Add zone"));
  fireEvent.click(screen.getByText("Save changes"));
  expect(screen.getByRole("alert")).toHaveTextContent(/price/);
  expect(screen.getByLabelText("Zone price ($)")).toBeRequired();
});
it("reports the reason for a refused deletion and retains the saved zone", async () => {
  const { ApiError } = await import("@/lib/api-error");
  const error = "zone has reservation records, so its seats cannot be removed";
  api
    .mockReset()
    .mockResolvedValueOnce(plan)
    .mockResolvedValueOnce({ sections: [section] })
    .mockRejectedValueOnce(new ApiError(409, "Conflict", { error }));
  const result = await saveDraft(saved, [], "section", false);
  expect(result.error).toContain(error);
  expect(result.saved.sections).toEqual([section]);
});
it("does not persist fallback positions after deleting a neighbouring zone", async () => {
  const node = { id: "a", position: { x: 16, y: 16 }, data: {} };
  const other = { ...section, id: "b" };
  const live = {
    plan: { ...plan, layoutJson: { nodes: [node] } },
    sections: [section, other],
  };
  const after = { ...plan, layoutJson: { nodes: [] } };
  api
    .mockReset()
    .mockResolvedValueOnce(live.plan)
    .mockResolvedValueOnce({ sections: live.sections })
    .mockResolvedValueOnce(undefined);
  const first = await saveDraft(live, restore(live).slice(1), "section", false);
  expect(first.error).toBe("");
  expect(first.zones).toEqual(restore({ plan: after, sections: [other] }));
  expect(api.mock.calls.map(([, options]) => options?.method)).toEqual([
    undefined,
    undefined,
    "DELETE",
  ]);
});

it("allows an unused paused plan to be replaced and explains a refusal", async () => {
  render(
    <DraftEditor
      {...saved}
      plan={{ ...plan, status: "inactive" }}
      lifecycle={<ReplacePlanButton action={async () => ({ error: 'Edit the current plan instead.' })} />}
    />,
  );
  const button = screen.getByRole("button", { name: "Create Replacement Plan" });
  expect(button).toBeEnabled();
  fireEvent.click(button);
  expect(await screen.findByRole("alert")).toHaveTextContent(/edit the current plan/i);
  expect(screen.getByRole("button", { name: "Reactivate Plan" })).toBeEnabled();
});

it("allows a different price on a new zone when others use the event price", () => {
  render(<DraftEditor {...saved} plan={{ ...plan, pricingMode: "single" }} />);
  fireEvent.click(screen.getByText("Add zone"));
  expect(screen.getByLabelText("Zone price ($)")).toBeEnabled();
  expect(screen.getByLabelText("Zone price ($)")).not.toBeRequired();
});

const skipped = [
  { ...seats[0], label: "  ", rowLabel: "R2", columnNumber: 1, status: "HELD" },
  seats[1],
];
const skippedNotice = "Skipped R2·1 (HELD), Box-1 (RESERVED).";

it.each(["Close selected", "Close zone"])("identifies skipped seats after %s", async (action) => {
  api.mockReset().mockResolvedValueOnce(seats)
    .mockResolvedValueOnce({ changed: 0, skipped })
    .mockResolvedValueOnce(seats);
  render(<DraftEditor {...saved} />);
  fireEvent.click(screen.getByText("Manage seats"));
  const seat = await screen.findByLabelText("Box-0 · AVAILABLE");
  if (action === "Close selected") fireEvent.click(seat);
  fireEvent.click(screen.getByText(action));
  expect(await screen.findByText(/Skipped/)).toHaveTextContent(skippedNotice);
});

it("identifies skipped seats after reducing rows", async () => {
  api.mockReset().mockResolvedValueOnce(plan)
    .mockResolvedValueOnce({ sections: [section] })
    .mockResolvedValueOnce({ ...section, skipped })
    .mockResolvedValueOnce(plan);
  const result = await saveDraft(saved, [{ ...restore(saved)[0], rowCount: 1 }], "section", false);
  expect(result.notice).toContain(skippedNotice);
});
