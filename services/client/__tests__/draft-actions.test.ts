import { beforeEach, it, expect, vi } from "vitest";
import { saveDraft } from "@/app/actions/draft-plan";
import { restore, fits } from "@/lib/draft-plan";
import { serverApi, ApiError } from "@/lib/api";
import type { SeatingPlan, Section } from "@/lib/types";
vi.mock("@/lib/api", async () => ({
  ...(await import("@/lib/api-error")),
  serverApi: vi.fn(),
}));
const api = vi.mocked(serverApi);
const plan = {
  id: "p",
  venueId: "v",
  organizerId: "o",
  maxSeatsPerOrder: 6,
  version: 1,
  name: "Main",
  status: "draft",
  pricingMode: "single",
  layoutJson: {
    nodes: [
      { id: "a", position: { x: 23, y: 44 }, data: { rowOffsets: { 1: 3 } } },
    ],
  },
} as SeatingPlan;
const a: Section = {
  id: "a",
  name: "Floor",
  type: "seated",
  rowCount: 5,
  columnCount: 8,
  price: null,
  updatedAt: "before",
};
const saved = { plan, sections: [a] };
beforeEach(() => {
  api.mockReset();
  api.mockResolvedValueOnce(plan).mockResolvedValueOnce({ sections: [a] });
});
it("keeps legacy data, places missing nodes and retries a layout failure without another POST", async () => {
  const zones = restore({ plan, sections: [{ ...a, id: "new-b" }, a] });
  expect(zones[1].box).toMatchObject({ x: 23, y: 44 });
  expect(fits(zones[0].box, [zones[1].box])).toBe(true);
  const b = { ...a, id: "b", displayOrder: 0 };
  const reordered = { ...a, displayOrder: 1 };
  api
    .mockResolvedValueOnce(b)
    .mockResolvedValueOnce(reordered)
    .mockRejectedValueOnce(new Error());
  const partial = await saveDraft(saved, zones, "single", false);
  expect(partial.error).toContain("try again");
  expect(partial.zones[0].id).toBe("b");
  api
    .mockResolvedValueOnce(plan)
    .mockResolvedValueOnce({ sections: [b, reordered] })
    .mockResolvedValueOnce(plan);
  expect(
    (await saveDraft(partial.saved, partial.zones, "single", false)).error,
  ).toBe("");
  expect(
    api.mock.calls.filter(([, opts]) => opts?.method === "POST"),
  ).toHaveLength(1);
  expect(
    JSON.parse(String(api.mock.calls.at(-1)?.[1]?.body)).layoutJson.nodes[1],
  ).toEqual({
    ...plan.layoutJson!.nodes[0],
    size: { width: 200, height: 140 },
  });
});
it("writes only changed fields and preserves a zero price", async () => {
  const zones = restore(saved);
  zones[0].price = "0";
  api
    .mockResolvedValueOnce({ ...a, price: "0.00" })
    .mockResolvedValueOnce({ ...plan, pricingMode: "section" })
    .mockResolvedValueOnce(plan);
  await saveDraft(saved, zones, "section", false);
  expect(api.mock.calls[2]).toEqual([
    "/api/seating-plans/p/sections/a",
    { method: "PATCH", body: '{"price":"0"}' },
  ]);
  expect(api.mock.calls[3][1]?.method).toBe("PUT");
});
it("surfaces activation IDs without rewriting a clean plan", async () => {
  const missing = [{ id: "a", name: "Floor" }];
  api.mockRejectedValueOnce(
    new ApiError(422, "", { unpricedSections: missing }),
  );
  expect(
    (await saveDraft(saved, restore(saved), "single", true)).missing,
  ).toEqual(missing);
  expect(api.mock.calls[2][0]).toMatch(/activate$/);
});
it("stops stale writes and explains reservation conflicts", async () => {
  const stale = { plan, sections: [{ ...a, updatedAt: "older" }] };
  expect((await saveDraft(stale, [], "single", false)).error).toContain(
    "reload",
  );
  expect(api).toHaveBeenCalledTimes(2);
  api
    .mockResolvedValueOnce(plan)
    .mockResolvedValueOnce({ sections: [a] })
    .mockRejectedValueOnce(new ApiError(409, ""));
  expect((await saveDraft(saved, [], "single", false)).error).toContain(
    "reservations",
  );
  expect(api.mock.calls[4][1]?.method).toBe("DELETE");
});
